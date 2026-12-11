package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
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
	// afterCommit holds the person's participation in the original task,
	// which the committing attempt records after its commit.
	var afterCommit []store.TaskSubscriptionWrite
	attempt := func(subscribe bool) (lost bool, err error) {
		result, afterCommit = core.TaskStartOverResult{}, nil
		err = s.withTx(ctx, func(tx *sql.Tx) error {
			ws := documentWorkspace(ctx)
			// Match dependency writers: task operation before the workspace graph lock.
			if err := s.lockTaskOperation(ctx, tx, ws, r.TaskID); err != nil {
				return err
			}
			if err := lockDependencyEdgesTx(ctx, tx, ws); err != nil {
				return err
			}
			var locked string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, r.TaskID).Scan(&locked); err != nil {
				return notFound(err, "task %s", r.TaskID)
			}
			old, err := getTaskRow(ctx, tx, r.TaskID)
			if err != nil {
				return err
			}
			var successorID, reason, note string
			err = tx.QueryRowContext(ctx, `SELECT successor_id,reason,note FROM task_start_overs WHERE workspace_id=? AND task_id=? AND request_id=?`, ws, r.TaskID, r.RequestID).Scan(&successorID, &reason, &note)
			if err == nil {
				if reason != r.Reason || note != r.Note {
					return store.ErrStartOverRequestConflict
				}
				successor, err := getTaskRow(ctx, tx, successorID)
				if err != nil {
					return err
				}
				drops, dropErr := startOverDroppedContextTx(ctx, tx, ws, successorID)
				if dropErr != nil {
					return dropErr
				}
				result = core.TaskStartOverResult{Task: old, Successor: successor, DroppedContext: drops}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if core.TaskTerminal(old.State) {
				return store.ErrTaskTerminal
			}
			if _, err := core.TransitionTask(old.State, core.TaskStartOver); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, `SELECT kind,payload_json FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key ORDER BY at,id`, ws, r.TaskID)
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
			rows, err = tx.QueryContext(ctx, `SELECT d.id FROM task_dependencies e JOIN tasks d ON d.workspace_id=e.workspace_id AND d.id=e.depends_on_task_id WHERE e.workspace_id=? AND e.task_id=? AND d.state NOT IN ('merged','closed') ORDER BY d.id`, ws, r.TaskID)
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
			err = tx.QueryRowContext(ctx, `SELECT s.version,s.content FROM task_specs s JOIN tasks t ON t.id=s.task_id WHERE t.workspace_id=? AND s.task_id=? AND s.approved ORDER BY s.version DESC LIMIT 1`, ws, r.TaskID).Scan(&version, &plan)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			next, titleStats, err := store.StartOverSuccessor(old, r, titleSecrets)
			if err != nil {
				return err
			}
			intervention := core.Intervention{TaskID: old.ID, Action: core.InterventionCancel, ReasonCode: r.Reason, Comment: r.Note, At: next.CreatedAt}
			if err := s.cancelTaskTx(ctx, tx, normalizeIntervention(ctx, intervention)); err != nil {
				return err
			}
			if err := store.TaskStartOverFault(ctx, "successor"); err != nil {
				return err
			}
			if err := s.createTaskTx(store.WithTaskTitleRedactions(ctx, titleStats), tx, next, dependencies, attached, pinned); err != nil {
				return err
			}
			if version > 0 {
				content := store.StartOverPlanContent(old.ID, version, plan)
				artifact, err := prepareArtifact(ctx, core.Artifact{Name: "previous-approved-plan.md", ContentType: "text/markdown", TaskID: next.ID, Role: core.ArtifactRoleTaskContext, CreatedAt: next.CreatedAt}, content)
				if err != nil {
					return err
				}
				if err := insertArtifactTx(ctx, tx, artifact, content); err != nil {
					return err
				}
			}
			if _, err := activityExec(ctx, tx, ws, `UPDATE tasks SET superseded_by=? WHERE workspace_id=? AND id=?`, next.ID, ws, old.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_start_overs(workspace_id,task_id,request_id,successor_id,reason,note,created_at) VALUES(?,?,?,?,?,?,?)`, ws, old.ID, r.RequestID, next.ID, r.Reason, r.Note, next.CreatedAt); err != nil {
				return err
			}
			if err := taskEvent(ctx, tx, core.Event{TaskID: old.ID, Kind: "task.started_over", At: next.CreatedAt, Payload: core.JSONPayload(map[string]any{"request_id": r.RequestID, "reason": r.Reason, "note": r.Note, "successor_id": next.ID})}); err != nil {
				return err
			}
			if len(drops) > 0 {
				if err := taskEvent(ctx, tx, core.Event{TaskID: next.ID, Kind: store.TaskStartOverContextDropped, At: next.CreatedAt, Payload: store.StartOverDroppedContextPayload(drops)}); err != nil {
					return err
				}
			}
			// The successor's automatic subscriptions commit with the successor
			// and its dispatch intent, so no worker can route an occurrence of
			// the successor before they are visible (component-operator-
			// notifications invariant 17; req-operator-notifications AC-5.2,
			// AC-5.4). No other transaction can hold a successor's
			// subscription row, because nothing outside this transaction knows
			// the successor's ID, so these writes never wait on another
			// writer's lock. A replay returned above and records none. After a
			// rejected subscription statement, the transaction survived only
			// when its own start-over row is still there.
			survived := func() (bool, error) {
				var count int
				err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_start_overs WHERE workspace_id=? AND task_id=? AND request_id=? AND successor_id=?`, ws, old.ID, r.RequestID, next.ID).Scan(&count)
				return count == 1, err
			}
			var successorWrites []store.TaskSubscriptionWrite
			for _, write := range store.StartOverSubscriptions(ctx, old, next) {
				if write.TaskID == next.ID {
					successorWrites = append(successorWrites, write)
				} else {
					afterCommit = append(afterCommit, write)
				}
			}
			if !subscribe {
				logSkippedTaskSubscriptions(successorWrites)
			} else if err := recordTaskSubscriptionsTx(ctx, tx, successorWrites, next.CreatedAt, survived); err != nil {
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
		// A subscription write may have ended the transaction, which then
		// rolled back with nothing written. The start over runs once more
		// without subscriptions, so the advisory failure never fails or rolls
		// back the start over, and no subscription becomes visible after a
		// worker could route the successor (component-operator-notifications
		// invariants 11 and 17; DEC-163(4)).
		_, err = attempt(false)
	}
	if err == nil && result.Created {
		// Another transaction can hold the person's subscription row on the
		// original task, and a SingleStore row-lock wait has no savepoint to
		// fall back to. The participation is therefore recorded after the
		// commit, before this call returns, so the request's routing hold
		// still orders it before every occurrence the start over opened on
		// the original task. A wait or a failure here can delay the answer,
		// is logged, and never fails or rolls back the committed start over
		// (component-operator-notifications invariants 11 and 17;
		// DEC-163(4)).
		for _, write := range afterCommit {
			s.recordTaskSubscriptionAfterCommit(ctx, write, result.Successor.CreatedAt)
		}
		store.NoteMutationCommitted(ctx)
		store.NoteSubscriptionsRecorded(ctx)
	}
	return result, err
}

func startOverDroppedContextTx(ctx context.Context, tx *sql.Tx, workspaceID, taskID string) ([]core.TaskStartOverDroppedContext, error) {
	rows, err := tx.QueryContext(ctx, `SELECT kind,payload_json FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key ORDER BY at,id`, workspaceID, taskID)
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
