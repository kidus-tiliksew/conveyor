package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"gopkg.in/yaml.v3"
)

func (s *Store) ListWorkspaces(ctx context.Context) ([]core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspaces")
	rows, err := backendRows(ctx, s.db, `SELECT id,name,config_version,created_at FROM workspaces ORDER BY LOWER(name),id`)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []core.Workspace
	for rows.Next() {
		var w core.Workspace
		if err = rows.Scan(&w.ID, &w.Name, &w.ConfigVersion, &w.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}
func (s *Store) GetWorkspace(ctx context.Context, id string) (core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkspace")
	var w core.Workspace
	err := backendRow(ctx, s.db, `SELECT id,name,config_version,created_at FROM workspaces WHERE id=?`, id).Scan(&w.ID, &w.Name, &w.ConfigVersion, &w.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.ErrNotFound
	}
	return w, translateBackendConflict(err)
}

// upsertRepos keeps the retained install_conveyor column and always writes
// false: the install opt-in is a write-time request, never stored state
// (req-repository-onboarding AC-3.1; component-http-api invariant 31).
func upsertRepos(ctx context.Context, tx *sql.Tx, ws string, repos []config.Repo) error {
	for _, r := range repos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO repos(workspace_id,name,url,github_slug,default_base,install_conveyor) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE url=VALUES(url),github_slug=VALUES(github_slug),default_base=VALUES(default_base),install_conveyor=VALUES(install_conveyor)`, ws, r.Name, r.URL, r.GitHub, r.Base, false); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) BootstrapWorkspaceConfig(ctx context.Context, cfg *config.Config) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "BootstrapWorkspaceConfig")
	if cfg == nil || cfg.Workspace == "" {
		return false, store.ErrWorkspaceRequired
	}
	_, data, err := store.StampPolicyDocument(config.IssuePublication{}, cfg)
	if err != nil {
		return false, err
	}
	seeded := false
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockKey(ctx, tx, "workspace-registry"); err != nil {
			return err
		}
		var existing string
		var archived bool
		err := tx.QueryRowContext(ctx, `SELECT config_yaml,archived FROM workspaces WHERE id=? FOR UPDATE`, cfg.Workspace).Scan(&existing, &archived)
		if err == nil && archived {
			// An archived workspace does not run, so its settings must not
			// stop a start.
			return nil
		}
		if err == nil {
			_, _, err = config.ParseStoredWorkspaceDocument([]byte(existing), cfg, "stored workspace config")
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var existingWorkspaces int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspaces`).Scan(&existingWorkspaces); err != nil {
			return err
		}
		if _, err = writeRow(ctx, tx, rowWrite{table: "workspaces", operation: "INSERT", values: map[string]any{
			"id": cfg.Workspace, "name": cfg.Workspace, "config_yaml": string(data),
		}}); err != nil {
			return err
		}
		if err = upsertRepos(ctx, tx, cfg.Workspace, cfg.Repos); err != nil {
			return err
		}
		// The four default sub-forums commit with the workspace (req-forum
		// AC-2.1).
		if err = seedForumSubforumsTx(ctx, tx, cfg.Workspace, time.Now()); err != nil {
			return err
		}
		// Only the first workspace of an empty registry binds the active
		// owner of the deployment marker. The workspace-registry lock row,
		// which BootstrapIdentity also takes first, serializes the check
		// with identity bootstrap (DEC-75(4)).
		if existingWorkspaces == 0 {
			owner, found, ownerErr := deploymentOwner(ctx, tx)
			if ownerErr != nil {
				return ownerErr
			}
			if found {
				if _, err = activityExec(ctx, tx, cfg.Workspace, `INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES(?,?,'operator')`, cfg.Workspace, owner); err != nil {
					return err
				}
				if err = recordFirstOperator(ctx, tx, cfg.Workspace, owner); err != nil {
					return err
				}
			}
		}
		seeded = true
		raiseTx(tx, changes.Notice{Workspace: cfg.Workspace, Kind: changes.Workspace})
		return nil
	})
	return seeded && err == nil, err
}
func (s *Store) CreateWorkspace(ctx context.Context, id, name string, cfg *config.Config) (core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateWorkspace")
	if id == "" || strings.TrimSpace(name) == "" || cfg == nil {
		return core.Workspace{}, fmt.Errorf("workspace id, name and configuration are required")
	}
	_, data, err := store.StampPolicyDocument(config.IssuePublication{}, cfg)
	if err != nil {
		return core.Workspace{}, err
	}
	var w core.Workspace
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockKey(ctx, tx, "workspace-registry"); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspaces WHERE id=?`, id).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return store.ErrWorkspaceConflict
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		if _, err := writeRow(ctx, tx, rowWrite{table: "workspaces", operation: "INSERT", values: map[string]any{
			"id": id, "name": name, "config_yaml": string(data), "created_at": now,
		}}); err != nil {
			return err
		}
		if err := upsertRepos(ctx, tx, id, cfg.Repos); err != nil {
			return err
		}
		if err := seedForumSubforumsTx(ctx, tx, id, now); err != nil {
			return err
		}
		if credential, ok := store.CredentialFromContext(ctx); ok {
			if _, err := activityExec(ctx, tx, id, `INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES(?,?,'operator')`, id, credential.OwnerUserID); err != nil {
				return err
			}
			if err := recordFirstOperator(ctx, tx, id, credential.OwnerUserID); err != nil {
				return err
			}
		}
		if _, err := appendWorkspaceEvent(ctx, tx, id, "workspace.created", map[string]any{"id": id, "name": name, "config_version": 1}); err != nil {
			return err
		}
		w = core.Workspace{ID: id, Name: name, ConfigVersion: 1, CreatedAt: now}
		raiseTx(tx, changes.Notice{Workspace: id, Kind: changes.Workspace})
		return nil
	})
	return w, err
}

// recordFirstOperator names the operator role of a new workspace on its access
// claim, so an archive that follows at once waits until it can see that role.
func recordFirstOperator(ctx context.Context, tx *sql.Tx, ws, userID string) error {
	claim, err := claimWorkspaceAccess(ctx, tx, ws)
	if err != nil {
		return err
	}
	return claim.recordRole(ctx, tx, userID, core.WorkspaceRoleOperator)
}
func (s *Store) configRow(ctx context.Context) (string, int64, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return "", 0, err
	}
	var data string
	var version int64
	err = backendRow(ctx, s.db, `SELECT config_yaml,config_version FROM workspaces WHERE id=?`, ws).Scan(&data, &version)
	if errors.Is(err, sql.ErrNoRows) {
		err = store.ErrNotFound
	}
	return data, version, translateBackendConflict(err)
}
func (s *Store) WorkspaceConfig(ctx context.Context) (config.VersionedDocument, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceConfig")
	data, version, err := s.configRow(ctx)
	if err != nil {
		return config.VersionedDocument{}, err
	}
	// Legacy harness, setup, and executor keys are dropped before strict
	// decoding (component-runtime; component-persistence).
	doc, err := config.DecodeStoredWorkspaceDocument([]byte(data))
	if err != nil {
		return config.VersionedDocument{}, err
	}
	config.StoredRepositoryDefaults(doc.Repos)
	if doc.Repos == nil {
		doc.Repos = []config.Repo{}
	}
	return config.VersionedDocument{Document: doc, Version: version}, nil
}

// RuntimeConfig composes the stored policy document with the deployment's
// control-plane settings through the shared runtime helper
// (component-runtime; component-persistence).
func (s *Store) RuntimeConfig(ctx context.Context, deployment *config.Config) (*config.Config, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RuntimeConfig")
	if deployment == nil {
		return nil, fmt.Errorf("deployment configuration is required")
	}
	data, _, err := s.configRow(ctx)
	if err != nil {
		return nil, err
	}
	base := *deployment
	base.Workspace, _ = workspace(ctx)
	return config.ParseRuntimeWorkspaceDocument([]byte(data), &base, "stored workspace config")
}
func (s *Store) UpdateWorkspaceConfig(ctx context.Context, expected int64, next *config.Config) (config.UpdateReceipt, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateWorkspaceConfig")
	ws, err := workspace(ctx)
	if err != nil {
		return config.UpdateReceipt{}, err
	}
	if next == nil {
		return config.UpdateReceipt{}, fmt.Errorf("configuration is required")
	}
	var receipt config.UpdateReceipt
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var previous string
		var version int64
		err := tx.QueryRowContext(ctx, `SELECT config_yaml,config_version FROM workspaces WHERE id=? FOR UPDATE`, ws).Scan(&previous, &version)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if version != expected {
			return config.ErrVersionConflict
		}
		var before config.WorkspaceDocument
		if err = yaml.Unmarshal([]byte(previous), &before); err != nil {
			return err
		}
		// The row lock above holds the document this update replaces, so the
		// issue publication turn-on time is stamped from it (AC-8.3).
		next, data, err := store.StampPolicyDocument(before.IssuePublication, next)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE workspaces SET config_yaml=?,config_version=config_version+1 WHERE id=?`, string(data), ws); err != nil {
			return err
		}
		if err = upsertRepos(ctx, tx, ws, next.Repos); err != nil {
			return err
		}
		sections := configDiff(before, next.PolicyDocument())
		// A configuration change, such as enabling the monitor, reaches the
		// timed GitHub fallback (component-persistence, Change notices).
		raiseTx(tx, changes.Notice{Workspace: ws, Kind: changes.Workspace})
		eventID, err := appendWorkspaceEvent(ctx, tx, ws, "config.updated", map[string]any{"from_version": version, "to_version": version + 1, "sections": sections})
		if err != nil {
			return err
		}
		receipt = config.UpdateReceipt{VersionedDocument: config.VersionedDocument{Document: next.PolicyDocument(), Version: version + 1}, EventID: eventID, ActorID: store.ActorFromContext(ctx).ID, Sections: sections}
		return nil
	})
	return receipt, err
}
func appendWorkspaceEvent(ctx context.Context, tx *sql.Tx, ws, kind string, payload map[string]any) (int64, error) {
	actor := store.ActorFromContext(ctx)
	result, err := writeRow(ctx, tx, rowWrite{table: "events_columnstore", operation: "INSERT", values: map[string]any{"workspace_id": ws, "kind": kind, "actor_id": actor.ID, "actor_role": string(actor.Role), "payload_json": []byte(core.JSONPayload(payload)), "at": time.Now().UTC().Truncate(time.Microsecond)}})
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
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
