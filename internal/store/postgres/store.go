// Package postgres implements the Phase 2 event-sourced store with pgx and
// sqlc. Every projection mutation and its audit event commit in one
// transaction; events and interventions are append-only at the database layer
// (component-persistence).
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/pglog"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"gopkg.in/yaml.v3"
)

type Store struct {
	pool *pgxpool.Pool
	// boundary is the pool behind error translation. Every direct query
	// goes through it; the raw pool only begins transactions and acquires
	// lock connections (component-persistence).
	boundary               boundaryDB
	queries                *db.Queries
	queue                  *logDispatchQueue
	log                    *txLog
	changes                *changes.Hub
	peers                  *peerListener
	knownTables            sync.Map // table name -> true once seen to exist
	gitHubAppEncryptionKey []byte
	// reads attributes received bytes to store-method labels; nil for a
	// store assembled without openWithOptions (component-persistence, Metrics and
	// database read accounting).
	reads *dbmetrics.ReadLedger
}

type sideEffectConnKey struct{}

const minimumPostgresVersionNum = 150000

func requireSupportedPostgres(ctx context.Context, pool *pgxpool.Pool) error {
	var raw string
	if err := pool.QueryRow(ctx, `SHOW server_version_num`).Scan(&raw); err != nil {
		return fmt.Errorf("read Postgres server version: %w", err)
	}
	version, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("parse Postgres server version %q: %w", raw, err)
	}
	return validatePostgresVersion(version)
}

func validatePostgresVersion(version int) error {
	if version < minimumPostgresVersionNum {
		return fmt.Errorf("Postgres 15 or newer is required; detected server_version_num %d", version)
	}
	return nil
}

// Open builds the pool from databaseURL, admits the server version, and runs
// migrations. Without options the pool holds DefaultMaxConns connections
// unless the connection string names pool_max_conns (component-persistence).
func Open(ctx context.Context, databaseURL string, options ...OpenOption) (*Store, error) {
	resolved, err := resolveOpenOptions(options)
	if err != nil {
		return nil, err
	}
	return openWithOptions(ctx, databaseURL, resolved)
}

func openWithOptions(ctx context.Context, databaseURL string, options openOptions) (*Store, error) {
	if options.reads == nil {
		options.reads = dbmetrics.NewReadLedger()
	}
	poolCfg, err := poolConfig(databaseURL, options)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("configure Postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect Postgres: %w", err)
	}
	if err := requireSupportedPostgres(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	if err := Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	st := newStore(pool)
	st.reads = options.reads
	return st, nil
}

// newStore assembles a store over a migrated pool.
func newStore(pool *pgxpool.Pool) *Store {
	hub := changes.NewHub()
	s := &Store{pool: pool, changes: hub, peers: newPeerListener(log.Printf)}
	s.boundary = boundaryDB{q: pool, use: s.notePeerUse}
	s.queries = db.New(s.boundary)
	s.log = &txLog{NotifyingLog: logqueue.Notify(pglog.New(pool), hub), store: s}
	s.queue = newLogDispatchQueue(s.boundary, s.log)
	return s
}

func (s *Store) Close() {
	s.peers.close()
	s.pool.Close()
}

func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Log is the event log the store's queue runs on. Jobs are appended in the
// same transactions as the rows that demand them.
func (s *Store) Log() eventlog.Store { return s.log }
func (s *Store) IsDurable() bool     { return true }

// WithTaskSideEffectLock holds a workspace-scoped Postgres advisory lock across one
// external side effect. This keeps duplicate dashboard requests and multiple
// daemon instances from issuing concurrent forge merge calls.
func (s *Store) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	key := "conveyor:task-operation:" + workspace(ctx) + ":" + taskID
	return s.withAdvisoryLock(ctx, key, fn)
}

func (s *Store) withAdvisoryLock(ctx context.Context, key string, fn func(context.Context) error) error {
	s.notePeerUse()
	// Keep nested branch and task advisories on one session. inTx must keep
	// using the connection that owns the outer task lock (AC-3.5).
	if conn, ok := ctx.Value(sideEffectConnKey{}).(*pgxpool.Conn); ok {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", key); err != nil {
			return translateDriverError(err)
		}
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock(hashtext($1))", key); err != nil {
				// The outer owner releases the pool slot; close the underlying
				// session so a held lock can never return to the pool.
				_ = conn.Conn().Close(unlockCtx)
			}
		}()
		return fn(ctx)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return translateDriverError(err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", key); err != nil {
		conn.Release()
		return translateDriverError(err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock(hashtext($1))", key); err != nil {
			// A session lock survives until its connection closes. Never return a
			// connection with a possibly-held advisory lock to the pool.
			_ = conn.Hijack().Close(unlockCtx)
			return
		}
		conn.Release()
	}()
	return fn(context.WithValue(ctx, sideEffectConnKey{}, conn))
}

// withDetachedAdvisoryLock removes the lock connection from the pool while the
// callback runs. Planning finalization performs ordinary Store reads as well
// as nested transactions; reserving one counted pool slot for the session lock
// could otherwise make a saturated or single-connection pool self-deadlock.
// The detached connection is always closed, which also releases the session
// lock if the explicit unlock fails.
func (s *Store) withDetachedAdvisoryLock(ctx context.Context, key string, fn func(context.Context) error) error {
	s.notePeerUse()
	pooled, err := s.pool.Acquire(ctx)
	if err != nil {
		return translateDriverError(err)
	}
	conn := pooled.Hijack()
	if _, err = conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", key); err != nil {
		_ = conn.Close(ctx)
		return translateDriverError(err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, "SELECT pg_advisory_unlock(hashtext($1))", key)
		_ = conn.Close(unlockCtx)
	}()
	return fn(ctx)
}

func (s *Store) BootstrapConfig(ctx context.Context, cfg *config.Config) error {
	ctx = dbmetrics.WithReadLabel(ctx, "BootstrapConfig")
	_, err := s.BootstrapWorkspaceConfig(ctx, cfg)
	return err
}

