package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/queue"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// verificationRowsTx reads one task's rows of the tables the command decodes.
// The predicate is task-scoped for every table, so a read's bytes never grow
// with another task's verification rows (component-persistence, Metrics and
// database read accounting).
func verificationRowsTx(ctx context.Context, tx *sql.Tx, ws, task string, tables store.VerificationTableSet) ([]store.VerificationRow, error) {
	var out []store.VerificationRow
	for _, table := range tables {
		rows, err := tx.QueryContext(ctx, "SELECT id,task_id,context_id,run_id,logical_key,state,body,expires_at FROM "+table+" WHERE workspace_id=? AND task_id=? ORDER BY id", ws, task)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			v := store.VerificationRow{Table: table}
			if err = rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.State, &v.Body, &v.ExpiresAt); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
func verificationPutTx(ctx context.Context, tx *sql.Tx, ws string, v store.VerificationRow) error {
	allowed := false
	for _, table := range store.VerificationTables {
		if v.Table == table {
			allowed = true
		}
	}
	if !allowed {
		return store.ErrVerificationInvalid
	}
	switch v.Table {
	case "verification_contexts", "verification_attempts":
		// These tables can be columnstore with no unique key (DEC-139(2)).
		// Every caller holds the task operation lock and the task row, which
		// shares the rows' workspace shard, so the check sees the last write.
		var exists []byte
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM "+v.Table+" WHERE workspace_id=? AND id=? LIMIT 1", ws, v.ID).Scan(&exists)
		if err == nil {
			_, err = tx.ExecContext(ctx, "UPDATE "+v.Table+" SET state=?,body=? WHERE workspace_id=? AND id=?", v.State, []byte(v.Body), ws, v.ID)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return verificationInsertTx(ctx, tx, ws, v, "")
	case "verification_operations":
		return verificationInsertTx(ctx, tx, ws, v, " ON DUPLICATE KEY UPDATE state=VALUES(state),body=VALUES(body)")
	}
	return verificationInsertTx(ctx, tx, ws, v, "")
}

func verificationInsertTx(ctx context.Context, tx *sql.Tx, ws string, v store.VerificationRow, suffix string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO "+v.Table+" (workspace_id,id,task_id,context_id,run_id,logical_key,key_hash,state,body,expires_at) VALUES (?,?,?,?,?,?,?,?,?,?)"+suffix, ws, v.ID, v.TaskID, v.ContextID, v.RunID, v.LogicalKey, store.VerificationStorageKeyHash(v), v.State, []byte(v.Body), v.ExpiresAt)
	return err
}

// verificationOperationScope serves the two operation lookups a registration
// needs from the command's transaction: the row that owns a logical key
// anywhere in the workspace, and another task's unresolved operations for one
// subject, step, and target (component-verification-service).
type verificationOperationScope struct {
	tx   *sql.Tx
	ws   string
	task string
}

const verificationOperationColumns = "id,task_id,context_id,run_id,logical_key,state,body,expires_at"

func scanVerificationOperationRow(rows *sql.Rows) (store.VerificationRow, error) {
	v := store.VerificationRow{Table: "verification_operations"}
	err := rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.State, &v.Body, &v.ExpiresAt)
	return v, err
}

func (s verificationOperationScope) VerificationOperationByKey(ctx context.Context, key string) (store.VerificationRow, bool, error) {
	v := store.VerificationRow{Table: "verification_operations"}
	err := s.tx.QueryRowContext(ctx, "SELECT "+verificationOperationColumns+" FROM verification_operations WHERE workspace_id=? AND key_hash=? LIMIT 1", s.ws, store.VerificationOperationKeyHash(key)).Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.State, &v.Body, &v.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.VerificationRow{}, false, nil
	}
	if err != nil {
		return store.VerificationRow{}, false, err
	}
	return v, true, nil
}

