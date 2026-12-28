package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// StartOverTaskCommand commits cancellation, successor context and dispatch
// intent together and leaves pending document proposals for the operator to
// decide (req-task-lifecycle-and-queue REQ-7; req-260810-23b69f REQ-3).
func (s *Store) StartOverTaskCommand(ctx context.Context, lease taskops.TaskLease, r core.TaskStartOverRequest) (core.TaskStartOverResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StartOverTaskCommand")
	var result core.TaskStartOverResult
	if !lease.ValidForCommand(r.TaskID, string(core.TaskStartOver)) {
		return result, fmt.Errorf("task start over requires a valid taskops lease")
	}
	if err := r.Validate(); err != nil {
		return result, err
	}
	// The read precedes the transaction, which holds its own connection. Only
	// a start-over that writes a successor needs it (req-security-boundaries REQ-3).
	titleSecrets := store.ReadTaskTitleSecrets(ctx, s)
	// attempt runs the start over in one transaction. With subscribe it
	// records the automatic subscriptions in that transaction; lost reports
	// that a subscription write may have ended it.
	attempt := func(subscribe bool) (lost bool, err error) {
		result = core.TaskStartOverResult{}
		err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			ws := workspace(ctx)
			if err := lockDependencyEdgesTx(ctx, tx, ws); err != nil {
				return err
			}
			// The retiring task's own task-operation lock, then its parent's,
			// come before the claim lock and the first row lock
			// (lockParentTaskOperationTx). lockWorkOrderTaskTx takes the same
			// task-operation lock again, which PostgreSQL grants to its holder.
			if err := lockTaskOperationTx(ctx, tx, ws, r.TaskID); err != nil {
				return err
			}
			if err := lockParentTaskOperationTx(ctx, tx, ws, r.TaskID); err != nil {
				return err
			}
			if err := lockWorkOrderTaskTx(ctx, tx, ws, r.TaskID); err != nil {
				return err
			}
			var locked string
			if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, r.TaskID).Scan(&locked); err != nil {
				return notFound(err, "task %s", r.TaskID)
			}
			row, err := q.GetTask(ctx, db.GetTaskParams{ID: r.TaskID, WorkspaceID: ws})
			if err != nil {
				return err
			}
			old := taskFromDB(row)
			var successorID, reason, note string
			err = tx.QueryRow(ctx, `SELECT successor_id,reason,note FROM task_start_overs WHERE workspace_id=$1 AND task_id=$2 AND request_id=$3`, ws, r.TaskID, r.RequestID).Scan(&successorID, &reason, &note)
			if err == nil {
				if reason != r.Reason || note != r.Note {
					return store.ErrStartOverRequestConflict
				}
				successor, err := q.GetTask(ctx, db.GetTaskParams{ID: successorID, WorkspaceID: ws})
				if err != nil {
					return err
				}
				drops, dropErr := startOverDroppedContextTx(ctx, tx, ws, successorID)
				if dropErr != nil {
					return dropErr
				}
				result = core.TaskStartOverResult{Task: old, Successor: taskFromDB(successor), DroppedContext: drops}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if core.TaskTerminal(old.State) {
				return store.ErrTaskTerminal
			}
			if _, err := core.TransitionTask(old.State, core.TaskStartOver); err != nil {
				return err
			}
			// An event's position is (at, id); a numeric ID follows neither insertion
			// nor commit order (component-persistence).
			rows, err := tx.Query(ctx, `SELECT kind,payload_json FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at,id`, ws, r.TaskID)
			if err != nil {
				return err
			}
			var events []core.Event
			for rows.Next() {
				var event core.Event
				if err := rows.Scan(&event.Kind, &event.Payload); err != nil {
					rows.Close()
					return err
				}
				events = append(events, event)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			requirements, pinned := store.ActiveTaskContextReferences(events)
			attached := store.TaskContextInput{}
			for id := range requirements {
				attached.RequirementIDs = append(attached.RequirementIDs, id)
			}
			for id := range pinned {
				attached.DesignIDs = append(attached.DesignIDs, id)
			}
			attached, pinned, drops, err := store.PartitionStartOverContext(attached, pinned, func(input store.TaskContextInput) error {
				_, validateErr := validateTaskContextTx(ctx, tx, ws, input)
				return validateErr
			})
			if err != nil {
				return err
			}
			var dependencies []string
			rows, err = tx.Query(ctx, `SELECT d.id FROM task_dependencies e JOIN tasks d ON d.workspace_id=e.workspace_id AND d.id=e.depends_on_task_id WHERE e.workspace_id=$1 AND e.task_id=$2 AND d.state NOT IN ('merged','closed') ORDER BY d.id`, ws, r.TaskID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				dependencies = append(dependencies, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			var plan string
			var version int
			err = tx.QueryRow(ctx, `SELECT s.version,s.content FROM task_specs s JOIN tasks t ON t.id=s.task_id WHERE t.workspace_id=$1 AND s.task_id=$2 AND s.approved ORDER BY s.version DESC LIMIT 1`, ws, r.TaskID).Scan(&version, &plan)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			next, titleStats, err := store.StartOverSuccessor(old, r, titleSecrets)
			if err != nil {
				return err
			}
			intervention := core.Intervention{TaskID: old.ID, Action: core.InterventionCancel, ReasonCode: r.Reason, Comment: r.Note, At: next.CreatedAt}
			if err := s.cancelTaskTx(ctx, tx, q, intervention); err != nil {
				return err
			}
			if err := store.TaskStartOverFault(ctx, "successor"); err != nil {
				return err
			}
			if err := s.createTaskTx(store.WithTaskTitleRedactions(ctx, titleStats), tx, q, next, dependencies, attached, pinned); err != nil {
				return err
			}
			if version > 0 {
				content := store.StartOverPlanContent(old.ID, version, plan)
				id := fmt.Sprintf("%x", sha256.Sum256(content))
				if _, err := tx.Exec(ctx, `INSERT INTO artifacts(id,workspace_id,name,content_type,size_bytes,content,created_at) VALUES($1,$2,$3,'text/markdown',$4,$5,$6) ON CONFLICT(workspace_id,id) DO NOTHING`, id, ws, "previous-approved-plan.md", len(content), content, next.CreatedAt); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO artifact_links(workspace_id,artifact_id,task_id,role) VALUES($1,$2,$3,'task_context') ON CONFLICT DO NOTHING`, ws, id, next.ID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE tasks SET superseded_by=$3 WHERE workspace_id=$1 AND id=$2`, ws, old.ID, next.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_start_overs(workspace_id,task_id,request_id,successor_id,reason,note,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, ws, old.ID, r.RequestID, next.ID, r.Reason, r.Note, next.CreatedAt); err != nil {
				return err
			}
			if err := insertEvent(ctx, q, core.Event{TaskID: old.ID, Kind: "task.started_over", At: next.CreatedAt, Payload: core.JSONPayload(map[string]any{"request_id": r.RequestID, "reason": r.Reason, "note": r.Note, "successor_id": next.ID})}); err != nil {
				return err
			}
			if len(drops) > 0 {
				if err := insertEvent(ctx, q, core.Event{TaskID: next.ID, Kind: store.TaskStartOverContextDropped, At: next.CreatedAt, Payload: store.StartOverDroppedContextPayload(drops)}); err != nil {
					return err
				}
			}
			if err := s.settleTaskDecisionsTx(ctx, tx, q, old.ID, core.TaskClosed, false); err != nil {
				return err
			}
			// The start over's automatic subscriptions commit with the successor
			// and its dispatch intent, so no worker can route an occurrence of
			// the successor before they are visible (component-operator-
			// notifications invariant 17; req-operator-notifications AC-5.2,
			// AC-5.4). A replay returned above and records none.
			writes := store.StartOverSubscriptions(ctx, old, next)
			if !subscribe {
				logSkippedTaskSubscriptions(writes)
			} else if err := recordTaskSubscriptionsTx(ctx, tx, writes, next.CreatedAt); err != nil {
				lost = errors.Is(err, errSubscriptionTransactionLost)
				return err
			}
			if err := store.TaskStartOverFault(ctx, store.TaskStartOverSubscribedStep); err != nil {
				return err
			}
			old.State = core.TaskClosed
			old.NextStage = ""
			old.RecoveryStage = ""
			old.GateKind = ""
			old.SupersededBy = next.ID
			result = core.TaskStartOverResult{Task: old, Successor: next, Created: true, DroppedContext: drops}
			return nil
		})
		return lost, err
	}
	lost, err := attempt(true)
	if lost {
		// A subscription savepoint failed, so the transaction may be gone; it
		// rolled back with nothing written. The start over runs once more
		// without subscriptions, so the advisory failure never fails or rolls
		// back the start over, and no subscription becomes visible after a
		// worker could route the successor (component-operator-notifications
		// invariants 11 and 17; DEC-163(4)).
		_, err = attempt(false)
	}
	if err == nil && result.Created {
		store.NoteMutationCommitted(ctx)
		store.NoteSubscriptionsRecorded(ctx)
	}
	return result, err
}

func startOverDroppedContextTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) ([]core.TaskStartOverDroppedContext, error) {
	rows, err := tx.Query(ctx, `SELECT kind,payload_json FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at,id`, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		var event core.Event
		if err := rows.Scan(&event.Kind, &event.Payload); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return store.StartOverDroppedContextFromEvents(events), nil
}