// BootstrapWorkspaceConfig imports workspace scope only when the row is
// empty. Subsequent starts reconcile only the file-owned capacity metadata
// and report seeded=false so callers can emit the required startup notice
func (s *Store) BootstrapWorkspaceConfig(ctx context.Context, cfg *config.Config) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "BootstrapWorkspaceConfig")
	_, configYAML, err := store.StampPolicyDocument(config.IssuePublication{}, cfg)
	if err != nil {
		return false, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Seeding serializes with BootstrapIdentity so the empty-registry check,
	// the marker-owner lookup, and the insertion are atomic (DEC-75(4)).
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-bootstrap'))"); err != nil {
		return false, err
	}
	var emptyRegistry bool
	if err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM workspaces WHERE id<>$1)`, cfg.Workspace).Scan(&emptyRegistry); err != nil {
		return false, err
	}
	q := s.queries.WithTx(tx)
	seeded := true
	if _, err := q.InsertWorkspace(ctx, db.InsertWorkspaceParams{
		ID: cfg.Workspace, Name: cfg.Workspace, ConfigYaml: string(configYAML),
	}); errors.Is(err, pgx.ErrNoRows) {
		seeded = false
		// An archived workspace does not run, so its settings must not stop a
		// start. Its row can appear between the caller's own check and this
		// one. Historical migration fixtures stop before the column exists.
		// The lock holds the row until the commit below, so a settings save
		// lands before the read of the text or after this start is done, and
		// the rewrite never replaces a newer text with the one read here.
		var archived bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE((to_jsonb(w)->>'archived')::boolean,false) FROM workspaces w WHERE id=$1 FOR UPDATE`, cfg.Workspace).Scan(&archived); err != nil {
			return false, err
		}
		if archived {
			return false, nil
		}
		row, getErr := q.GetWorkspaceConfig(ctx, cfg.Workspace)
		if getErr != nil {
			return false, getErr
		}
		stored, legacy, parseErr := config.ParseStoredWorkspaceDocument([]byte(row.ConfigYaml), cfg, "database workspace config")
		if parseErr != nil {
			return false, parseErr
		}
		if legacy {
			canonical, marshalErr := config.MarshalPolicyDocument(stored)
			if marshalErr != nil {
				return false, marshalErr
			}
			// The parser also reports a row that already holds the current
			// text, and a start has nothing to write then.
			if string(canonical) != row.ConfigYaml {
				if _, updateErr := tx.Exec(ctx, "UPDATE workspaces SET config_yaml = $1 WHERE id = $2", string(canonical), cfg.Workspace); updateErr != nil {
					return false, updateErr
				}
			}
		}
	} else if err != nil {
		return false, err
	}
	if seeded {
		raiseTx(tx, changes.Notice{Workspace: cfg.Workspace, Kind: changes.Workspace})
		// Historical migration fixtures stop before the new column exists.
		// Normal startup finishes migrations before bootstrapping configuration.
		var installSchema bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='repos' AND column_name='install_conveyor')`).Scan(&installSchema); err != nil {
			return false, err
		}
		for _, repo := range cfg.Repos {
			if !installSchema {
				if _, err := tx.Exec(ctx, `INSERT INTO repos(workspace_id,name,url,github_slug,default_base) VALUES($1,$2,$3,$4,$5) ON CONFLICT(workspace_id,name) DO UPDATE SET url=EXCLUDED.url,github_slug=EXCLUDED.github_slug,default_base=EXCLUDED.default_base`, cfg.Workspace, repo.Name, repo.URL, repo.GitHub, repo.Base); err != nil {
					return false, err
				}
				continue
			}
			if err := upsertRepo(ctx, q, cfg.Workspace, repo); err != nil {
				return false, err
			}
		}
		// Startup bootstraps identity before the configured workspace. Only
		// the first workspace of an empty registry binds the active owner of
		// the deployment marker; an established registry, or a deployment
		// without a marker, binds nobody (DEC-75(4)). Historical migration
		// tests intentionally stop before the bindings table (084) or the
		// marker column, so both are probed first.
		var membershipSchema bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('workspace_role_bindings') IS NOT NULL
			AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='user_tokens' AND column_name='deployment_credential')`).Scan(&membershipSchema); err != nil {
			return false, err
		}
		if membershipSchema && emptyRegistry {
			if _, err := tx.Exec(ctx, `INSERT INTO workspace_role_bindings(workspace_id,user_id,role)
				SELECT $1,u.id,'operator' FROM user_tokens t JOIN users u ON u.id=t.user_id
				WHERE t.deployment_credential AND u.status='active'
				ON CONFLICT(workspace_id,user_id) DO NOTHING`, cfg.Workspace); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return seeded, nil
}

func workspace(ctx context.Context) string {
	value, _ := store.WorkspaceFromContext(ctx)
	return value
}

