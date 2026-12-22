package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// answeredAuthorityElapsedSQL selects a released authority_conflict implement
// order on every tick, whatever the recovery bound
// (feature-bounded-automatic-recovery AR-3a).
const answeredAuthorityElapsedSQL = ` OR (
			stage='implement' AND state='queued' AND last_attempt_outcome='released'
			AND JSON_EXTRACT_STRING(checkpoint,'class')='authority_conflict'
			AND EXISTS (SELECT 1 FROM tasks t WHERE t.workspace_id=work_orders.workspace_id AND t.id=work_orders.task_id AND t.state IN ('queued','running'))
		)`

// recoverAnsweredAuthorityTx runs inside ApplyWorkOrderClock's task
// transaction, which holds the task-operation lock row. It then takes
// document-corpus:<workspace>, the key every document write takes, so the
// citation read and the recovery commit see one corpus state
// (component-persistence).
func (s *Store) recoverAnsweredAuthorityTx(ctx context.Context, tx *sql.Tx, task core.Task, order core.WorkOrder, queueTimeout time.Duration, now time.Time) (bool, error) {
	ws := documentWorkspace(ctx)
	if err := lockKey(ctx, tx, "document-corpus:"+ws); err != nil {
		return false, err
	}
	documentIDs, decisionIDs := nextaction.SplitCitedIDs(store.AnsweredAuthorityDocumentIDs(order))
	documents, err := authorityDocumentsTx(ctx, tx, ws, documentIDs)
	if err != nil {
		return false, err
	}
	decisions, err := citedDecisionsTx(ctx, tx, ws, decisionIDs)
	if err != nil {
		return false, err
	}
	decision := store.DecideAnsweredAuthorityRecovery(task, order, store.CitedAuthority{Documents: documents, Decisions: decisions})
	if !decision.Recover {
		return false, nil
	}
	var duplicate bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_order_recoveries WHERE workspace_id=? AND work_order_id=? AND request_id=?)`, ws, order.ID, decision.RequestID).Scan(&duplicate); err != nil || duplicate {
		return false, err
	}
	var releaseEventID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind='work_order.released' AND JSON_EXTRACT_STRING(payload_json,'attempt_id')=? ORDER BY at DESC,id DESC LIMIT 1`, ws, order.TaskID, order.LastAttemptID).Scan(&releaseEventID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	payload := store.AuthorityConfirmedEventPayload(ws, order, decision, releaseEventID)
	// The ledger fields are not written: the act does not count against the
	// DEC-62 bound (req-260820-394cac AC-2.6).
	clearOrderClaim(&order)
	order.ClearExecutionPins()
	order.ExecutionStartedAt = time.Time{}
	order.ExecutionDeadline = time.Time{}
	order.LastAttemptOutcome = ""
	order.RetrySuppressed = false
	order.RetrySuppressionReason = ""
	order.AutomaticRetryCount = 0
	order.NextRetryAt = time.Time{}
	order.QueueEnteredAt = now
	order.QueueDeadline = now.Add(queueTimeout)
	order.RedispatchCount++
	order.OperatorDirection = decision.Direction
	order.Checkpoint = nil
	order.UpdatedAt = now
	if err = orderLifecycleWrite(ctx, tx, order); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_order_recoveries (workspace_id,work_order_id,request_id,created_at) VALUES (?,?,?,?)`, ws, order.ID, decision.RequestID, now); err != nil {
		return false, err
	}
	if err = repinTaskDesignContextTx(ctx, tx, ws, order.TaskID, now); err != nil {
		return false, err
	}
	if err = resetOrderJob(ctx, tx, order, now); err != nil {
		return false, err
	}
	eventCtx := store.WithActor(ctx, store.SystemActor("queue:"+order.JobID))
	if err = taskEvent(eventCtx, tx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.recovered", Payload: core.JSONPayload(payload), At: now}); err != nil {
		return false, err
	}
	return true, nil
}

// authorityDocumentsTx reads each cited document under the corpus lock:
// a requirement first, then a System Design. Pending versions count every
// origin (req-260820-394cac AC-4.2).
func authorityDocumentsTx(ctx context.Context, tx *sql.Tx, ws string, ids []string) (map[string]store.AuthorityDocument, error) {
	out := make(map[string]store.AuthorityDocument, len(ids))
	for _, id := range ids {
		var current *int
		var archivedAt *time.Time
		kind := "requirement"
		err := documentRow(ctx, tx, `SELECT current_version,archived_at FROM requirements WHERE workspace_id=? AND id=?`, ws, id).Scan(&current, &archivedAt)
		pendingSQL := `SELECT COUNT(*) FROM requirement_versions WHERE workspace_id=? AND requirement_id=? AND NOT confirmed AND NOT retired AND version > ?`
		aboveCurrent := true
		if errors.Is(err, sql.ErrNoRows) {
			kind = "system_design"
			err = documentRow(ctx, tx, `SELECT current_version,archived_at FROM system_designs WHERE workspace_id=? AND id=?`, ws, id).Scan(&current, &archivedAt)
			pendingSQL = `SELECT COUNT(*) FROM system_design_versions WHERE workspace_id=? AND document_id=? AND NOT confirmed AND NOT dismissed`
			aboveCurrent = false
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		document := store.AuthorityDocument{ID: id, Kind: kind, Found: archivedAt == nil}
		if current != nil {
			document.CurrentVersion = *current
		}
		args := []any{ws, id}
		if aboveCurrent {
			args = append(args, document.CurrentVersion)
		}
		if err = tx.QueryRowContext(ctx, pendingSQL, args...).Scan(&document.PendingVersions); err != nil {
			return nil, err
		}
		out[id] = document
	}
	return out, nil
}

// citedDecisionsTx reads the cited decisions under row locks, after the corpus
// lock: each cited row in ID order, then in a second statement every decision
// that names one of them as replaced, then each further replacement up to the
// shared limit. The corpus lock row can live on another partition, whose
// release says nothing about these rows. All decision rows of a workspace
// share one partition, and every decision writer locks or changes one of the
// rows read here, so the holder of a row lock reads the committed state
// (component-work-orders rule 9; DEC-199).
func citedDecisionsTx(ctx context.Context, tx *sql.Tx, ws string, ids []string) (map[string]core.Decision, error) {
	out := map[string]core.Decision{}
	if len(ids) == 0 {
		return out, nil
	}
	read := func(where string, args ...any) error {
		rows, err := documentRows(ctx, tx, `SELECT `+citedDecisionColumns+` FROM decisions d WHERE d.workspace_id=? AND `+where+` FOR UPDATE`, append([]any{ws}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		found, err := collectCitedDecisions(rows)
		if err != nil {
			return err
		}
		for id, decision := range found {
			out[id] = decision
		}
		return nil
	}
	cited := append([]string(nil), ids...)
	sort.Strings(cited)
	for _, id := range cited {
		if err := read(`d.id=?`, id); err != nil {
			return nil, err
		}
	}
	if err := read(`d.supersedes IN (`+taskMapMarks(len(cited))+`)`, taskMapArgs(cited)...); err != nil {
		return nil, err
	}
	// ends holds the last decision reached on each cited decision's chain.
	ends := cited
	for replacements := 0; replacements < nextaction.MaxDecisionReplacements; replacements++ {
		var next, missing []string
		for _, id := range ends {
			successor := out[id].SupersededBy
			if successor == "" {
				continue
			}
			next = append(next, successor)
			if _, ok := out[successor]; !ok {
				missing = append(missing, successor)
			}
		}
		if len(next) == 0 {
			break
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			if err := read(`d.id IN (`+taskMapMarks(len(missing))+`)`, taskMapArgs(missing)...); err != nil {
				return nil, err
			}
		}
		ends = next
	}
	return out, nil
}
