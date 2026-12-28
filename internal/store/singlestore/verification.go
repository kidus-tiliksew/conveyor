package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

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
		rows, err := verificationTableRowsTx(ctx, tx, ws, task, verificationTableRead{table: table})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// verificationTableRead narrows the read of one table. body is the SQL
// expression to select in place of the body column, and filter is a condition
// added to the task's own.
type verificationTableRead struct {
	table      string
	body       string
	bodyArgs   []any
	filter     string
	filterArgs []any
}

func verificationTableRowsTx(ctx context.Context, tx *sql.Tx, ws, task string, read verificationTableRead) ([]store.VerificationRow, error) {
	body, filter := "body", ""
	if read.body != "" {
		body = read.body
	}
	if read.filter != "" {
		filter = " AND " + read.filter
	}
	args := append(append([]any{}, read.bodyArgs...), ws, task)
	rows, err := tx.QueryContext(ctx, "SELECT id,task_id,context_id,run_id,logical_key,state,"+body+",expires_at FROM "+read.table+" WHERE workspace_id=? AND task_id=?"+filter+" ORDER BY id", append(args, read.filterArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.VerificationRow
	for rows.Next() {
		v := store.VerificationRow{Table: read.table}
		// A body the read leaves out is NULL, which json.RawMessage cannot scan.
		var raw []byte
		if err = rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.State, &raw, &v.ExpiresAt); err != nil {
			return nil, err
		}
		v.Body = raw
		out = append(out, v)
	}
	return out, rows.Err()
}

// verificationCommandRowsTx reads the rows a command's mutation decodes. An
// ordinary new evidence save receives every row's identity and state but only
// the bodies it decodes, so its bytes do not grow by the bodies of the task's
// history. Every other command reads its tables whole. The choice never refuses
// a command: the mutation gives every refusal.
func verificationCommandRowsTx(ctx context.Context, tx *sql.Tx, ws string, c store.VerificationCommand) ([]store.VerificationRow, error) {
	task := c.Access.TaskID
	save, ok := verificationNewSaveOf(c)
	if ok {
		// A retry compares the saved batch with items whose IDs the redactor may
		// have changed, so it needs the whole read.
		var exists []byte
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM verification_evidence WHERE workspace_id=? AND task_id=? AND id=? LIMIT 1", ws, task, save.batchID).Scan(&exists)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		ok = errors.Is(err, sql.ErrNoRows)
	}
	if !ok {
		return verificationRowsTx(ctx, tx, ws, task, store.VerificationCommandTables(c))
	}
	reads := []verificationTableRead{
		{table: "verification_contexts"},
		{table: "verification_attempts", body: "CASE WHEN id=? THEN body END", bodyArgs: []any{c.RunID}},
	}
	if c.Kind == store.VerificationWriteEvidence {
		evidence := verificationTableRead{table: "verification_evidence", body: "CASE WHEN state='finalized' AND run_id=? THEN body END", bodyArgs: []any{c.RunID}}
		if save.artifacts {
			// An item may name an artifact any earlier evidence of the task holds.
			evidence.body = "CASE WHEN state='finalized' AND run_id=? THEN body WHEN state='evidence' AND JSON_LENGTH(JSON_EXTRACT_JSON(body,'Envelope','artifacts'))>0 THEN body END"
		}
		reads = append(reads,
			verificationTableRead{table: "verification_operations", body: "NULL"},
			evidence,
			verificationTableRead{table: "verification_evidence_links"},
			verificationTableRead{table: "verification_publications"},
		)
	}
	if len(save.uploads) > 0 {
		reads = append(reads, verificationTableRead{table: "verification_upload_chunks", filter: "logical_key IN (?" + strings.Repeat(",?", len(save.uploads)-1) + ")", filterArgs: save.uploads})
	}
	var out []store.VerificationRow
	for _, read := range reads {
		rows, err := verificationTableRowsTx(ctx, tx, ws, task, read)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// verificationNewSave is what a narrow read needs to know about a save.
type verificationNewSave struct {
	// batchID is the row that exists only when the command is a retry.
	batchID string
	uploads []any
	// artifacts reports that an item names artifacts.
	artifacts bool
}

// verificationNewSaveOf reports false for a command whose shape is unusual, or
// that carries an operator observation, whose rules decode more rows.
func verificationNewSaveOf(c store.VerificationCommand) (verificationNewSave, bool) {
	var save verificationNewSave
	if c.OperatorObservation != nil {
		return save, false
	}
	for _, artifact := range c.Artifacts {
		save.uploads = append(save.uploads, artifact.UploadID)
	}
	switch c.Kind {
	case store.VerificationFinalizeArtifact:
		if len(c.Artifacts) != 1 {
			return save, false
		}
		save.batchID = "finalization:" + c.RunID + ":" + c.Artifacts[0].UploadID
		return save, true
	case store.VerificationWriteEvidence:
		if len(c.Evidence) == 0 || len(c.Evidence) > 100 {
			return save, false
		}
		save.batchID = "submission:" + c.RunID + ":" + c.Key
		for _, raw := range c.Evidence {
			var item map[string]json.RawMessage
			if json.Unmarshal(raw, &item) != nil {
				return save, false
			}
			for name, value := range item {
				// The item's decoder matches field names in any letter case.
				if !strings.EqualFold(name, "artifacts") {
					continue
				}
				var artifacts []json.RawMessage
				if json.Unmarshal(value, &artifacts) != nil {
					return save, false
				}
				save.artifacts = save.artifacts || len(artifacts) > 0
			}
		}
		return save, true
	}
	return save, false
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

// UnresolvedVerificationOperations joins each foreign operation to its owning
// task's row by key, so the caller can pass over a merged or closed owner's
// operation (component-verification-service).
func (s verificationOperationScope) UnresolvedVerificationOperations(ctx context.Context, subjectKey, stepID, target string) ([]store.ForeignVerificationOperation, error) {
	rows, err := s.tx.QueryContext(ctx, "SELECT o.id,o.task_id,o.context_id,o.run_id,o.logical_key,o.state,o.body,o.expires_at,COALESCE(t.state,'') FROM verification_operations o LEFT JOIN tasks t ON t.workspace_id=o.workspace_id AND t.id=o.task_id WHERE o.workspace_id=? AND o.task_id<>? AND o.state NOT IN ('applied','not_applied','completed') AND JSON_EXTRACT_STRING(o.body,'SubjectKey')=? AND JSON_EXTRACT_STRING(o.body,'StepID')=? AND JSON_EXTRACT_STRING(o.body,'Target')=? ORDER BY o.id", s.ws, s.task, subjectKey, stepID, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ForeignVerificationOperation
	for rows.Next() {
		v := store.VerificationRow{Table: "verification_operations"}
		var owner string
		if err := rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.State, &v.Body, &v.ExpiresAt, &owner); err != nil {
			return nil, err
		}
		out = append(out, store.ForeignVerificationOperation{Row: v, OwnerState: core.TaskState(owner)})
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

// Prepare and observe take the workspace lock before reading foreign operations:
// either can make a resolved operation unresolved. The lock follows the task
// command lock and precedes the task row, matching chunk expiry's order.
func (s *Store) verificationCommandScopeTx(ctx context.Context, tx *sql.Tx, a store.VerificationAccess, write, workspaceLock, reconcile bool) (core.WorkOrder, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	if err = s.lockTaskOperation(ctx, tx, ws, a.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	if workspaceLock {
		if err = lockKey(ctx, tx, "verification:"+ws); err != nil {
			return core.WorkOrder{}, err
		}
	}
	var found string
	if err = tx.QueryRowContext(ctx, "SELECT id FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE", ws, a.TaskID).Scan(&found); err != nil {
		return core.WorkOrder{}, verificationReadMissing(err)
	}
	if a.UserID != "" && a.WorkOrderID == "" {
		return core.WorkOrder{}, nil
	}
	order, err := getOrderRow(ctx, tx, a.WorkOrderID)
	if err != nil {
		return core.WorkOrder{}, verificationReadMissing(err)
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

func verificationWorkspaceLocked(kind string) bool {
	return kind == store.VerificationPrepareOperation || kind == store.VerificationObserveOperation
}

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
		order, err := s.verificationCommandScopeTx(ctx, tx, c.Access, c.Kind != store.VerificationSeal, verificationWorkspaceLocked(c.Kind), c.Kind == store.VerificationReconcileClaimLoss)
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
		if err = store.VerifyVerificationAuthority(c, authority, order); err != nil {
			return err
		}
		store.BindVerificationAuthority(&c, authority, order)
		ws := documentWorkspace(ctx)
		rows, err := verificationCommandRowsTx(ctx, tx, ws, c)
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
		rows, err := verificationSnapshotRowsTx(ctx, tx, documentWorkspace(ctx), a, id, order.Stage)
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

// verificationSnapshotRowsTx reads the rows one context's snapshot shows. When
// the ID names no context of the task it returns only the context rows, from
// which VerificationReadSnapshot gives the refusal.
func verificationSnapshotRowsTx(ctx context.Context, tx *sql.Tx, ws string, a store.VerificationAccess, id string, stage core.Stage) ([]store.VerificationRow, error) {
	out, err := verificationRowsTx(ctx, tx, ws, a.TaskID, store.VerificationTableSet{"verification_contexts"})
	if err != nil {
		return nil, err
	}
	row, ok := store.VerificationReadContext(out, a, id, stage)
	if !ok {
		return out, nil
	}
	for _, table := range store.VerificationSnapshotTables {
		read := verificationTableRead{table: table, filter: "context_id=?", filterArgs: []any{row.ID}}
		switch table {
		case "verification_contexts":
			continue
		case "verification_operations":
			// Another context's operation can name this one as a successor.
			read.filter, read.filterArgs = "", nil
		case "verification_evidence":
			// The snapshot shows no receipts, which the other states hold.
			read.filter += " AND state='evidence'"
		}
		rows, err := verificationTableRowsTx(ctx, tx, ws, a.TaskID, read)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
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
			return verificationReadMissing(err)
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

// deliveryRowsTx returns every generation of the pull request's deliveries. A
// superseded one carries only what planning a new delivery reads from it, so
// its saved summary stays on the server.
func deliveryRowsTx(ctx context.Context, tx *sql.Tx, ws string, pr store.VerificationPR) ([]core.VerificationDelivery, error) {
	rows, err := tx.QueryContext(ctx, `SELECT task_id,source_publication_id,generation,state,CASE WHEN state<>'superseded' THEN body END FROM verification_publication_deliveries WHERE workspace_id=? AND pr_key=? ORDER BY generation`, ws, store.VerificationDeliveryKey(pr.Repository, pr.Number))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ds []core.VerificationDelivery
	for rows.Next() {
		d := core.VerificationDelivery{WorkspaceID: ws, Repository: pr.Repository, PullRequestNumber: pr.Number}
		var raw []byte
		if err = rows.Scan(&d.TaskID, &d.SourcePublicationID, &d.Generation, &d.State, &raw); err != nil {
			return nil, err
		}
		if d.State != "superseded" {
			d = core.VerificationDelivery{}
			if err = json.Unmarshal(raw, &d); err != nil {
				return nil, err
			}
		}
		ds = append(ds, d)
	}
	return ds, rows.Err()
}

// verificationDeliveryLockName is the lock key of one pull request's deliveries.
func verificationDeliveryLockName(ws, key string) string {
	return "verification-publication:" + ws + ":" + key
}

// verificationDeliveryClaim is the delivery row the last writer under a pull
// request's lock wrote. The writer names it on the lock row, because the lock
// can be released before the delivery row, which lives on another partition, is
// visible to the next holder.
type verificationDeliveryClaim struct {
	id       string
	attempts int
	state    string
	updated  int64
}

func verificationDeliveryClaimOf(d core.VerificationDelivery) verificationDeliveryClaim {
	return verificationDeliveryClaim{id: d.ID, attempts: d.Attempts, state: d.State, updated: d.UpdatedAt.UnixMicro()}
}

func (c verificationDeliveryClaim) holder() string {
	return "delivery:" + c.id + ":" + strconv.Itoa(c.attempts) + ":" + c.state + ":" + strconv.FormatInt(c.updated, 10)
}

func parseVerificationDeliveryClaim(holder string) (verificationDeliveryClaim, error) {
	parts := strings.Split(holder, ":")
	if len(parts) != 5 || parts[0] != "delivery" || parts[1] == "" {
		return verificationDeliveryClaim{}, fmt.Errorf("claim holder %q names no verification delivery", holder)
	}
	attempts, err := strconv.Atoi(parts[2])
	if err != nil {
		return verificationDeliveryClaim{}, fmt.Errorf("claim holder %q names no verification delivery", holder)
	}
	updated, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil {
		return verificationDeliveryClaim{}, fmt.Errorf("claim holder %q names no verification delivery", holder)
	}
	return verificationDeliveryClaim{id: parts[1], attempts: attempts, state: parts[3], updated: updated}, nil
}

// shows reports whether d is the claimed version of the row or a later one. A
// server of an earlier release writes the row without naming it, so a later
// version counts too.
func (c verificationDeliveryClaim) shows(d core.VerificationDelivery) bool {
	seen := verificationDeliveryClaimOf(d)
	return seen == c || seen.attempts > c.attempts || seen.updated > c.updated
}

// claimVerificationDeliveryTx takes the pull request's lock until the
// transaction ends and waits until the row its last writer named is visible.
// When that row stays invisible it returns store.ErrRetryable, and the caller's
// transaction rolls back. A transaction that also changes the task's row, as
// every task event does at commit, must lock that row first: an evidence write
// holds the row when it asks for this lock.
func claimVerificationDeliveryTx(ctx context.Context, tx *sql.Tx, ws, key string) error {
	holder, err := claimKey(ctx, tx, verificationDeliveryLockName(ws, key))
	if err != nil || holder == "" {
		return err
	}
	claim, err := parseVerificationDeliveryClaim(holder)
	if err != nil {
		return err
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT body FROM verification_publication_deliveries WHERE workspace_id=? AND id=? LIMIT 1`, ws, claim.id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var d core.VerificationDelivery
		if err = json.Unmarshal(raw, &d); err != nil {
			return false, err
		}
		return claim.shows(d), nil
	})
	if err != nil {
		return err
	}
	if !visible {
		return fmt.Errorf("%w: claimed verification delivery %s is not visible", store.ErrRetryable, claim.id)
	}
	return nil
}

// putDelivery updates the delivery row with d's ID or inserts it, and names the
// written version on the pull request's lock row for the next holder. The table
// can be columnstore with no unique key, so every caller holds that lock.
func putDelivery(ctx context.Context, tx *sql.Tx, d core.VerificationDelivery) error {
	if err := writeDeliveryRow(ctx, tx, d); err != nil {
		return err
	}
	return setClaim(ctx, tx, verificationDeliveryLockName(d.WorkspaceID, store.VerificationDeliveryKey(d.Repository, d.PullRequestNumber)), verificationDeliveryClaimOf(d).holder())
}

func writeDeliveryRow(ctx context.Context, tx *sql.Tx, d core.VerificationDelivery) error {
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
	// Every such event is read, because a malformed newest one is passed over.
	eventRows, err := documentRows(ctx, tx, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind='pull_request.opened' ORDER BY at,id`, ws, task)
	if err != nil {
		return err
	}
	events, err := scanDocumentEvents(eventRows)
	if err != nil {
		return err
	}
	pr, found := store.VerificationPRFromEvents(events)
	if !found {
		return nil
	}
	if err = claimVerificationDeliveryTx(ctx, tx, ws, store.VerificationDeliveryKey(pr.Repository, pr.Number)); err != nil {
		return err
	}
	prior, err := deliveryRowsTx(ctx, tx, ws, pr)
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
			// A job that runs now may be delivering the older summary, so it is
			// asked to run again and then reads this one.
			if _, err = logqueue.EnqueueOrRerun(logTx(ctx, tx), s.log, ws, a.Kind(), a.UniqueKey(), a, 5, time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	for _, event := range store.VerificationDeliveryPlannedEvents(updates) {
		if err = insertEvent(ctx, tx, event); err != nil {
			return err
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

// verificationDeliveryRuleTx reads what decides an automatic round, once the
// caller locked the task's row and read its state.
func verificationDeliveryRuleTx(ctx context.Context, tx *sql.Tx, state core.TaskState) (store.VerificationDeliveryRule, error) {
	policy, _, err := readClockPolicyTx(ctx, tx)
	return store.VerificationDeliveryRule{Policy: policy, TaskState: state}, err
}

// RunVerificationDelivery gives fn the pull request's newest delivery with no
// lock held, so fn may call GitHub while an evidence write commits. The first
// read, each check and each save is its own short transaction under the pull
// request's lock.
func (s *Store) RunVerificationDelivery(ctx context.Context, a queue.VerificationPublicationArgs, fn func(*core.VerificationDelivery, func(string, core.VerificationDelivery) error) error) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RunVerificationDelivery")
	ws, err := workspace(ctx)
	if err != nil || !a.ValidWorkspace(ws) {
		return store.ErrVerificationAccess
	}
	key := store.VerificationDeliveryKey(a.Repository, a.PullRequestNumber)
	var seen core.VerificationDelivery
	found := false
	if err = s.withTx(ctx, func(tx *sql.Tx) error {
		if err := claimVerificationDeliveryTx(ctx, tx, ws, key); err != nil {
			return err
		}
		var err error
		seen, found, err = deliveryLatestRowTx(ctx, tx, ws, key)
		return err
	}); err != nil || !found {
		return err
	}
	view := seen
	return translateBackendConflict(fn(&view, func(command string, next core.VerificationDelivery) error {
		updated := seen
		if err := s.withTx(ctx, func(tx *sql.Tx) error {
			var state string
			if store.VerificationDeliverySaveRecords(command) {
				if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, seen.TaskID).Scan(&state); err != nil {
					return notFound(err, "task %s", seen.TaskID)
				}
			}
			if err := claimVerificationDeliveryTx(ctx, tx, ws, key); err != nil {
				return err
			}
			latest, ok, err := deliveryLatestRowTx(ctx, tx, ws, key)
			if err != nil {
				return err
			}
			if !ok || !store.VerificationDeliverySnapshotCurrent(seen, latest) {
				return store.ErrVerificationConflict
			}
			if command == "check" {
				return nil
			}
			saved, event, err := store.SaveVerificationDelivery(seen, command, next, func() (store.VerificationDeliveryRule, error) {
				return verificationDeliveryRuleTx(ctx, tx, core.TaskState(state))
			}, store.VerificationDeliveryNow(ctx))
			if err != nil {
				return err
			}
			if err = putDelivery(ctx, tx, saved); err != nil {
				return err
			}
			if event != nil {
				if err = insertEvent(ctx, tx, *event); err != nil {
					return err
				}
			}
			updated = saved
			return nil
		}); err != nil {
			return err
		}
		// Only a committed save moves the snapshot, so a failed one is compared
		// with the stored row again.
		if command != "check" {
			seen, view = updated, updated
		}
		return nil
	}))
}

// tryVerificationDeliveryLocksTx takes the task's row and then the pull
// request's lock for the reconcile pass, and returns the task's state. Each wait
// is bounded by keyLockWait, and a lock another transaction keeps longer gives
// store.ErrVerificationDeliveryBusy.
//
// The order matters more here than elsewhere. SingleStore goes on running a
// statement whose client gave up, and its transaction keeps every lock it holds
// until that statement ends. A pass that gave up on the task's row while it held
// the pull request's lock would block the evidence write that holds the row and
// waits for the lock. In this order an abandoned wait holds nothing that a
// holder of the awaited lock needs.
func tryVerificationDeliveryLocksTx(ctx context.Context, tx *sql.Tx, ws, key string) (core.TaskState, error) {
	var taskID string
	if err := tx.QueryRowContext(ctx, `SELECT task_id FROM verification_publication_deliveries WHERE workspace_id=? AND pr_key=? LIMIT 1`, ws, key).Scan(&taskID); err != nil {
		return "", err
	}
	bounded := func(lock func(context.Context) error) error {
		acquireCtx, cancel := context.WithTimeout(ctx, keyLockWait)
		defer cancel()
		err := lock(acquireCtx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var driverErr *mysql.MySQLError
		if errors.Is(acquireCtx.Err(), context.DeadlineExceeded) || errors.As(err, &driverErr) && driverErr.Number == 1205 {
			return store.ErrVerificationDeliveryBusy
		}
		return err
	}
	var state string
	if err := bounded(func(ctx context.Context) error {
		return notFound(tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, taskID).Scan(&state), "task %s", taskID)
	}); err != nil {
		return "", err
	}
	if err := bounded(func(ctx context.Context) error {
		return lockKey(ctx, tx, verificationDeliveryLockName(ws, key))
	}); err != nil {
		return "", err
	}
	return core.TaskState(state), claimVerificationDeliveryTx(ctx, tx, ws, key)
}

// ReconcileVerificationDeliveries converges due deliveries for each
// pull-request key. Older generations supersede; a terminal head mismatch is
// not retried. A pending or retrying delivery whose job it enqueues is drift
// and is reported after the commit.
//
// The pass never waits on a delivery lock. It reads the due window without a
// lock, then gives each key its own short transaction on its own connection
// that tries the task's row and the key's lock for at most keyLockWait each and
// skips the key when another transaction keeps one. A lock of the pass alone
// keeps two passes from settling one key at the same time. No transaction of the
// pass holds an event-log position lock while it waits for a key. After every
// other key commits, a skipped key makes the pass return
// ErrVerificationDeliveryBusy, so its caller runs it again.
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
		held, err := s.withKeyTx(ctx, "verification-delivery-pass:"+ws+":"+key, func(tx *sql.Tx) error {
			state, err := tryVerificationDeliveryLocksTx(ctx, tx, ws, key)
			if err != nil {
				return err
			}
			latest, err := verificationDeliveryLatestGenerationTx(ctx, tx, ws, key)
			if err != nil {
				return err
			}
			// Read the rows again under the key lock: the due read took none.
			ds, err := verificationDeliveryBodiesTx(ctx, tx, ws, byKey[key])
			if err != nil {
				return err
			}
			for _, d := range ds {
				rule := func() (store.VerificationDeliveryRule, error) {
					return verificationDeliveryRuleTx(ctx, tx, state)
				}
				write := func(d core.VerificationDelivery, event *core.Event) error {
					if err := putDelivery(ctx, tx, d); err != nil || event == nil {
						return err
					}
					// The pass runs for a whole workspace and no person, so its
					// events name the system act.
					return insertEvent(store.WithActor(ctx, store.AutomaticPublicationActor(d.TaskID)), tx, *event)
				}
				rowRepaired, rowDiscarded, err := store.ReconcileVerificationDeliveryRow(logTx(ctx, tx), s.log, d, latest, now, rule, write)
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
		if errors.Is(err, store.ErrVerificationDeliveryBusy) || err == nil && !held {
			busy = true
			continue
		}
		if err != nil {
			return err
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