func (s *Store) ListWorkspaces(ctx context.Context) ([]core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspaces")
	rows, err := s.boundary.Query(ctx, `SELECT id,name,config_version,created_at FROM workspaces ORDER BY lower(name),id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.Workspace
	for rows.Next() {
		var item core.Workspace
		if err := rows.Scan(&item.ID, &item.Name, &item.ConfigVersion, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) GetWorkspace(ctx context.Context, id string) (core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkspace")
	var item core.Workspace
	err := s.boundary.QueryRow(ctx, `SELECT id,name,config_version,created_at FROM workspaces WHERE id=$1`, id).
		Scan(&item.ID, &item.Name, &item.ConfigVersion, &item.CreatedAt)
	if err != nil {
		return core.Workspace{}, notFound(err, "workspace %s", id)
	}
	return item, nil
}

// CreateWorkspace commits identity, configuration, repositories, and the
// workspace.created audit event atomically.
func (s *Store) CreateWorkspace(ctx context.Context, id, name string, cfg *config.Config) (core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateWorkspace")
	_, data, err := store.StampPolicyDocument(config.IssuePublication{}, cfg)
	if err != nil {
		return core.Workspace{}, err
	}
	var created core.Workspace
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		row, err := q.InsertWorkspace(ctx, db.InsertWorkspaceParams{ID: id, Name: name, ConfigYaml: string(data)})
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrWorkspaceConflict
		}
		if err != nil {
			if strings.Contains(err.Error(), "workspaces_name") || strings.Contains(err.Error(), "workspaces_name_lower") {
				return store.ErrWorkspaceConflict
			}
			return err
		}
		for _, repo := range cfg.Repos {
			if err := upsertRepo(ctx, q, id, repo); err != nil {
				return err
			}
		}
		// The HTTP route admits the instance-administration principal or a
		// workspace creator (an active operator of any workspace). Either
		// authenticated creator receives the initial operator binding of this
		// workspace atomically, and no binding elsewhere (DEC-75(4)).
		if credential, ok := store.CredentialFromContext(ctx); ok {
			if _, err := tx.Exec(ctx, `INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES($1,$2,'operator')`, id, credential.OwnerUserID); err != nil {
				return err
			}
		}
		actor := store.ActorFromContext(ctx)
		_, err = insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
			WorkspaceID: id, Kind: "workspace.created", ActorID: actor.ID, ActorRole: string(actor.Role),
			PayloadJson: core.JSONPayload(map[string]any{"id": id, "name": name, "config_version": row.ConfigVersion}),
			At:          timestamp(time.Now().UTC()),
		})
		if err != nil {
			return err
		}
		raiseTx(tx, changes.Notice{Workspace: id, Kind: changes.Workspace})
		created = core.Workspace{ID: row.ID, Name: row.Name, ConfigVersion: row.ConfigVersion, CreatedAt: row.CreatedAt.Time}
		return nil
	})
	return created, err
}

// upsertRepo keeps the retained install_conveyor column and always writes
// false: the install opt-in is a write-time request, never stored state
// (req-repository-onboarding AC-3.1; component-http-api invariant 31).
func upsertRepo(ctx context.Context, q *db.Queries, workspace string, repo config.Repo) error {
	return q.UpsertRepo(ctx, db.UpsertRepoParams{
		WorkspaceID: workspace, Name: repo.Name, Url: repo.URL,
		GithubSlug: repo.GitHub, DefaultBase: repo.Base, InstallConveyor: false,
	})
}

func (s *Store) WorkspaceConfig(ctx context.Context) (config.VersionedDocument, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceConfig")
	row, err := s.queries.GetWorkspaceConfig(ctx, workspace(ctx))
	if err != nil {
		return config.VersionedDocument{}, notFound(err, "workspace %s", workspace(ctx))
	}
	// Legacy harness, setup, and executor keys are dropped before strict
	// decoding (component-runtime; component-persistence).
	document, err := config.DecodeStoredWorkspaceDocument([]byte(row.ConfigYaml))
	if err != nil {
		return config.VersionedDocument{}, fmt.Errorf("decode stored workspace config: %w", err)
	}
	config.StoredRepositoryDefaults(document.Repos)
	if document.Repos == nil {
		document.Repos = []config.Repo{}
	}
	return config.VersionedDocument{Document: document, Version: row.ConfigVersion}, nil
}

// RuntimeConfig composes the latest database policy document with the
// deployment's control-plane settings through the shared runtime helper
// (component-runtime; component-persistence). Callers take one value per
// dispatch so running jobs do not observe mid-flight policy changes.
func (s *Store) RuntimeConfig(ctx context.Context, deployment *config.Config) (*config.Config, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RuntimeConfig")
	if deployment == nil {
		return nil, fmt.Errorf("deployment configuration is required")
	}
	id := workspace(ctx)
	row, err := s.queries.GetWorkspaceConfig(ctx, id)
	if err != nil {
		return nil, notFound(err, "workspace %s", id)
	}
	base := *deployment
	base.Workspace = id
	return config.ParseRuntimeWorkspaceDocument([]byte(row.ConfigYaml), &base, "database workspace config")
}

func (s *Store) UpdateWorkspaceConfig(ctx context.Context, expectedVersion int64, next *config.Config) (config.UpdateReceipt, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateWorkspaceConfig")
	var result config.UpdateReceipt
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// FOR UPDATE holds the row from this read through the versioned
		// update, so the issue publication turn-on time is stamped from the
		// document the update replaces (component-persistence; AC-8.3).
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id=$1 FOR UPDATE`, workspace(ctx)); err != nil {
			return err
		}
		before, err := q.GetWorkspaceConfig(ctx, workspace(ctx))
		if err != nil {
			return notFound(err, "workspace %s", workspace(ctx))
		}
		var previous config.WorkspaceDocument
		if err := yaml.Unmarshal([]byte(before.ConfigYaml), &previous); err != nil {
			return fmt.Errorf("decode previous workspace config: %w", err)
		}
		stamped, data, err := store.StampPolicyDocument(previous.IssuePublication, next)
		if err != nil {
			return err
		}
		next := stamped
		updated, err := q.UpdateWorkspaceConfig(ctx, db.UpdateWorkspaceConfigParams{
			ID: workspace(ctx), ExpectedVersion: expectedVersion, ConfigYaml: string(data),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return config.ErrVersionConflict
		}
		if err != nil {
			return err
		}
		for _, repo := range next.Repos {
			if err := upsertRepo(ctx, q, workspace(ctx), repo); err != nil {
				return err
			}
		}
		sections := configDiff(previous, next.PolicyDocument())
		// A configuration change, such as enabling the monitor, reaches the
		// timed GitHub fallback (component-persistence, Change notices).
		raiseTx(tx, changes.Notice{Workspace: workspace(ctx), Kind: changes.Workspace})
		actor := store.ActorFromContext(ctx)
		event, err := insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
			WorkspaceID: workspace(ctx), Kind: "config.updated", ActorID: actor.ID,
			ActorRole: string(actor.Role), PayloadJson: core.JSONPayload(map[string]any{
				"from_version": before.ConfigVersion,
				"to_version":   updated.ConfigVersion,
				"sections":     sections,
			}), At: timestamp(time.Now().UTC()),
		})
		if err != nil {
			return err
		}
		result = config.UpdateReceipt{
			VersionedDocument: config.VersionedDocument{Document: next.PolicyDocument(), Version: updated.ConfigVersion},
			EventID:           event.ID, ActorID: actor.ID, Sections: sections,
		}
		return nil
	})
	return result, err
}

func configDiff(before, after config.WorkspaceDocument) []string {
	sections := make([]string, 0, 10)
	if before.Workspace != after.Workspace || before.MaxBounces != after.MaxBounces ||
		before.WorkOrderQueueTimeoutText != after.WorkOrderQueueTimeoutText {
		sections = append(sections, "workspace")
	}
	if before.Recovery.AutomaticRecoveries != after.Recovery.AutomaticRecoveries || before.Recovery.WindowText != after.Recovery.WindowText {
		sections = append(sections, "recovery")
	}
	if !reflect.DeepEqual(before.Routing, after.Routing) {
		sections = append(sections, "routing")
	}
	if !reflect.DeepEqual(before.ExecutionSettings, after.ExecutionSettings) {
		sections = append(sections, "execution_settings")
	}
	if !reflect.DeepEqual(before.Repos, after.Repos) {
		sections = append(sections, "repos")
	}
	if !reflect.DeepEqual(before.Monitor, after.Monitor) {
		sections = append(sections, "monitor")
	}
	if before.IssuePublication.Enabled != after.IssuePublication.Enabled || !before.IssuePublication.EnabledAt.Equal(after.IssuePublication.EnabledAt) {
		sections = append(sections, "issue_publication")
	}
	if before.DeleteMergedTaskBranch != after.DeleteMergedTaskBranch {
		sections = append(sections, "delete_merged_task_branch")
	}
	if before.AutoCrateBranch != after.AutoCrateBranch {
		sections = append(sections, "auto_crate_branch")
	}
	if !reflect.DeepEqual(before.Review, after.Review) {
		sections = append(sections, "review")
	}
	if !reflect.DeepEqual(before.Execution, after.Execution) {
		sections = append(sections, "execution")
	}
	if !reflect.DeepEqual(before.RiskPolicy, after.RiskPolicy) {
		sections = append(sections, "risk_policy")
	}
	return sections
}

func emptyIfNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func (s *Store) AppendEvent(ctx context.Context, event core.Event) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AppendEvent")
	var taskID string
	err := s.boundary.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace(ctx), event.TaskID).Scan(&taskID)
	if err != nil {
		return notFound(err, "task %s", event.TaskID)
	}
	if event.JobID != "" {
		job, err := s.queries.GetJob(ctx, db.GetJobParams{ID: event.JobID, WorkspaceID: workspace(ctx)})
		if err != nil || job.TaskID != taskID {
			return fmt.Errorf("job %s does not belong to task %s in workspace %s", event.JobID, event.TaskID, workspace(ctx))
		}
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := claimBindingRefusalTx(ctx, tx, event.TaskID, event.JobID); err != nil {
			return err
		}
		return insertEvent(ctx, q, event)
	})
}

// claimBindingRefusalTx applies a present claim binding to a write in tx: it
// takes the write's task-operation lock and then locks the bound order row
// FOR UPDATE, before the write takes any row lock of its own, and judges it
// with store.ClaimBindingTargetRefusal against the write's task and job
// (component-mcp-protocol v48 invariant 8). The task-operation lock comes
// first, in the order task cancellation and every work-order command use, so
// a bound write never holds an order row while it waits for a task row
// (lockTaskOperationTx). A write with no binding does nothing here.
func claimBindingRefusalTx(ctx context.Context, tx pgx.Tx, taskID, jobID string) error {
	binding, bound := store.ClaimBindingFromContext(ctx)
	if !bound {
		return nil
	}
	if err := lockTaskOperationTx(ctx, tx, workspace(ctx), taskID); err != nil {
		return err
	}
	current, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), binding.WorkOrderID))
	if err != nil {
		return notFound(err, "work order %s", binding.WorkOrderID)
	}
	return store.ClaimBindingTargetRefusal(ctx, binding, current, taskID, jobID)
}

func (s *Store) ListEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEvents")
	rows, err := s.queries.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(taskID), WorkspaceID: workspace(ctx)})
	if err != nil {
		return nil, err
	}
	result := make([]core.Event, len(rows))
	for i := range rows {
		result[i] = eventFromDB(rows[i])
	}
	return result, nil
}

// ListEventPage reads one page of ListEvents with its task-wide count. The
// count runs first, so a page past the end still states it.
func (s *Store) ListEventPage(ctx context.Context, taskID string, page store.PageQuery) (store.EventPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEventPage")
	if err := page.Validate(); err != nil {
		return store.EventPage{}, err
	}
	var total int
	if err := s.boundary.QueryRow(ctx, `
		SELECT COUNT(*) FROM events e
		JOIN tasks t ON t.id = e.task_id
		WHERE e.task_id = $1 AND t.workspace_id = $2`, taskID, workspace(ctx)).Scan(&total); err != nil {
		return store.EventPage{}, err
	}
	rows, err := s.boundary.Query(ctx, `
		SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id FROM events e
		JOIN tasks t ON t.id = e.task_id
		WHERE e.task_id = $1 AND t.workspace_id = $2
		ORDER BY e.at, e.id
		LIMIT $3 OFFSET $4`, taskID, workspace(ctx), page.Limit, page.Offset)
	if err != nil {
		return store.EventPage{}, err
	}
	defer rows.Close()
	persisted, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
	if err != nil {
		return store.EventPage{}, err
	}
	events := make([]core.Event, len(persisted))
	for i := range persisted {
		events[i] = eventFromDB(persisted[i])
	}
	return store.EventPage{Events: events, Total: total}, nil
}

const eventPageRevisionSQL = `SELECT COUNT(*), COALESCE(MAX(e.id), 0) FROM events e
		JOIN tasks t ON t.id = e.task_id
		WHERE e.task_id = $1 AND t.workspace_id = $2`

// EventPageRevision is the payload-free COUNT and MAX(id) for this task.
// Postgres has no workspace_activity_revisions, so this still reads events.
func (s *Store) EventPageRevision(ctx context.Context, taskID string) (store.EventPageRevision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "EventPageRevision")
	var revision store.EventPageRevision
	if err := s.boundary.QueryRow(ctx, eventPageRevisionSQL, taskID, workspace(ctx)).Scan(&revision.Count, &revision.MaxID); err != nil {
		return store.EventPageRevision{}, err
	}
	return revision, nil
}

// ListRecoveryActPage reads one page of the workspace's system recovery acts
// with the count the query selects (component-next-action invariant 21).
func (s *Store) ListRecoveryActPage(ctx context.Context, query store.RecoveryActQuery) (store.RecoveryActPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListRecoveryActPage")
	if err := query.Page.Validate(); err != nil {
		return store.RecoveryActPage{}, err
	}
	const selected = `
		FROM events e
		JOIN tasks t ON t.id = e.task_id AND t.workspace_id = e.workspace_id
		WHERE e.workspace_id = $1 AND e.at >= $2 AND e.actor_role = $3 AND e.kind = ANY($4::text[])`
	kinds := store.RecoveryActEventKinds()
	var total int
	if err := s.boundary.QueryRow(ctx, `SELECT COUNT(*)`+selected, workspace(ctx), query.Since, string(core.ActorSystem), kinds).Scan(&total); err != nil {
		return store.RecoveryActPage{}, err
	}
	rows, err := s.boundary.Query(ctx, `SELECT e.id, e.task_id, e.kind, e.at`+selected+`
		ORDER BY e.at DESC, e.id DESC
		LIMIT $5 OFFSET $6`, workspace(ctx), query.Since, string(core.ActorSystem), kinds, query.Page.Limit, query.Page.Offset)
	if err != nil {
		return store.RecoveryActPage{}, err
	}
	defer rows.Close()
	acts := []nextaction.Act{}
	for rows.Next() {
		var (
			id           int64
			taskID, kind string
			at           time.Time
		)
		if err = rows.Scan(&id, &taskID, &kind, &at); err != nil {
			return store.RecoveryActPage{}, err
		}
		acts = append(acts, store.RecoveryActFromEvent(id, taskID, kind, at.UTC()))
	}
	if err = rows.Err(); err != nil {
		return store.RecoveryActPage{}, err
	}
	return store.RecoveryActPage{Acts: acts, Total: total}, nil
}

func (s *Store) ListFactoryActs(ctx context.Context, since time.Time, limit int) ([]nextaction.Act, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListFactoryActs")
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	rows, err := s.boundary.Query(ctx, `
		SELECT e.id, e.task_id, e.kind, e.actor_role, e.payload_json, e.at
		FROM events e
		JOIN tasks t ON t.id = e.task_id AND t.workspace_id = e.workspace_id
		WHERE e.workspace_id = $1
		  AND e.at >= $2
		  AND e.kind IN (
		    'pipeline.bounced','work_order.expired','work_order.released','work_order.requeued',
		    'merge.conflict_fix_dispatched','review.refresh_round_created','review.seat_recovered','merge.confirmed',
		    'drift.repaired','merge.bypass_recorded','verification.delivery_retry')
		ORDER BY e.at DESC, e.id DESC
		LIMIT $3`, workspace(ctx), since, limit*8)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		var event core.Event
		if err = rows.Scan(&event.ID, &event.TaskID, &event.Kind, &event.ActorRole, &event.Payload, &event.At); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return store.SelectFactoryActs(events, since, limit), nil
}