func (s verificationOperationScope) UnresolvedVerificationOperations(ctx context.Context, subjectKey, stepID, target string) ([]store.VerificationRow, error) {
	rows, err := s.tx.QueryContext(ctx, "SELECT "+verificationOperationColumns+" FROM verification_operations WHERE workspace_id=? AND task_id<>? AND state NOT IN ('applied','not_applied','completed') AND JSON_EXTRACT_STRING(body,'SubjectKey')=? AND JSON_EXTRACT_STRING(body,'StepID')=? AND JSON_EXTRACT_STRING(body,'Target')=? ORDER BY id", s.ws, s.task, subjectKey, stepID, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.VerificationRow
	for rows.Next() {
		v, err := scanVerificationOperationRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// verificationScopeTx takes the task command lock and the task row, then
// checks the claim. A command reads and writes only its own task's
// verification rows, which the task lock serializes, so it takes no
// workspace lock.
func (s *Store) verificationScopeTx(ctx context.Context, tx *sql.Tx, a store.VerificationAccess, write bool, reconcile ...bool) (core.WorkOrder, error) {
	return s.verificationCommandScopeTx(ctx, tx, a, write, false, len(reconcile) == 1 && reconcile[0])
}

// verificationCommandScopeTx is verificationScopeTx for a command that may
// register an operation. A registration reads other tasks' operations through
// verificationOperationScope, so registers also takes the workspace
// verification lock. It takes that lock after the task command lock and before
// the task row, in the order chunk expiry uses. Registrations then serialize
// across the workspace, and every other command waits only on its own task.
// Only a registration adds an operation row or a logical key. A command of
// another task changes only the state of that task's operations, and a
// registration reads each foreign row once, so it sees the state from before
// or after that change, as either serial order would give
// (component-verification-service; component-persistence).
func (s *Store) verificationCommandScopeTx(ctx context.Context, tx *sql.Tx, a store.VerificationAccess, write, registers, reconcile bool) (core.WorkOrder, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	if err = s.lockTaskOperation(ctx, tx, ws, a.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	if registers {
		if err = lockKey(ctx, tx, "verification:"+ws); err != nil {
			return core.WorkOrder{}, err
		}
	}
	var found string
	if err = tx.QueryRowContext(ctx, "SELECT id FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE", ws, a.TaskID).Scan(&found); err != nil {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	if a.UserID != "" && a.WorkOrderID == "" {
		return core.WorkOrder{}, nil
	}
	order, err := getOrderRow(ctx, tx, a.WorkOrderID)
	if err != nil {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	if a.UserID != "" {
		return order, nil
	}
	if reconcile {
		err = store.VerifyVerificationClaimLoss(ctx, a, core.Task{ID: found, Workspace: ws}, order, time.Now().UTC())
	} else {
		task, e := getTaskRow(ctx, tx, found)
		if e != nil {
			return core.WorkOrder{}, e
		}
		err = store.VerifyVerificationClaim(ctx, a, task, order, write, time.Now().UTC())
	}
	return order, err
}

type verificationSecretSnapshot []string

func (s verificationSecretSnapshot) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	return s, nil
}
func (s *Store) ApplyVerification(ctx context.Context, c store.VerificationCommand) (store.VerificationReceipt, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApplyVerification")
	return taskops.ExecuteVerification(ctx, s, c.Access.TaskID, c.Kind, func(lease taskops.TaskLease) (store.VerificationReceipt, error) {
		return s.applyVerification(ctx, lease, c)
	})
}

func (s *Store) applyVerification(ctx context.Context, lease taskops.TaskLease, c store.VerificationCommand) (store.VerificationReceipt, error) {
	if !lease.ValidForCommand(c.Access.TaskID, "verification."+c.Kind) {
		return store.VerificationReceipt{}, store.ErrVerificationAccess
	}
	if err := store.BindVerificationEvidenceAuthority(ctx, s, &c); err != nil {
		return store.VerificationReceipt{}, err
	}
	authority, err := store.LoadVerificationAuthority(ctx, s, c)
	if err != nil {
		return store.VerificationReceipt{}, err
	}
	secrets, err := s.ListGitHubAppKeysForRedaction(ctx)
	if err != nil {
		return store.VerificationReceipt{}, err
	}
	var result store.VerificationReceipt
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		order, err := s.verificationCommandScopeTx(ctx, tx, c.Access, c.Kind != store.VerificationSeal, c.Kind == store.VerificationPrepareOperation, c.Kind == store.VerificationReconcileClaimLoss)
		if err != nil && c.Kind == store.VerificationSeal && order.ID != "" {
			// component-verification-service: only the exact retained checkpoint claim may replay.
			task, e := getTaskRow(ctx, tx, c.Access.TaskID)
			if e != nil {
				return err
			}
			rows, e := verificationRowsTx(ctx, tx, documentWorkspace(ctx), c.Access.TaskID, store.VerificationReplayTables)
			if e != nil {
				return err
			}
			if store.VerifyVerificationCheckpointReplay(ctx, c.Access, task, order, rows, c.ContextID, time.Now().UTC()) == nil {
				err = nil
			}
		}
		if err != nil {
			return err
		}
		if store.VerificationPermissionCommand(c) {
			tr, e := getTaskRow(ctx, tx, c.Access.TaskID)
			if e != nil {
				return e
			}
			if e = store.BindVerificationPermissionOrder(ctx, &c, tr, order, time.Now().UTC()); e != nil {
				return e
			}
		}
		if err = store.VerifyVerificationAuthority(c, authority, order); err != nil {
			return err
		}
		store.BindVerificationAuthority(&c, authority, order)
		ws := documentWorkspace(ctx)
		rows, err := verificationRowsTx(ctx, tx, ws, c.Access.TaskID, store.VerificationCommandTables(c))
		if err != nil {
			return err
		}
		c.SubmittedHeadSHA = order.HeadSHA
		mutation, err := store.PrepareVerificationMutation(ctx, verificationSecretSnapshot(secrets), verificationOperationScope{tx: tx, ws: ws, task: c.Access.TaskID}, c, rows, time.Now().UTC())
		if err != nil {
			return err
		}
		if c.Kind == store.VerificationSeal && len(mutation.Rows) > 0 {
			c = store.VerificationSealedCommand(c, mutation)
			if err = s.completeVerificationTx(ctx, tx, c, order, rows); err != nil {
				return err
			}
		}
		result = mutation.Receipt
		if len(mutation.Rows) == 0 && len(mutation.DeleteChunks) == 0 {
			return nil
		}
		for _, a := range mutation.Artifacts {
			artifact, err := prepareArtifact(ctx, a.Artifact, a.Content)
			if err != nil {
				return err
			}
			if err = insertArtifactTx(ctx, tx, artifact, a.Content); err != nil {
				return err
			}
		}
		for _, ref := range mutation.ArtifactReferences {
			var content []byte
			if err = tx.QueryRowContext(ctx, "SELECT content FROM artifacts WHERE workspace_id=? AND id=?", ws, ref.ArtifactID).Scan(&content); err != nil {
				return store.ErrVerificationAccess
			}
			if err = store.VerifyRetainedVerificationArtifact(ref, content); err != nil {
				return err
			}
		}
		if err = store.VerificationFault(ctx, "artifact"); err != nil {
			return err
		}
		for _, row := range mutation.Rows {
			if err = verificationPutTx(ctx, tx, ws, row); err != nil {
				return err
			}
		}
		for _, id := range mutation.DeleteChunks {
			if _, err = tx.ExecContext(ctx, "DELETE FROM verification_upload_chunks WHERE workspace_id=? AND id=?", ws, id); err != nil {
				return err
			}
		}
		if err = store.VerificationFault(ctx, "evidence"); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, mutation.Event); err != nil {
			return err
		}
		for _, e := range mutation.GrantEvents {
			if err = taskEvent(ctx, tx, e); err != nil {
				return err
			}
		}
		if err = store.VerificationFault(ctx, "event"); err != nil {
			return err
		}

		if c.Kind == store.VerificationWriteEvidence || mutation.Publication != nil {
			sourceID := ""
			if mutation.Publication != nil {
				sourceID = mutation.Publication.ID
			}
			if err = s.deliveryIntentTx(ctx, tx, c.Access.TaskID, append(rows, mutation.Rows...), sourceID); err != nil {
				return err
			}
		}

		return store.VerificationFault(ctx, "queue")
	})
	if err != nil {
		return store.VerificationReceipt{}, err
	}
	return result, nil
}
func (s *Store) ReadVerification(ctx context.Context, a store.VerificationAccess, id string) (store.VerificationSnapshot, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadVerification")
	if err := store.AuthorizeVerificationUserRead(ctx, s, a); err != nil {
		return store.VerificationSnapshot{}, err
	}
	var result store.VerificationSnapshot
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		order, err := s.verificationScopeTx(ctx, tx, a, false)
		if err != nil {
			return err
		}
		rows, err := verificationRowsTx(ctx, tx, documentWorkspace(ctx), a.TaskID, store.VerificationSnapshotTables)
		if err != nil {
			return err
		}
		store.NoteVerificationRead(store.VerificationReadRows, documentWorkspace(ctx), a.TaskID, len(rows))
		result, err = store.VerificationReadSnapshot(rows, a, id, order.Stage)
		if err != nil {
			return err
		}
		if len(result.Publications) > 0 {
			sources := make([]string, 0, len(result.Publications))
			for _, p := range result.Publications {
				sources = append(sources, p.ID)
			}
			deliveries, e := deliveryMetadataBatchTx(ctx, tx, a.TaskID, sources)
			if e != nil {
				return e
			}
			for i := range result.Publications {
				p := &result.Publications[i]
				if d, found := deliveries[p.ID]; found && d.ContextID == p.ContextID {
					delivery := d
					p.Delivery = &delivery
				}
			}
		}
		return nil
	})
	return result, err
}
func (s *Store) ReadVerificationArtifact(ctx context.Context, a store.VerificationAccess, evidenceID, artifactID string) (core.Artifact, []byte, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadVerificationArtifact")
	if err := store.AuthorizeVerificationUserRead(ctx, s, a); err != nil {
		return core.Artifact{}, nil, err
	}
	var artifact core.Artifact
	var content []byte
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		order, err := s.verificationScopeTx(ctx, tx, a, false)
		if err != nil {
			return err
		}
		ws := documentWorkspace(ctx)
		rows, err := verificationRowsTx(ctx, tx, ws, a.TaskID, store.VerificationArtifactTables)
		if err != nil {
			return err
		}
		if err = store.VerificationArtifactAccess(rows, a, evidenceID, artifactID, order.Stage); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, "SELECT name,content_type,size_bytes,content,created_at FROM artifacts WHERE workspace_id=? AND id=?", ws, artifactID).Scan(&artifact.Name, &artifact.ContentType, &artifact.SizeBytes, &content, &artifact.CreatedAt)
		if err != nil {
			return store.ErrVerificationAccess
		}
		if fmt.Sprintf("%x", sha256.Sum256(content)) != artifactID {
			return fmt.Errorf("verification artifact integrity failure")
		}
		artifact.ContentType = store.VerificationArtifactMedia(rows, evidenceID, artifactID)
		artifact.ID = artifactID
		artifact.Workspace = ws
		artifact.TaskID = a.TaskID
		artifact.Role = core.ArtifactRoleTypedVerificationEvidence
		return nil
	})
	if err != nil {
		return core.Artifact{}, nil, err
	}
	return artifact, content, nil
}

