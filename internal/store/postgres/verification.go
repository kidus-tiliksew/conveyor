package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func verificationRows(records []db.VerificationRecord) []store.VerificationRow {
	rows := make([]store.VerificationRow, 0, len(records))
	for _, v := range records {
		rows = append(rows, store.VerificationRow{Table: v.Table, ID: v.ID, TaskID: v.TaskID, ContextID: v.ContextID, RunID: v.RunID, LogicalKey: v.LogicalKey, State: v.State, Body: v.Body, ExpiresAt: v.ExpiresAt})
	}
	return rows
}

// verificationOperationScope serves the two operation lookups a registration
// needs from the command's transaction: the row that owns a logical key
// anywhere in the workspace, and another task's unresolved operations for one
// subject, step, and target (component-verification-service).
type verificationOperationScope struct {
	q    *db.Queries
	ws   string
	task string
}

func (s verificationOperationScope) VerificationOperationByKey(ctx context.Context, key string) (store.VerificationRow, bool, error) {
	record, found, err := s.q.VerificationOperationByKeyHash(ctx, s.ws, store.VerificationOperationKeyHash(key))
	if err != nil || !found {
		return store.VerificationRow{}, false, err
	}
	return verificationRows([]db.VerificationRecord{record})[0], true, nil
}

func (s verificationOperationScope) UnresolvedVerificationOperations(ctx context.Context, subjectKey, stepID, target string) ([]store.ForeignVerificationOperation, error) {
	records, err := s.q.UnresolvedVerificationOperations(ctx, s.ws, s.task, subjectKey, stepID, target)
	if err != nil {
		return nil, err
	}
	out := make([]store.ForeignVerificationOperation, 0, len(records))
	for _, r := range records {
		out = append(out, store.ForeignVerificationOperation{Row: verificationRows([]db.VerificationRecord{r.VerificationRecord})[0], OwnerState: core.TaskState(r.OwnerTaskState)})
	}
	return out, nil
}
func (s *Store) verificationScopeTx(ctx context.Context, tx pgx.Tx, a store.VerificationAccess, write bool, reconcile ...bool) (core.WorkOrder, error) {
	ws, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	// The workspace lock also serializes unresolved operation identities across
	// tasks; task locks remain the lifecycle boundary shared with claim changes.
	if err := lockWorkOrderTaskTx(ctx, tx, ws, a.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "conveyor:verification:"+ws); err != nil {
		return core.WorkOrder{}, err
	}
	var found string
	if err := tx.QueryRow(ctx, "SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE", ws, a.TaskID).Scan(&found); err != nil {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	if a.UserID != "" && a.WorkOrderID == "" {
		return core.WorkOrder{}, nil
	}
	order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", ws, a.WorkOrderID))
	if err != nil {
		return core.WorkOrder{}, store.ErrVerificationAccess
	}
	if a.UserID != "" {
		return order, nil
	}
	if len(reconcile) == 1 && reconcile[0] {
		err = store.VerifyVerificationClaimLoss(ctx, a, core.Task{ID: found, Workspace: ws}, order, time.Now().UTC())
	} else {
		task, e := s.queries.WithTx(tx).GetTask(ctx, db.GetTaskParams{ID: found, WorkspaceID: ws})
		if e != nil {
			return core.WorkOrder{}, e
		}
		err = store.VerifyVerificationClaim(ctx, a, taskFromDB(task), order, write, time.Now().UTC())
	}
	return order, err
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
	// Fetch the redaction source before holding database locks; failure leaves no
	// staged writes. Prepare reads this snapshot while the claim is locked.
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
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// A waiter must take a fresh snapshot after the workspace lock is granted.
		if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return err
		}
		order, err := s.verificationScopeTx(ctx, tx, c.Access, c.Kind != store.VerificationSeal, c.Kind == store.VerificationReconcileClaimLoss)
		if err != nil && c.Kind == store.VerificationSeal && order.ID != "" {
			// component-verification-service: only the exact retained checkpoint claim may replay.
			task, e := q.GetTask(ctx, db.GetTaskParams{ID: c.Access.TaskID, WorkspaceID: workspace(ctx)})
			if e != nil {
				return err
			}
			records, e := q.ListVerificationRecords(ctx, workspace(ctx), c.Access.TaskID, store.VerificationReplayTables)
			if e != nil {
				return err
			}
			if store.VerifyVerificationCheckpointReplay(ctx, c.Access, taskFromDB(task), order, verificationRows(records), c.ContextID, time.Now().UTC()) == nil {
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
		records, err := q.ListVerificationRecords(ctx, workspace(ctx), c.Access.TaskID, store.VerificationCommandTables(c))
		if err != nil {
			return err
		}
		c.SubmittedHeadSHA = order.HeadSHA
		mutation, err := store.PrepareVerificationMutation(ctx, verificationSecretSnapshot(secrets), verificationOperationScope{q: q, ws: workspace(ctx), task: c.Access.TaskID}, c, verificationRows(records), time.Now().UTC())
		if err != nil {
			return err
		}
		if c.Kind == store.VerificationSeal && len(mutation.Rows) > 0 {
			c = store.VerificationSealedCommand(c, mutation)
			if err = s.completeVerificationTx(ctx, tx, q, c, order, verificationRows(records)); err != nil {
				return err
			}
		}
		result = mutation.Receipt
		if len(mutation.Rows) == 0 && len(mutation.DeleteChunks) == 0 {
			return nil
		}
		for _, a := range mutation.Artifacts {
			if _, err = s.createArtifactTx(ctx, tx, a.Artifact, a.Content); err != nil {
				return err
			}
		}
		for _, ref := range mutation.ArtifactReferences {
			var content []byte
			if err = tx.QueryRow(ctx, "SELECT content FROM artifacts WHERE workspace_id=$1 AND id=$2", workspace(ctx), ref.ArtifactID).Scan(&content); err != nil {
				return store.ErrVerificationAccess
			}
			if err = store.VerifyRetainedVerificationArtifact(ref, content); err != nil {
				return err
			}
		}
		if err = store.VerificationFault(ctx, "artifact"); err != nil {
			return err
		}
		for _, v := range mutation.Rows {
			if err = q.PutVerificationRecord(ctx, db.VerificationRecord{Table: v.Table, WorkspaceID: workspace(ctx), ID: v.ID, TaskID: v.TaskID, ContextID: v.ContextID, RunID: v.RunID, LogicalKey: v.LogicalKey, KeyHash: fmt.Sprintf("%x", sha256.Sum256([]byte(store.VerificationStorageKey(v)))), State: v.State, Body: v.Body, ExpiresAt: v.ExpiresAt}); err != nil {
				return err
			}
		}
		for _, id := range mutation.DeleteChunks {
			if err = q.DeleteVerificationChunk(ctx, workspace(ctx), id); err != nil {
				return err
			}
		}
		if err = store.VerificationFault(ctx, "evidence"); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, mutation.Event); err != nil {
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
			if err = s.deliveryIntentTx(ctx, tx, q, c.Access.TaskID, append(verificationRows(records), mutation.Rows...), sourceID); err != nil {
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

type verificationSecretSnapshot []string

func (s verificationSecretSnapshot) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	return s, nil
}

// ReadVerification and ReadVerificationArtifact are inspection reads: they use
// the lock-free snapshot scope in verification_read.go, never verificationScopeTx.
func (s *Store) ReadVerification(ctx context.Context, a store.VerificationAccess, id string) (store.VerificationSnapshot, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadVerification")
	var result store.VerificationSnapshot
	err := s.verificationReadTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		order, err := s.verificationReadScopeTx(ctx, tx, q, a)
		if err != nil {
			return err
		}
		records, err := q.ListVerificationRecords(ctx, workspace(ctx), a.TaskID, store.VerificationSnapshotTables)
		if err != nil {
			return err
		}
		store.NoteVerificationRead(store.VerificationReadRows, workspace(ctx), a.TaskID, len(records))
		result, err = store.VerificationReadSnapshot(verificationRows(records), a, id, order.Stage)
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
	var artifact core.Artifact
	var content []byte
	err := s.verificationReadTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		order, err := s.verificationReadScopeTx(ctx, tx, q, a)
		if err != nil {
			return err
		}
		records, err := q.ListVerificationRecords(ctx, workspace(ctx), a.TaskID, store.VerificationArtifactTables)
		if err != nil {
			return err
		}
		if err = store.VerificationArtifactAccess(verificationRows(records), a, evidenceID, artifactID, order.Stage); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, "SELECT name,content_type,size_bytes,content,created_at FROM artifacts WHERE workspace_id=$1 AND id=$2", workspace(ctx), artifactID).Scan(&artifact.Name, &artifact.ContentType, &artifact.SizeBytes, &content, &artifact.CreatedAt)
		if err != nil {
			return verificationReadMissing(err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(content)) != artifactID {
			return fmt.Errorf("verification artifact integrity failure")
		}
		artifact.ContentType = store.VerificationArtifactMedia(verificationRows(records), evidenceID, artifactID)
		artifact.ID = artifactID
		artifact.Workspace = workspace(ctx)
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
		observeVerificationClaimRead(workspace(ctx), taskID)
		records, err := s.queries.ListVerificationRecords(ctx, workspace(ctx), taskID, store.VerificationClaimTables)
		if err != nil {
			return count, err
		}
		rows := verificationRows(records)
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

func deliveryRecords(records []db.VerificationPublicationDeliveryRecord) ([]core.VerificationDelivery, error) {
	out := make([]core.VerificationDelivery, 0, len(records))
	for _, r := range records {
		var d core.VerificationDelivery
		if err := json.Unmarshal(r.Body, &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}
func putDelivery(ctx context.Context, q *db.Queries, d core.VerificationDelivery) error {
	body, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if len(body) > 32768 {
		return store.ErrVerificationInvalid
	}
	return q.PutVerificationPublicationDelivery(ctx, db.VerificationPublicationDeliveryRecord{WorkspaceID: d.WorkspaceID, ID: d.ID, TaskID: d.TaskID, ContextID: d.ContextID, SourcePublicationID: d.SourcePublicationID, PRKey: store.VerificationDeliveryKey(d.Repository, d.PullRequestNumber), Generation: int64(d.Generation), State: d.State, Body: body, NextAttemptAt: d.NextAttemptAt})
}
func (s *Store) deliveryIntentTx(ctx context.Context, tx pgx.Tx, q *db.Queries, task string, rows []store.VerificationRow, sourceID string) error {
	events, err := q.ListEvents(ctx, db.ListEventsParams{WorkspaceID: workspace(ctx), TaskID: nullableText(task)})
	if err != nil {
		return err
	}
	es := make([]core.Event, len(events))
	for i, e := range events {
		es[i] = eventFromDB(e)
	}
	pr, found := store.VerificationPRFromEvents(es)
	if !found {
		return nil
	}
	if err = lockVerificationDeliveryTx(ctx, tx, store.VerificationDeliveryKey(pr.Repository, pr.Number)); err != nil {
		return err
	}
	records, err := q.ListVerificationPublicationDeliveries(ctx, workspace(ctx), store.VerificationDeliveryKey(pr.Repository, pr.Number))
	if err != nil {
		return err
	}
	prior, err := deliveryRecords(records)
	if err != nil {
		return err
	}
	added, updates, err := store.PrepareVerificationDelivery(workspace(ctx), task, pr, rows, prior, sourceID, time.Now().UTC())
	if err != nil {
		return err
	}
	for _, v := range added {
		if err = q.PutVerificationRecord(ctx, db.VerificationRecord{Table: v.Table, WorkspaceID: workspace(ctx), ID: v.ID, TaskID: v.TaskID, ContextID: v.ContextID, RunID: v.RunID, LogicalKey: v.LogicalKey, KeyHash: fmt.Sprintf("%x", sha256.Sum256([]byte(store.VerificationStorageKey(v)))), State: v.State, Body: v.Body}); err != nil {
			return err
		}
	}
	for _, d := range updates {
		if err = putDelivery(ctx, q, d); err != nil {
			return err
		}
		if d.State == "pending" {
			a := store.VerificationDeliveryArgs(d)
			// A job that runs now may be delivering the older summary, so it is
			// asked to run again and then reads this one.
			if _, err = logqueue.EnqueueOrRerun(logTx(ctx, tx), s.log, workspace(ctx), a.Kind(), a.UniqueKey(), a, 5, time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	for _, event := range store.VerificationDeliveryPlannedEvents(updates) {
		if err = insertEvent(ctx, q, event); err != nil {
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
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := s.verificationScopeTx(ctx, tx, store.VerificationAccess{TaskID: e.TaskID, UserID: "internal-publication"}, false); err != nil {
			return err
		}
		if e.JobID != "" {
			j, err := q.GetJob(ctx, db.GetJobParams{WorkspaceID: workspace(ctx), ID: e.JobID})
			if err != nil || j.TaskID != e.TaskID {
				return store.ErrVerificationAccess
			}
		}
		if err := insertEvent(ctx, q, e); err != nil {
			return err
		}
		records, err := q.ListVerificationRecords(ctx, workspace(ctx), e.TaskID, store.VerificationDeliveryTables)
		if err != nil {
			return err
		}
		if err = s.deliveryIntentTx(ctx, tx, q, e.TaskID, verificationRows(records), ""); err != nil {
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
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := s.verificationScopeTx(ctx, tx, store.VerificationAccess{TaskID: p.TaskID, UserID: "internal-publication"}, false); err != nil {
			return err
		}
		records, err := q.ListVerificationRecords(ctx, workspace(ctx), p.TaskID, store.VerificationDeliveryTables)
		if err != nil {
			return err
		}
		return s.deliveryIntentTx(ctx, tx, q, p.TaskID, verificationRows(records), p.ID)
	})
}

// lockVerificationDeliveryTx waits for one pull request's delivery lock and
// holds it until the transaction ends. A transaction that also changes the
// task's row, as every task event does, must lock that row first: an evidence
// write holds the row when it asks for this lock.
func lockVerificationDeliveryTx(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", verificationDeliveryLockName(workspace(ctx), key))
	return err
}

func verificationDeliveryLockName(ws, key string) string {
	return "conveyor:verification-publication:" + ws + ":" + key
}

// latestVerificationDeliveryTx reads the pull request's newest delivery that is
// not superseded.
func latestVerificationDeliveryTx(ctx context.Context, q *db.Queries, key string) (core.VerificationDelivery, bool, error) {
	record, found, err := q.LatestVerificationPublicationDelivery(ctx, workspace(ctx), key)
	if err != nil || !found {
		return core.VerificationDelivery{}, false, err
	}
	var d core.VerificationDelivery
	if err = json.Unmarshal(record.Body, &d); err != nil {
		return core.VerificationDelivery{}, false, err
	}
	store.NoteVerificationRead(store.VerificationReadDelivery, workspace(ctx), d.TaskID, 1)
	return d, true, nil
}

// verificationDeliveryRuleTx reads what decides an automatic round, once the
// caller locked the task's row and read its state.
func verificationDeliveryRuleTx(ctx context.Context, tx pgx.Tx, state core.TaskState) (store.VerificationDeliveryRule, error) {
	policy, _, err := readClockPolicyTx(ctx, tx)
	return store.VerificationDeliveryRule{Policy: policy, TaskState: state}, err
}

// RunVerificationDelivery gives fn the pull request's newest delivery with no
// lock held, so fn may call GitHub while an evidence write commits. The first
// read, each check and each save is its own short READ COMMITTED transaction
// under the delivery lock, so it sees every write that held the lock before it.
func (s *Store) RunVerificationDelivery(ctx context.Context, a queue.VerificationPublicationArgs, fn func(*core.VerificationDelivery, func(string, core.VerificationDelivery) error) error) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RunVerificationDelivery")
	if !a.ValidWorkspace(workspace(ctx)) {
		return store.ErrVerificationAccess
	}
	key := store.VerificationDeliveryKey(a.Repository, a.PullRequestNumber)
	var seen core.VerificationDelivery
	found := false
	if err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockVerificationDeliveryTx(ctx, tx, key); err != nil {
			return err
		}
		var err error
		seen, found, err = latestVerificationDeliveryTx(ctx, q, key)
		return err
	}); err != nil || !found {
		return err
	}
	view := seen
	return fn(&view, func(command string, next core.VerificationDelivery) error {
		updated := seen
		if err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			var state string
			if store.VerificationDeliverySaveRecords(command) {
				if err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), seen.TaskID).Scan(&state); err != nil {
					return notFound(err, "task %s", seen.TaskID)
				}
			}
			if err := lockVerificationDeliveryTx(ctx, tx, key); err != nil {
				return err
			}
			latest, ok, err := latestVerificationDeliveryTx(ctx, q, key)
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
			if err = putDelivery(ctx, q, saved); err != nil {
				return err
			}
			if event != nil {
				if err = insertEvent(ctx, q, *event); err != nil {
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
	})
}

// ReconcileVerificationDeliveries converges due deliveries for each
// pull-request key. Older generations supersede; a terminal head mismatch is
// not retried. A pending or retrying delivery whose job it enqueues is drift
// and is reported after the commit.
//
// The pass never waits on a delivery lock. It reads the due window without a
// lock, then gives each key its own short transaction that tries the key's
// advisory lock and skips the key when another transaction holds it. A change
// that records a task event also tries the task's row, and skips the key when
// that row is taken: an evidence write may hold the row while it waits for this
// key. No transaction of the pass holds an event-log position lock while it
// waits for a key. After every other key commits, a skipped key makes the pass
// return ErrVerificationDeliveryBusy, so its caller runs it again.
func (s *Store) ReconcileVerificationDeliveries(ctx context.Context) error {
	ctx = dbmetrics.WithReadLabel(ctx, "ReconcileVerificationDeliveries")
	if _, ok := store.WorkspaceFromContext(ctx); !ok {
		return store.ErrVerificationAccess
	}
	ws := workspace(ctx)
	now := store.VerificationDeliveryNow(ctx)
	var candidates []verificationDeliveryDue
	if err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		var err error
		candidates, err = verificationDeliveryDueTx(ctx, tx, ws, now)
		return err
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
		held := false
		err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			repaired, discarded = repaired[:0], discarded[:0]
			if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext($1))", verificationDeliveryLockName(ws, key)).Scan(&held); err != nil || !held {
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
					var state string
					err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE SKIP LOCKED`, ws, d.TaskID).Scan(&state)
					if errors.Is(err, pgx.ErrNoRows) {
						return store.VerificationDeliveryRule{}, store.ErrVerificationDeliveryBusy
					}
					if err != nil {
						return store.VerificationDeliveryRule{}, err
					}
					return verificationDeliveryRuleTx(ctx, tx, core.TaskState(state))
				}
				write := func(d core.VerificationDelivery, event *core.Event) error {
					if err := putDelivery(ctx, q, d); err != nil || event == nil {
						return err
					}
					// The pass runs for a whole workspace and no person, so its
					// events name the system act.
					return insertEvent(store.WithActor(ctx, store.AutomaticPublicationActor(d.TaskID)), q, *event)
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
	Generation int64
	State      string
	Due        time.Time
}

func verificationDeliveryLatestGenerationTx(ctx context.Context, tx pgx.Tx, ws, key string) (int, error) {
	var generation int
	err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(generation),0) FROM verification_publication_deliveries WHERE workspace_id=$1 AND pr_key=$2`, ws, key).Scan(&generation)
	return generation, err
}

func scanVerificationDeliveryDue(rows pgx.Rows) ([]verificationDeliveryDue, error) {
	defer rows.Close()
	var out []verificationDeliveryDue
	for rows.Next() {
		var d verificationDeliveryDue
		var due *time.Time
		if err := rows.Scan(&d.Key, &d.Generation, &d.State, &due); err != nil {
			return nil, err
		}
		if due != nil {
			d.Due = *due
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
func verificationDeliveryDueTx(ctx context.Context, tx pgx.Tx, ws string, now time.Time) ([]verificationDeliveryDue, error) {
	window := store.VerificationDeliveryReconcileWindow
	active, err := verificationDeliveryActiveKeysTx(ctx, tx, ws)
	if err != nil {
		return nil, err
	}
	const newer = `EXISTS (SELECT 1 FROM verification_publication_deliveries n WHERE n.workspace_id=d.workspace_id AND n.pr_key=d.pr_key AND n.generation>d.generation)`
	olderRows, err := tx.Query(ctx, `SELECT d.pr_key, d.generation, d.state, d.next_attempt_at FROM verification_publication_deliveries d WHERE d.workspace_id=$1 AND d.state IN ('pending','retrying','failed') AND `+newer+` ORDER BY COALESCE(d.next_attempt_at,'1970-01-01 00:00:00'::timestamptz), d.pr_key, d.generation LIMIT $2`, ws, window)
	if err != nil {
		return nil, err
	}
	older, err := scanVerificationDeliveryDue(olderRows)
	if err != nil {
		return nil, err
	}
	pendingRows, err := tx.Query(ctx, `SELECT d.pr_key, d.generation, d.state, d.next_attempt_at FROM verification_publication_deliveries d WHERE d.workspace_id=$1 AND d.state IN ('pending','retrying') AND NOT `+newer+` AND d.pr_key <> ALL($3::text[]) ORDER BY COALESCE(d.next_attempt_at,'1970-01-01 00:00:00'::timestamptz), d.pr_key, d.generation LIMIT $2`, ws, window, active)
	if err != nil {
		return nil, err
	}
	pending, err := scanVerificationDeliveryDue(pendingRows)
	if err != nil {
		return nil, err
	}
	failedRows, err := tx.Query(ctx, `SELECT d.pr_key, d.generation, d.state, d.next_attempt_at FROM verification_publication_deliveries d WHERE d.workspace_id=$1 AND d.state='failed' AND d.next_attempt_at<=$2 AND NOT `+newer+` ORDER BY d.next_attempt_at, d.pr_key, d.generation LIMIT $3`, ws, now, window)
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
// delivery stream the job index records as unfinished. The partial unfinished
// index bounds the read by the workspace's unfinished jobs.
func verificationDeliveryActiveKeysTx(ctx context.Context, tx pgx.Tx, ws string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT stream_id FROM event_log_job_index WHERE workspace_id=$1 AND state IN ('available','scheduled','running') AND kind=$2`, ws, queue.VerificationPublicationArgs{}.Kind())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []string{}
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

// verificationDeliveryBodiesTx decodes the retained body of every due
// delivery, in one statement, so a pass acts on exactly the rows its due
// window selected.
func verificationDeliveryBodiesTx(ctx context.Context, tx pgx.Tx, ws string, candidates []verificationDeliveryDue) ([]core.VerificationDelivery, error) {
	acted := make([]verificationDeliveryDue, 0, len(candidates))
	seen := map[string]bool{}
	for _, c := range candidates {
		if seen[c.Key+"\x00"+strconv.FormatInt(c.Generation, 10)] {
			continue
		}
		seen[c.Key+"\x00"+strconv.FormatInt(c.Generation, 10)] = true
		acted = append(acted, c)
	}
	args := make([]any, 0, 1+2*len(acted))
	args = append(args, ws)
	clauses := make([]string, 0, len(acted))
	for _, c := range acted {
		clauses = append(clauses, fmt.Sprintf("(pr_key=$%d AND generation=$%d)", len(args)+1, len(args)+2))
		args = append(args, c.Key, c.Generation)
	}
	rows, err := tx.Query(ctx, `SELECT body FROM verification_publication_deliveries WHERE workspace_id=$1 AND (`+strings.Join(clauses, " OR ")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.VerificationDelivery
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var d core.VerificationDelivery
		if err = json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := store.VerificationDeliveryKey(out[i].Repository, out[i].PullRequestNumber), store.VerificationDeliveryKey(out[j].Repository, out[j].PullRequestNumber)
		if left != right {
			return left < right
		}
		return out[i].Generation < out[j].Generation
	})
	store.NoteVerificationRead(store.VerificationReadBodies, ws, "", len(out))
	return out, nil
}