// ListEventsAfter resolves a nonzero afterID as an anchor event owned by the
// task in this workspace and returns the events strictly after its (at, id)
// tuple in ascending (at, id) order (component-persistence; DEC-39).
func (s *Store) ListEventsAfter(ctx context.Context, taskID string, afterID int64) ([]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEventsAfter")
	if afterID != 0 {
		var exists int
		err := s.boundary.QueryRow(ctx, `SELECT 1 FROM events e JOIN tasks t ON t.id = e.task_id WHERE e.task_id = $1 AND t.workspace_id = $2 AND e.id = $3`, taskID, workspace(ctx), afterID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, store.ErrEventAnchorNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	rows, err := s.queries.ListEventsAfter(ctx, db.ListEventsAfterParams{
		TaskID: nullableText(taskID), WorkspaceID: workspace(ctx), ID: afterID,
	})
	if err != nil {
		return nil, err
	}
	result := make([]core.Event, len(rows))
	for i := range rows {
		result[i] = eventFromDB(rows[i])
	}
	return result, nil
}

// ReadTaskEventStream selects one bounded (at, id) page on the task timeline
// index with one lookahead row.
func (s *Store) ReadTaskEventStream(ctx context.Context, q store.TaskEventStreamQuery) (store.TaskEventStreamPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadTaskEventStream")
	if err := store.ValidateTaskEventStreamQuery(q); err != nil {
		return store.TaskEventStreamPage{}, err
	}
	var exists int
	if err := s.boundary.QueryRow(ctx, `SELECT 1 FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace(ctx), q.TaskID).Scan(&exists); err != nil {
		return store.TaskEventStreamPage{}, notFound(err, "task %s", q.TaskID)
	}
	since := pgtype.Timestamptz{}
	if !q.Since.IsZero() {
		since = timestamp(q.Since)
	}
	seek, afterAt, afterID := false, pgtype.Timestamptz{}, int64(0)
	if q.After != nil {
		seek, afterAt, afterID = true, timestamp(q.After.At), q.After.ID
	}
	rows, err := s.boundary.Query(ctx, `SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id FROM events e
WHERE e.task_id = $1 AND ($2::timestamptz IS NULL OR e.at >= $2::timestamptz)
	AND (NOT $3::boolean OR (e.at, e.id) > ($4::timestamptz, $5::bigint))
ORDER BY e.at, e.id
LIMIT $6`, q.TaskID, since, seek, afterAt, afterID, q.Limit+1)
	if err != nil {
		return store.TaskEventStreamPage{}, err
	}
	defer rows.Close()
	page := store.TaskEventStreamPage{Events: []core.Event{}}
	for rows.Next() {
		var row db.Event
		if err := rows.Scan(&row.ID, &row.TaskID, &row.JobID, &row.Kind, &row.ActorID, &row.ActorRole, &row.PayloadJson, &row.At, &row.WorkspaceID); err != nil {
			return store.TaskEventStreamPage{}, err
		}
		if len(page.Events) == q.Limit {
			page.More = true
			break
		}
		page.Events = append(page.Events, eventFromDB(row))
	}
	return page, rows.Err()
}

func (s *Store) CountEventsSinceHumanIntervention(ctx context.Context, taskID, kind string) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CountEventsSinceHumanIntervention")
	count, err := s.queries.CountEventsSinceHumanIntervention(ctx, db.CountEventsSinceHumanInterventionParams{TaskID: nullableText(taskID), Kind: kind, WorkspaceID: workspace(ctx)})
	if err != nil {
		return 0, err
	}
	return int(count), nil
}

func (s *Store) CountEvents(ctx context.Context, taskID, kind string) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CountEvents")
	count, err := s.queries.CountEvents(ctx, db.CountEventsParams{TaskID: nullableText(taskID), Kind: kind, WorkspaceID: workspace(ctx)})
	return int(count), err
}

func (s *Store) ListActivityMarkers(ctx context.Context) ([]store.ActivityMarker, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListActivityMarkers")
	markers, _, _, err := s.listActivityMarkers(ctx, nil, time.Now().UTC())
	return markers, err
}

func (s *Store) ListActivityMarkersForTasks(ctx context.Context, taskIDs []string) ([]store.ActivityMarker, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListActivityMarkersForTasks")
	if taskIDs != nil && len(taskIDs) == 0 {
		return []store.ActivityMarker{}, nil
	}
	markers, _, _, err := s.listActivityMarkers(ctx, taskIDs, time.Now().UTC())
	return markers, err
}

// listActivityMarkers folds the markers from one order selection projected
// at now and returns that selection and the review lease horizon of the
// lifecycle events it read (component-web-task-surfaces invariant 19).
func (s *Store) listActivityMarkers(ctx context.Context, taskIDs []string, now time.Time) ([]store.ActivityMarker, []core.WorkOrder, time.Time, error) {
	type markerRow struct {
		taskID      string
		state       core.TaskState
		latestStage string
		lastEventAt time.Time
		lastEventID int64
	}
	var rows []markerRow
	var selected pgx.Rows
	var err error
	if len(taskIDs) == 0 {
		selected, err = s.boundary.Query(ctx, `SELECT t.id,
			CASE WHEN t.latest_claim_stage<>'' THEN t.latest_claim_stage ELSE t.latest_job_stage END,
			t.last_event_at,
			t.last_event_id,
			t.state::text
			FROM tasks t
			WHERE t.workspace_id=$1
			ORDER BY t.created_at,t.id`, workspace(ctx))
	} else {
		selected, err = s.boundary.Query(ctx, `SELECT t.id,
			CASE WHEN t.latest_claim_stage<>'' THEN t.latest_claim_stage ELSE t.latest_job_stage END,
			t.last_event_at,
			t.last_event_id,
			t.state::text
			FROM tasks t
			WHERE t.workspace_id=$1 AND t.id=ANY($2::text[])
			ORDER BY t.created_at,t.id`, workspace(ctx), taskIDs)
	}
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	for selected.Next() {
		var row markerRow
		if err = selected.Scan(&row.taskID, &row.latestStage, &row.lastEventAt, &row.lastEventID, &row.state); err != nil {
			selected.Close()
			return nil, nil, time.Time{}, err
		}
		rows = append(rows, row)
	}
	if err = selected.Err(); err != nil {
		selected.Close()
		return nil, nil, time.Time{}, err
	}
	selected.Close()
	// Scope the order read to the requested tasks. The activity feed still
	// wants the whole workspace, but a Tasks page must not pull every
	// workspace order in only to discard most of it.
	orders, err := s.activityWorkOrdersAt(ctx, taskIDs, now)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	var implementTaskIDs []string
	seenImplementTask := map[string]bool{}
	for _, order := range orders {
		if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && !seenImplementTask[order.TaskID] {
			implementTaskIDs = append(implementTaskIDs, order.TaskID)
			seenImplementTask[order.TaskID] = true
		}
	}
	blockersByTask, err := s.ListDependencyBlockers(ctx, implementTaskIDs)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	ordersByTask := make(map[string][]core.WorkOrder)
	reviewTaskIDs := make([]string, 0)
	reviewTasks := map[string]bool{}
	var liveReviewTaskIDs []string
	seenLiveReviewTask := map[string]bool{}
	var openReviewOrders []store.MarkerReviewOrder
	for _, order := range orders {
		if order.Stage == core.StageImplement || order.Stage == core.StageVerify {
			blockers := blockersByTask[order.TaskID]
			order.BlockingTaskIDs = append([]string(nil), blockers.BlockingTaskIDs...)
			order.UnsatisfiableTaskIDs = append([]string(nil), blockers.UnsatisfiableTaskIDs...)
			if len(order.BlockingTaskIDs) > 0 {
				order.Claimable = false
			}
		}
		ordersByTask[order.TaskID] = append(ordersByTask[order.TaskID], order)
		if order.Stage == core.StageReview && !reviewTasks[order.TaskID] {
			reviewTaskIDs = append(reviewTaskIDs, order.TaskID)
			reviewTasks[order.TaskID] = true
		}
		// Only an open review order reads its claim and renewal events:
		// ReviewVerdictDiagnostics and ActivityReviewLeaseHorizon skip the rest.
		if order.Stage == core.StageReview && (order.State == core.WorkOrderClaimed || order.State == core.WorkOrderQueued) {
			openReviewOrders = append(openReviewOrders, store.MarkerReviewOrder{TaskID: order.TaskID, ID: order.ID, JobID: order.JobID})
			if !seenLiveReviewTask[order.TaskID] {
				liveReviewTaskIDs = append(liveReviewTaskIDs, order.TaskID)
				seenLiveReviewTask[order.TaskID] = true
			}
		}
	}
	// The fold page is the concrete selection above, so a whole-workspace
	// read folds the tasks it listed and an empty selection issues no fold
	// statement. The read selects only the rows each fold can act on, in
	// narrow, lifecycle, and targeted wide passes over one snapshot
	// (markerFoldRows): the forge kinds store.LatestForgeFailure reads, a
	// user change request and the claims after it, an implement submission
	// of a task with a merge failure, the claims and renewals of the open
	// review orders' jobs, and the review lifecycle and review-round kinds of
	// review tasks (component-next-action; component-submission-merge;
	// component-web-task-surfaces invariant 19).
	page := make([]string, len(rows))
	for i := range rows {
		page[i] = rows[i].taskID
	}
	foldEvents, err := s.markerFoldRows(ctx, store.MarkerFoldInput{
		Workspace: workspace(ctx), Page: page, ReviewTasks: reviewTaskIDs,
		LiveReviewTasks: liveReviewTaskIDs, OpenReviewOrders: openReviewOrders, Now: now,
	})
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	eventsByTask := make(map[string][]core.Event)
	requestEventsByTask := make(map[string][]core.Event)
	forgeEventsByTask := make(map[string][]core.Event)
	for _, event := range foldEvents {
		// A task's review lifecycle events feed its review folds only when
		// the task has a review order, as on SingleStore.
		switch {
		case event.Kind == "work_order.claimed", event.Kind == "work_order.lease_renewed", event.Kind == "work_order.released",
			event.Kind == "review.completed", event.Kind == "review.accepted", event.Kind == "task.setup.changed",
			slices.Contains(store.MarkerReviewRoundKinds, event.Kind):
			if reviewTasks[event.TaskID] {
				eventsByTask[event.TaskID] = append(eventsByTask[event.TaskID], event)
			}
		}
		switch {
		case event.Kind == "pipeline.bounced" || event.Kind == "work_order.claimed":
			requestEventsByTask[event.TaskID] = append(requestEventsByTask[event.TaskID], event)
		case slices.Contains(store.ForgeFailureEventKinds, event.Kind):
			forgeEventsByTask[event.TaskID] = append(forgeEventsByTask[event.TaskID], event)
		}
	}
	var horizon time.Time
	for taskID, taskOrders := range ordersByTask {
		lease := store.ActivityReviewLeaseHorizon(taskOrders, eventsByTask[taskID], now)
		if !lease.IsZero() && (horizon.IsZero() || lease.Before(horizon)) {
			horizon = lease
		}
	}
	result := make([]store.ActivityMarker, len(rows))
	for i, row := range rows {
		task := core.Task{ID: row.taskID, State: row.state}
		result[i] = store.ActivityMarker{
			TaskID: row.taskID, LatestStage: core.Stage(row.latestStage), LastEventAt: row.lastEventAt, LastEventID: row.lastEventID,
			ForgeFailure:              store.LatestForgeFailure(forgeEventsByTask[row.taskID]),
			ReviewDiagnostics:         store.ReviewVerdictDiagnostics(ordersByTask[row.taskID], eventsByTask[row.taskID], now),
			ReviewRecovery:            store.ReviewRecoveryNeeded(ordersByTask[row.taskID], eventsByTask[row.taskID]),
			InterruptedReviewRecovery: store.InterruptedReviewRecoveryNeeded(task, store.CurrentReviewOrders(ordersByTask[row.taskID], eventsByTask[row.taskID]), eventsByTask[row.taskID]),
			Stalled:                   store.StalledTask(ordersByTask[row.taskID]),
			UserChangesRequested:      store.UserRequestChangesPending(requestEventsByTask[row.taskID]),
		}
	}
	return result, orders, horizon, nil
}

func (s *Store) UpsertTranscript(ctx context.Context, transcript core.Transcript) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpsertTranscript")
	if transcript.CreatedAt.IsZero() {
		transcript.CreatedAt = time.Now().UTC()
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		job, err := q.GetJob(ctx, db.GetJobParams{ID: transcript.JobID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "job %s", transcript.JobID)
		}
		// A claim-bound upload is judged against the order row locked here,
		// before the pointer write and its event (component-mcp-protocol v48
		// invariant 8).
		if claim, bound := store.ClaimBindingFromContext(ctx); bound {
			// The task-operation lock comes before the order row lock, as
			// in claimBindingRefusalTx.
			if err := lockTaskOperationTx(ctx, tx, workspace(ctx), job.TaskID); err != nil {
				return err
			}
			current, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), claim.WorkOrderID))
			if err != nil {
				return notFound(err, "work order %s", claim.WorkOrderID)
			}
			if err := store.TranscriptClaimRefusal(ctx, claim, job.ID, current, time.Now().UTC()); err != nil {
				return err
			}
		}
		if _, err := q.UpsertTranscript(ctx, db.UpsertTranscriptParams{
			JobID: transcript.JobID, Uri: transcript.URI,
			RedactionStats: core.JSONPayload(transcript.RedactionStats),
			CreatedAt:      timestamp(transcript.CreatedAt),
		}); err != nil {
			return err
		}
		if artifactID := strings.TrimPrefix(transcript.URI, "artifact://"); artifactID != transcript.URI {
			if _, err := tx.Exec(ctx, `UPDATE artifact_links legacy
				SET role=$1
				WHERE legacy.workspace_id=$2 AND legacy.artifact_id=$3 AND legacy.task_id=$4 AND legacy.role=$5
				  AND NOT EXISTS (
					SELECT 1 FROM artifact_links explicit
					WHERE explicit.workspace_id=legacy.workspace_id AND explicit.artifact_id=legacy.artifact_id
					  AND explicit.task_id=legacy.task_id AND explicit.role=$1
				  )`, core.ArtifactRoleGeneratedAudit, workspace(ctx), artifactID, job.TaskID, core.ArtifactRoleTaskContext); err != nil {
				return err
			}
		}
		return insertEvent(ctx, q, core.Event{
			TaskID: job.TaskID, JobID: job.ID, Kind: "transcript.persisted",
			Payload: core.JSONPayload(map[string]any{"uri": transcript.URI, "redaction_stats": transcript.RedactionStats}),
		})
	})
}

func (s *Store) GetTranscript(ctx context.Context, jobID string) (core.Transcript, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTranscript")
	row, err := s.queries.GetTranscript(ctx, db.GetTranscriptParams{JobID: jobID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return core.Transcript{}, notFound(err, "transcript for job %s", jobID)
	}
	var stats core.RedactionStats
	if err := json.Unmarshal(row.RedactionStats, &stats); err != nil {
		return core.Transcript{}, fmt.Errorf("decode transcript redaction stats: %w", err)
	}
	return core.Transcript{JobID: row.JobID, URI: row.Uri, RedactionStats: stats, CreatedAt: row.CreatedAt.Time}, nil
}

// activityWorkOrderColumns preserves scanWorkOrder's shape while omitting the
// potentially large review-authority snapshots that board projections never
// inspect or render.
const activityWorkOrderColumns = `id, task_id, job_id, stage, state, claimant_id,
session_id, attempt_id, client_token_hash, agent, model, worker_id, lease_expires_at,
				review_round, review_seat, required_model, required_harness, required_effort, required_harness_config, execution_timeout, model_enforcement,
				reason_code, review_kind, review_scope, baseline_sha, head_sha, verification_context_id,
COALESCE(polish_failure_review_enabled, false), COALESCE(failed_polish_context_id, ''), COALESCE(failed_polish_feedback, ''),
queue_entered_at, queue_deadline, queue_blocked_at, execution_started_at, execution_deadline,
last_attempt_id, last_attempt_outcome, last_failure_category, last_failure_message, last_failure_detail, last_failure_exit_status, last_failure_at,
automatic_retry_count, next_retry_at, retry_suppressed, retry_suppression_reason,
COALESCE(automatic_recovery_count, 0), automatic_recovery_window_started_at, next_automatic_recovery_at, base_conflict_checked_at,
redispatch_count, operator_direction, checkpoint, progress, cost_usd, tokens_in, tokens_out, cost_reported, cache_read_tokens, cache_write_tokens, resolved_model, usage_reported, self_reported,
rate_limit, rate_limit_observed_at, created_at, updated_at, NULL::jsonb, NULL, NULL::jsonb, declared_review_seats,
companion_id, owner_user_id, agent_handle`

func nullableTimeValue(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

func (s *Store) inTx(ctx context.Context, fn func(pgx.Tx, *db.Queries) error) error {
	// A lifecycle command inside WithTaskSideEffectLock must use the same
	// PostgreSQL session. Advisory locks are re-entrant within one session;
	// starting this transaction through the pool can select another session
	// and deadlock against the outer task-operation lock.
	tx, err := s.beginInTaskSession(ctx)
	if err != nil {
		return translateBackendConflict(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := fn(tx, s.queries.WithTx(tx)); err != nil {
		return translateBackendConflict(err)
	}
	return translateBackendConflict(tx.Commit(ctx))
}

func insertEvent(ctx context.Context, q *db.Queries, event core.Event) error {
	_, err := insertEventWithID(ctx, q, event)
	return err
}

// insertWorkspaceEventRow and insertDeploymentEvent are the only callers of
// the generated workspace and deployment event inserts. Each checks the
// context actor before any SQL; an actor already named in the row does not
// bypass the check (component-persistence, Actor context).
func insertWorkspaceEventRow(ctx context.Context, q *db.Queries, arg db.InsertWorkspaceEventParams) (db.Event, error) {
	if _, err := store.RequireActor(ctx); err != nil {
		return db.Event{}, fmt.Errorf("workspace event %q: %w", arg.Kind, err)
	}
	inserted, err := q.InsertWorkspaceEvent(ctx, arg)
	if err == nil {
		raiseEventDeadline(q.DB(), arg.WorkspaceID, arg.Kind, arg.PayloadJson, arg.At.Time)
		raiseWorkspaceEventNotice(q.DB(), arg.WorkspaceID, arg.Kind)
	}
	return inserted, err
}

func insertDeploymentEvent(ctx context.Context, q *db.Queries, arg db.InsertDeploymentEventParams) error {
	if _, err := store.RequireActor(ctx); err != nil {
		return fmt.Errorf("deployment event %q: %w", arg.Kind, err)
	}
	return q.InsertDeploymentEvent(ctx, arg)
}

func insertEventWithID(ctx context.Context, q *db.Queries, event core.Event) (int64, error) {
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return 0, fmt.Errorf("task event %q: %w", event.Kind, err)
	}
	if strings.TrimSpace(event.TaskID) == "" {
		return 0, fmt.Errorf("task-bound event %q requires a task id; use insertWorkspaceEvent for workspace-scoped events", event.Kind)
	}
	if event.ActorID == "" {
		event.ActorID = actor.ID
	}
	if event.ActorRole == "" {
		event.ActorRole = actor.Role
	}
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	if event.Payload == nil {
		event.Payload = json.RawMessage(`{}`)
	}
	inserted, err := q.InsertEvent(ctx, db.InsertEventParams{
		TaskID: nullableText(event.TaskID), JobID: nullableText(event.JobID), Kind: event.Kind,
		ActorID: event.ActorID, ActorRole: string(event.ActorRole),
		PayloadJson: event.Payload, At: timestamp(event.At),
	})
	if err != nil {
		return 0, err
	}
	// The saved versions of a task change in the transaction that records the
	// event which brings them.
	if err := applyStaleContextEventTx(ctx, q.DB(), event, false); err != nil {
		return 0, fmt.Errorf("save stale-context versions for %q: %w", event.Kind, err)
	}
	raiseTaskNotice(ctx, q.DB(), event.TaskID)
	raiseEventDeadline(q.DB(), workspace(ctx), event.Kind, event.Payload, event.At)
	event.ID, event.At = inserted.ID, inserted.At.Time
	store.NoteCommittedTaskEvent(ctx, event)
	projection := store.ProjectLineageEvent(inserted.WorkspaceID, event)
	for _, link := range projection.Suppresses {
		if err = q.DeleteLineageLink(ctx, db.DeleteLineageLinkParams{
			WorkspaceID: link.Workspace, SrcType: string(link.SrcType), SrcID: link.SrcID,
			DstType: string(link.DstType), DstID: link.DstID, Kind: link.Kind,
		}); err != nil {
			return 0, err
		}
	}
	for _, link := range projection.Links {
		if err = q.InsertLineageLink(ctx, db.InsertLineageLinkParams{
			WorkspaceID: link.Workspace, SrcType: string(link.SrcType), SrcID: link.SrcID,
			DstType: string(link.DstType), DstID: link.DstID, Kind: link.Kind,
			CreatedByEventID: link.CreatedByEventID, CreatedAt: timestamp(link.CreatedAt),
		}); err != nil {
			return 0, err
		}
	}
	// A history correction is no activity, so its append leaves the task row
	// untouched.
	if event.Kind == store.TaskHistoryCorrected {
		return inserted.ID, nil
	}
	if err = refreshTaskActivityColumns(ctx, q.DB(), event.TaskID); err != nil {
		return 0, err
	}
	return inserted.ID, nil
}

// The two event columns skip history corrections, so a refresh that an ordinary
// write causes later does not turn an old correction into activity.
const refreshTaskActivityColumnsSQL = `UPDATE tasks t SET
	last_event_at=COALESCE((SELECT e.at FROM events e WHERE e.task_id=t.id AND e.kind<>'` + store.TaskHistoryCorrected + `' ORDER BY e.at DESC,e.id DESC LIMIT 1), t.created_at),
	last_event_id=COALESCE((SELECT e.id FROM events e WHERE e.task_id=t.id AND e.kind<>'` + store.TaskHistoryCorrected + `' ORDER BY e.at DESC,e.id DESC LIMIT 1), 0),
	latest_job_stage=COALESCE((SELECT j.stage FROM jobs j WHERE j.task_id=t.id ORDER BY j.started_at DESC,j.id DESC LIMIT 1), ''),
	latest_claim_stage=COALESCE((SELECT w.stage FROM work_orders w WHERE w.workspace_id=t.workspace_id AND w.task_id=t.id AND w.state='claimed' ORDER BY w.execution_started_at DESC NULLS LAST,w.created_at DESC,w.id DESC LIMIT 1), '')
WHERE t.workspace_id=$1 AND t.id=$2`

func refreshTaskActivityColumns(ctx context.Context, exec db.DBTX, taskID string) error {
	if strings.TrimSpace(taskID) == "" {
		return nil
	}
	var present bool
	if err := exec.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='tasks' AND column_name='last_event_at')`).Scan(&present); err != nil {
		return err
	}
	if !present {
		return nil
	}
	// Lock the task row before the aggregate snapshot. FOR NO KEY UPDATE
	// serializes refreshes and does not conflict with the KEY SHARE lock an
	// event insert takes on this row (component-persistence invariants 5 and 20).
	var locked string
	if err := exec.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, workspace(ctx), taskID).Scan(&locked); err != nil {
		return err
	}
	_, err := exec.Exec(ctx, refreshTaskActivityColumnsSQL, workspace(ctx), taskID)
	return err
}

// insertWorkspaceEvent records one task-less event and projects its canonical
// lineage inside the caller's transaction. Task-bound and workspace-scoped
// event insertion stay deliberately separate so a missing task ID cannot turn
// an INSERT ... SELECT into a silent pgx.ErrNoRows rollback.
func insertWorkspaceEvent(ctx context.Context, q *db.Queries, event core.Event) error {
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return fmt.Errorf("workspace event %q: %w", event.Kind, err)
	}
	if event.ActorID == "" {
		event.ActorID = actor.ID
	}
	if event.ActorRole == "" {
		event.ActorRole = actor.Role
	}
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	if event.Payload == nil {
		event.Payload = json.RawMessage(`{}`)
	}
	inserted, err := q.InsertWorkspaceEvent(ctx, db.InsertWorkspaceEventParams{
		WorkspaceID: workspace(ctx), Kind: event.Kind, ActorID: event.ActorID,
		ActorRole: string(event.ActorRole), PayloadJson: event.Payload, At: timestamp(event.At),
	})
	if err != nil {
		return err
	}
	raiseEventDeadline(q.DB(), workspace(ctx), event.Kind, event.Payload, event.At)
	raiseWorkspaceEventNotice(q.DB(), workspace(ctx), event.Kind)
	event.ID, event.At = inserted.ID, inserted.At.Time
	projection := store.ProjectLineageEvent(inserted.WorkspaceID, event)
	for _, link := range projection.Suppresses {
		if err = q.DeleteLineageLink(ctx, db.DeleteLineageLinkParams{
			WorkspaceID: link.Workspace, SrcType: string(link.SrcType), SrcID: link.SrcID,
			DstType: string(link.DstType), DstID: link.DstID, Kind: link.Kind,
		}); err != nil {
			return err
		}
	}
	for _, link := range projection.Links {
		if err = q.InsertLineageLink(ctx, db.InsertLineageLinkParams{
			WorkspaceID: link.Workspace, SrcType: string(link.SrcType), SrcID: link.SrcID,
			DstType: string(link.DstType), DstID: link.DstID, Kind: link.Kind,
			CreatedByEventID: link.CreatedByEventID, CreatedAt: timestamp(link.CreatedAt),
		}); err != nil {
			return err
		}
	}
	return nil
}

func eventFromDB(event db.Event) core.Event {
	return core.Event{
		ID: event.ID, TaskID: event.TaskID.String, JobID: event.JobID.String,
		Kind: event.Kind, ActorID: event.ActorID, ActorRole: core.ActorRole(event.ActorRole),
		Payload: append(json.RawMessage(nil), event.PayloadJson...), At: event.At.Time,
	}
}

func timestamp(value time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: value.UTC(), Valid: true}
}

func nullableTimestamp(value time.Time) pgtype.Timestamptz {
	if value.IsZero() {
		return pgtype.Timestamptz{}
	}
	return timestamp(value)
}

func nullableFloat(value *float64) pgtype.Float8 {
	if value == nil {
		return pgtype.Float8{}
	}
	return pgtype.Float8{Float64: *value, Valid: true}
}

func floatPointer(value pgtype.Float8) *float64 {
	if !value.Valid {
		return nil
	}
	result := value.Float64
	return &result
}

func nullableTime(value pgtype.Timestamptz) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return value.Time
}

func nullableText(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: value != ""}
}

func notFound(err error, format string, args ...any) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf(format+": %w", append(args, store.ErrNotFound)...)
	}
	return err
}

var _ store.Store = (*Store)(nil)