func (s *Store) ReconcileVerificationClaims(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReconcileVerificationClaims")
	if _, err := store.VerificationReconciliationCommands(ctx, nil); err != nil {
		return 0, err
	}
	taskIDs, err := s.verificationClaimTaskIDs(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, taskID := range taskIDs {
		observeVerificationClaimRead(documentWorkspace(ctx), taskID)
		var rows []store.VerificationRow
		err = s.withTx(ctx, func(tx *sql.Tx) error {
			var e error
			rows, e = verificationRowsTx(ctx, tx, documentWorkspace(ctx), taskID, store.VerificationClaimTables)
			return e
		})
		if err != nil {
			return count, err
		}
		commands, err := store.VerificationReconciliationCommands(ctx, rows)
		if err != nil {
			return count, err
		}
		for _, c := range commands {
			if _, err = s.ApplyVerification(ctx, c); err != nil {
				if errors.Is(err, store.ErrVerificationState) {
					continue
				}
				return count, err
			}
			count++
		}
	}
	return count, nil
}

// deliveryLatestRowTx reads only the newest generation of one pull-request key:
// a run acts on the latest generation and never decodes the superseded ones
// (component-verification-publication; component-persistence, Metrics and
// database read accounting).
func deliveryLatestRowTx(ctx context.Context, tx *sql.Tx, ws, key string) (core.VerificationDelivery, bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT body FROM verification_publication_deliveries WHERE workspace_id=? AND pr_key=? AND state<>'superseded' ORDER BY generation DESC LIMIT 1`, ws, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return core.VerificationDelivery{}, false, nil
	}
	if err != nil {
		return core.VerificationDelivery{}, false, err
	}
	var d core.VerificationDelivery
	if err = json.Unmarshal(raw, &d); err != nil {
		return core.VerificationDelivery{}, false, err
	}
	store.NoteVerificationRead(store.VerificationReadDelivery, ws, d.TaskID, 1)
	return d, true, nil
}

func deliveryRowsTx(ctx context.Context, tx *sql.Tx, ws, key string) ([]core.VerificationDelivery, error) {
	rows, err := tx.QueryContext(ctx, `SELECT body FROM verification_publication_deliveries WHERE workspace_id=? AND pr_key=? ORDER BY generation`, ws, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ds []core.VerificationDelivery
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var d core.VerificationDelivery
		if err = json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return ds, rows.Err()
}

// putDelivery updates the delivery row with d's ID or inserts it. The table
// can be columnstore with no unique key (DEC-139(2)), so every caller holds the
// "verification-publication:" lock of d's pull-request key: deliveryIntentTx,
// RunVerificationDelivery, and ReconcileVerificationDeliveries.
func putDelivery(ctx context.Context, tx *sql.Tx, d core.VerificationDelivery) error {
	body, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if len(body) > 32768 {
		return store.ErrVerificationInvalid
	}
	var exists []byte
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM verification_publication_deliveries WHERE workspace_id=? AND id=? LIMIT 1`, d.WorkspaceID, d.ID).Scan(&exists)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE verification_publication_deliveries SET state=?,body=?,next_attempt_at=? WHERE workspace_id=? AND id=?`, d.State, body, d.NextAttemptAt, d.WorkspaceID, d.ID)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO verification_publication_deliveries(workspace_id,id,task_id,context_id,source_publication_id,pr_key,generation,state,body,next_attempt_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, d.WorkspaceID, d.ID, d.TaskID, d.ContextID, d.SourcePublicationID, store.VerificationDeliveryKey(d.Repository, d.PullRequestNumber), d.Generation, d.State, body, d.NextAttemptAt)
	return err
}
func (s *Store) deliveryIntentTx(ctx context.Context, tx *sql.Tx, task string, rows []store.VerificationRow, sourceID string) error {
	ws := documentWorkspace(ctx)
	events, err := documentTaskEvents(ctx, tx, task)
	if err != nil {
		return err
	}
	pr, found := store.VerificationPRFromEvents(events)
	if !found {
		return nil
	}
	if err = lockKey(ctx, tx, "verification-publication:"+ws+":"+store.VerificationDeliveryKey(pr.Repository, pr.Number)); err != nil {
		return err
	}
	prior, err := deliveryRowsTx(ctx, tx, ws, store.VerificationDeliveryKey(pr.Repository, pr.Number))
	if err != nil {
		return err
	}
	added, updates, err := store.PrepareVerificationDelivery(ws, task, pr, rows, prior, sourceID, time.Now().UTC())
	if err != nil {
		return err
	}
	for _, v := range added {
		if err = verificationPutTx(ctx, tx, ws, v); err != nil {
			return err
		}
	}
	for _, d := range updates {
		if err = putDelivery(ctx, tx, d); err != nil {
			return err
		}
		if d.State == "pending" {
			a := store.VerificationDeliveryArgs(d)
			if _, err = logqueue.Enqueue(logTx(ctx, tx), s.log, ws, a.Kind(), a.UniqueKey(), a, 5, time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *Store) RecordVerificationPullRequest(ctx context.Context, e core.Event) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordVerificationPullRequest")
	if _, ok := store.WorkspaceFromContext(ctx); !ok || e.Kind != "pull_request.opened" {
		return store.ErrVerificationAccess
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.verificationScopeTx(ctx, tx, store.VerificationAccess{TaskID: e.TaskID, UserID: "internal-publication"}, false); err != nil {
			return err
		}
		if e.JobID != "" {
			var task string
			if err := tx.QueryRowContext(ctx, `SELECT task_id FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), e.JobID).Scan(&task); err != nil || task != e.TaskID {
				return store.ErrVerificationAccess
			}
		}
		if err := insertEvent(ctx, tx, e); err != nil {
			return err
		}
		rows, err := verificationRowsTx(ctx, tx, documentWorkspace(ctx), e.TaskID, store.VerificationDeliveryTables)
		if err != nil {
			return err
		}
		if err = s.deliveryIntentTx(ctx, tx, e.TaskID, rows, ""); err != nil {
			return err
		}
		return store.VerificationFault(ctx, "queue")
	})
}
func (s *Store) TranslateVerificationPublication(ctx context.Context, p store.VerificationPublication) error {
	ctx = dbmetrics.WithReadLabel(ctx, "TranslateVerificationPublication")
	if _, ok := store.WorkspaceFromContext(ctx); !ok {
		return store.ErrVerificationAccess
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.verificationScopeTx(ctx, tx, store.VerificationAccess{TaskID: p.TaskID, UserID: "internal-publication"}, false); err != nil {
			return err
		}
		rows, err := verificationRowsTx(ctx, tx, documentWorkspace(ctx), p.TaskID, store.VerificationDeliveryTables)
		if err != nil {
			return err
		}
		return s.deliveryIntentTx(ctx, tx, p.TaskID, rows, p.ID)
	})
}
func (s *Store) RunVerificationDelivery(ctx context.Context, a queue.VerificationPublicationArgs, fn func(*core.VerificationDelivery, func(string, core.VerificationDelivery) error) error) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RunVerificationDelivery")
	ws, err := workspace(ctx)
	if err != nil || !a.ValidWorkspace(ws) {
		return store.ErrVerificationAccess
	}
	var tx *sql.Tx
	key := store.VerificationDeliveryKey(a.Repository, a.PullRequestNumber)
	begin := func() error {
		var e error
		tx, e = s.db.BeginTx(ctx, nil)
		if e != nil {
			return translateBackendConflict(e)
		}
		s.beginNotices(tx)
		return translateBackendConflict(lockKey(ctx, tx, "verification-publication:"+ws+":"+key))
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
			finishNotices(tx, false)
		}
	}()
	// commit publishes the transaction's notices only after it committed.
	commit := func() error {
		e := commitTx(ctx, tx)
		finishNotices(tx, e == nil)
		return translateBackendConflict(e)
	}
	if err = begin(); err != nil {
		return err
	}
	load := func() (core.VerificationDelivery, bool, error) {
		d, ok, e := deliveryLatestRowTx(ctx, tx, ws, key)
		if e != nil {
			return core.VerificationDelivery{}, false, translateBackendConflict(e)
		}
		return d, ok, nil
	}
	current, ok, err := load()
	if err != nil {
		return err
	}
	if !ok {
		return commit()
	}
	view := current
	check := func() error {
		latest, ok, e := load()
		if e != nil {
			return e
		}
		if !ok || latest.ID != current.ID || latest.Generation != current.Generation {
			return store.ErrVerificationConflict
		}
		return nil
	}
	save := func(command string, next core.VerificationDelivery) error {
		if command == "check" {
			return check()
		}
		updated, e := store.AdvanceVerificationDelivery(current, command, next, time.Now().UTC())
		if e != nil {
			return e
		}
		if e = putDelivery(ctx, tx, updated); e != nil {
			return translateBackendConflict(e)
		}
		current = updated
		view = updated
		if command == "attempt" {
			if e = commit(); e != nil {
				return e
			}
			tx = nil
			if e = begin(); e != nil {
				return e
			}
			return check()
		}
		return nil
	}
	if err = fn(&view, save); err != nil {
		return translateBackendConflict(err)
	}
	return commit()
}

// ReconcileVerificationDeliveries converges due deliveries for each
// pull-request key. Older generations supersede; a terminal head mismatch is
// not retried. A pending or retrying delivery whose job it enqueues is drift
// and is reported after the commit.
//
// The pass never waits on a delivery lock (component-verification-publication
// invariant 12). It reads the due window without a lock, then gives each key
// its own short transaction on its own connection that tries the key's lock
// for at most keyLockWait and skips the key when another transaction keeps
// it, such as a handler waiting on GitHub. No transaction of the pass holds an
// event-log position lock while it waits for a key. After every other key
// commits, a skipped key makes the pass return ErrVerificationDeliveryBusy, so
// its caller runs it again.
func (s *Store) ReconcileVerificationDeliveries(ctx context.Context) error {
	ctx = dbmetrics.WithReadLabel(ctx, "ReconcileVerificationDeliveries")
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	now := store.VerificationDeliveryNow(ctx)
	var candidates []verificationDeliveryDue
	if err = s.withTx(ctx, func(tx *sql.Tx) error {
		var e error
		candidates, e = verificationDeliveryDueTx(ctx, tx, ws, now)
		return e
	}); err != nil {
		return err
	}
	byKey := make(map[string][]verificationDeliveryDue)
	var keys []string
	for _, c := range candidates {
		if _, ok := byKey[c.Key]; !ok {
			keys = append(keys, c.Key)
		}
		byKey[c.Key] = append(byKey[c.Key], c)
	}
	busy := false
	for _, key := range keys {
		var repaired, discarded []string
		held, err := s.withKeyTx(ctx, "verification-publication:"+ws+":"+key, func(tx *sql.Tx) error {
			latest, err := verificationDeliveryLatestGenerationTx(ctx, tx, ws, key)
			if err != nil {
				return err
			}
			// Read the rows again under the key lock: the due read took none.
			ds, err := verificationDeliveryBodiesTx(ctx, tx, ws, byKey[key])
			if err != nil {
				return err
			}
			put := func(d core.VerificationDelivery) error { return putDelivery(ctx, tx, d) }
			for _, d := range ds {
				rowRepaired, rowDiscarded, err := store.ReconcileVerificationDeliveryRow(logTx(ctx, tx), s.log, d, latest, now, put)
				if err != nil {
					return err
				}
				if rowRepaired {
					repaired = append(repaired, d.TaskID)
				}
				if rowDiscarded {
					discarded = append(discarded, d.TaskID)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !held {
			busy = true
			continue
		}
		for _, taskID := range repaired {
			store.ReportDriftRepair(ctx, store.DriftVerificationDeliveryWithoutJob.For(taskID))
		}
		for _, taskID := range discarded {
			store.ReportDriftRepair(ctx, store.DriftVerificationDeliveryDiscarded.For(taskID))
		}
	}
	if busy {
		return store.ErrVerificationDeliveryBusy
	}
	return nil
}

// verificationDeliveryDue is one due delivery without its retained body.
type verificationDeliveryDue struct {
	Key        string
	Generation int
	State      string
	Due        time.Time
}

func verificationDeliveryLatestGenerationTx(ctx context.Context, tx *sql.Tx, ws, key string) (int, error) {
	var generation int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(generation),0) FROM verification_publication_deliveries WHERE workspace_id=? AND pr_key=?`, ws, key).Scan(&generation)
	return generation, err
}

func scanVerificationDeliveryDue(rows *sql.Rows) ([]verificationDeliveryDue, error) {
	defer rows.Close()
	var out []verificationDeliveryDue
	for rows.Next() {
		var d verificationDeliveryDue
		var due sql.NullTime
		if err := rows.Scan(&d.Key, &d.Generation, &d.State, &due); err != nil {
			return nil, err
		}
		if due.Valid {
			d.Due = due.Time
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func mergeVerificationDeliveryDue(pending, failed []verificationDeliveryDue, window int) []verificationDeliveryDue {
	out := append(append([]verificationDeliveryDue{}, pending...), failed...)
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Due.Equal(out[j].Due) {
			return out[i].Due.Before(out[j].Due)
		}
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Generation < out[j].Generation
	})
	if len(out) > window {
		out = out[:window]
	}
	return out
}

// verificationDeliveryDueTx selects the bounded due window without a retained
// body: older generations still to settle, the newest pending or retrying rows
// whose stream has no unfinished job, and the newest failed rows whose retry
// time passed. The unfinished delivery streams come from the job index, so a
// row an unfinished job serves takes no place in the window and rows past the
// first 100 are reached. A stream missing from the index reads as finished;
// the row then takes a place, and Enqueue's own fold adds no second job
// (component-verification-publication invariants 19 and 27).
func verificationDeliveryDueTx(ctx context.Context, tx *sql.Tx, ws string, now time.Time) ([]verificationDeliveryDue, error) {
	window := store.VerificationDeliveryReconcileWindow
	active, err := verificationDeliveryActiveKeysTx(ctx, tx, ws)
	if err != nil {
		return nil, err
	}
	const newer = `EXISTS (SELECT 1 FROM verification_publication_deliveries n WHERE n.workspace_id=d.workspace_id AND n.pr_key=d.pr_key AND n.generation>d.generation)`
	olderRows, err := tx.QueryContext(ctx, `SELECT d.pr_key, d.generation, d.state, d.next_attempt_at FROM verification_publication_deliveries d WHERE d.workspace_id=? AND d.state IN ('pending','retrying','failed') AND `+newer+` ORDER BY COALESCE(d.next_attempt_at,'1970-01-01 00:00:00'), d.pr_key, d.generation LIMIT ?`, ws, window)
	if err != nil {
		return nil, err
	}
	older, err := scanVerificationDeliveryDue(olderRows)
	if err != nil {
		return nil, err
	}
	excluded := ""
	args := []any{ws}
	if len(active) > 0 {
		excluded = ` AND d.pr_key NOT IN (` + paddedPlaceholders(len(active)) + `)`
		for _, key := range padStrings(active) {
			args = append(args, key)
		}
	}
	args = append(args, window)
	pendingRows, err := tx.QueryContext(ctx, `SELECT d.pr_key, d.generation, d.state, d.next_attempt_at FROM verification_publication_deliveries d WHERE d.workspace_id=? AND d.state IN ('pending','retrying') AND NOT `+newer+excluded+` ORDER BY COALESCE(d.next_attempt_at,'1970-01-01 00:00:00'), d.pr_key, d.generation LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	pending, err := scanVerificationDeliveryDue(pendingRows)
	if err != nil {
		return nil, err
	}
	failedRows, err := tx.QueryContext(ctx, `SELECT d.pr_key, d.generation, d.state, d.next_attempt_at FROM verification_publication_deliveries d WHERE d.workspace_id=? AND d.state='failed' AND d.next_attempt_at<=? AND NOT `+newer+` ORDER BY d.next_attempt_at, d.pr_key, d.generation LIMIT ?`, ws, now, window)
	if err != nil {
		return nil, err
	}
	failed, err := scanVerificationDeliveryDue(failedRows)
	if err != nil {
		return nil, err
	}
	out := mergeVerificationDeliveryDue(append(older, pending...), failed, window)
	store.NoteVerificationRead(store.VerificationReadDue, ws, "", len(out))
	return out, nil
}

// verificationDeliveryActiveKeysTx returns the pull-request key of every
// delivery stream the job index records as unfinished.
func verificationDeliveryActiveKeysTx(ctx context.Context, tx *sql.Tx, ws string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT stream_id FROM event_log_job_index WHERE workspace_id=? AND state IN ('available','scheduled','running') AND kind=?`, ws, queue.VerificationPublicationArgs{}.Kind())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var stream string
		if err = rows.Scan(&stream); err != nil {
			return nil, err
		}
		if key, ok := store.VerificationDeliveryStreamKey(stream); ok {
			keys = append(keys, key)
		}
	}
	return keys, rows.Err()
}

// verificationDeliveryBodiesTx decodes the retained body of exactly the due
// rows this pass acts on, in one statement, and returns them in the due order
// phase one selected. Every other row of the same pull-request key keeps its
// body on the server.
func verificationDeliveryBodiesTx(ctx context.Context, tx *sql.Tx, ws string, candidates []verificationDeliveryDue) ([]core.VerificationDelivery, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	clauses := make([]string, 0, len(candidates))
	args := make([]any, 0, 1+2*len(candidates))
	args = append(args, ws)
	for _, c := range candidates {
		clauses = append(clauses, `(pr_key=? AND generation=?)`)
		args = append(args, c.Key, c.Generation)
	}
	rows, err := tx.QueryContext(ctx, `SELECT pr_key, generation, body FROM verification_publication_deliveries WHERE workspace_id=? AND (`+strings.Join(clauses, " OR ")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	order := make(map[verificationDeliveryRow]int, len(candidates))
	for index, c := range candidates {
		order[verificationDeliveryRow{c.Key, c.Generation}] = index
	}
	type decoded struct {
		index int
		d     core.VerificationDelivery
	}
	var found []decoded
	for rows.Next() {
		var key string
		var generation int
		var raw []byte
		if err = rows.Scan(&key, &generation, &raw); err != nil {
			return nil, err
		}
		index, ok := order[verificationDeliveryRow{key, generation}]
		if !ok {
			continue
		}
		var d core.VerificationDelivery
		if err = json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		found = append(found, decoded{index: index, d: d})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(found, func(i, j int) bool { return found[i].index < found[j].index })
	out := make([]core.VerificationDelivery, 0, len(found))
	for _, f := range found {
		out = append(out, f.d)
	}
	store.NoteVerificationRead(store.VerificationReadBodies, ws, "", len(out))
	return out, nil
}

// verificationDeliveryRow identifies one stored delivery generation.
type verificationDeliveryRow struct {
	Key        string
	Generation int
}
