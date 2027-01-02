package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Store) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApplyTaskCommand")
	if command.Kind == core.TaskStartOver {
		return core.Task{}, fmt.Errorf("task start over requires StartOverTaskCommand")
	}
	if !lease.ValidFor(id) {
		return core.Task{}, fmt.Errorf("task lifecycle mutation requires a valid taskops lease")
	}
	decisions, err := store.PrepareTaskDecisions(ctx, s, id, command.Decisions)
	if err != nil {
		return core.Task{}, err
	}
	var result core.Task
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		key := "conveyor:task-operation:" + workspace(ctx) + ":" + id
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
			return err
		}
		if decisions != nil {
			// The plan's claim is still live here: its order completes after the
			// plan version commits.
			order, err := lockedUploadOrderTx(ctx, tx, id, command.Decisions.WorkOrderID)
			if err != nil {
				return err
			}
			if err = s.recordSubmittedDecisionsTx(ctx, tx, q, id, "", decisions, order); err != nil {
				return err
			}
		}
		var applyErr error
		result, applyErr = s.applyTaskCommandTx(ctx, tx, q, id, command)
		return applyErr
	})
	return result, err
}

// lockTaskOperationTx takes the task-operation lock for the transaction. Every
// holder must hash the key with hashtext: hashtextextended of the same string is
// a different lock and serializes with nothing (DEC-50; component-persistence).
func lockTaskOperationTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "conveyor:task-operation:"+workspaceID+":"+taskID)
	return err
}

// Lock order for a command that closes or merges a child of a planned parent:
// take the command's own task-operation lock, then its parent's
// task-operation lock, then the command and dependent task rows, then the
// parent row for the close check, followed by any dependent rows the parent
// close itself must refresh. Both operation locks are held before the first
// row write, so a sibling's terminal command waits on the parent's lock and
// never while it holds its own child row. The foreign-key check of a repeat
// child update takes FOR KEY SHARE on the parent row; the parent close takes
// FOR NO KEY UPDATE, which does not conflict with it (component-persistence
// invariant 7; component-task-lifecycle invariants 8 and 50; DEC-50).

// lockParentTaskOperationTx takes the task-operation lock of the planned
// parent of taskID, after the caller's own task-operation lock and before
// the caller's first row lock or write. A task without a parent, or one that
// does not exist, takes nothing; the caller's own read reports a missing task.
func lockParentTaskOperationTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) error {
	var parentID *string
	err := tx.QueryRow(ctx, `SELECT parent_task_id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspaceID, taskID).Scan(&parentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if parentID == nil || *parentID == "" {
		return nil
	}
	return lockTaskOperationTx(ctx, tx, workspaceID, *parentID)
}

// taskStateGuardError names the refusal when a guarded task-state write matched
// no row: another writer moved the task after this command read it, so the
// command must not overwrite that state (DEC-50; req-task-lifecycle-and-queue
// AC-1.1). Any other error passes through unchanged.
func taskStateGuardError(ctx context.Context, q *db.Queries, id, command string, err error) error {
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	row, readErr := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
	if readErr != nil {
		return notFound(readErr, "task %s", id)
	}
	current := core.TaskState(row.State)
	return &core.ErrInvalidTransition{Space: core.TaskLifecycle, From: string(current), Command: command, Allowed: core.TaskTransitionAlternatives(current)}
}

// dispatchFailureTx reads every dispatch.failed event of the task and returns
// the first one recorded for jobID. A caller that appends on absence holds the
// task-operation lock first: this statement then sees every event an earlier
// holder committed.
func dispatchFailureTx(ctx context.Context, tx pgx.Tx, taskID, jobID string) (store.DispatchFailure, bool, error) {
	rows, err := tx.Query(ctx, `SELECT e.id, e.payload_json, e.at FROM events e JOIN tasks t ON t.id = e.task_id
WHERE e.task_id = $1 AND t.workspace_id = $2 AND e.kind = $3`, taskID, workspace(ctx), store.DispatchFailedEventKind)
	if err != nil {
		return store.DispatchFailure{}, false, err
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		event := core.Event{TaskID: taskID, Kind: store.DispatchFailedEventKind}
		var payload []byte
		if err := rows.Scan(&event.ID, &payload, &event.At); err != nil {
			return store.DispatchFailure{}, false, err
		}
		event.Payload = payload
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return store.DispatchFailure{}, false, err
	}
	failure, found := store.FirstDispatchFailure(events, jobID)
	return failure, found, nil
}

// lockedDispatchFailureTx takes the task-operation lock, checks that the task
// exists, and reads the failure recorded for jobID.
func lockedDispatchFailureTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID, jobID string) (store.DispatchFailure, bool, error) {
	if err := lockTaskOperationTx(ctx, tx, workspace(ctx), taskID); err != nil {
		return store.DispatchFailure{}, false, err
	}
	if _, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)}); err != nil {
		return store.DispatchFailure{}, false, notFound(err, "task %s", taskID)
	}
	return dispatchFailureTx(ctx, tx, taskID, jobID)
}

func (s *Store) GetDispatchFailure(ctx context.Context, taskID, jobID string) (failure store.DispatchFailure, found bool, err error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDispatchFailure")
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var readErr error
		failure, found, readErr = lockedDispatchFailureTx(ctx, tx, q, taskID, jobID)
		return readErr
	})
	if err != nil {
		return store.DispatchFailure{}, false, err
	}
	return failure, found, nil
}

func (s *Store) RecordDispatchFailure(ctx context.Context, taskID string, failure store.DispatchFailure) (store.DispatchFailure, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordDispatchFailure")
	if err := failure.Validate(); err != nil {
		return store.DispatchFailure{}, err
	}
	recorded := failure
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		existing, found, err := lockedDispatchFailureTx(ctx, tx, q, taskID, failure.JobID)
		if err != nil {
			return err
		}
		if found {
			recorded = existing
			return nil
		}
		return insertEvent(ctx, q, failure.Event(taskID))
	})
	if err != nil {
		return store.DispatchFailure{}, err
	}
	return recorded, nil
}

// applyTaskCommandTx applies one lifecycle command inside a transaction that
// already holds the task-operation lock (component-task-lifecycle).
func (s *Store) applyTaskCommandTx(ctx context.Context, tx pgx.Tx, q *db.Queries, id string, command taskops.Command) (core.Task, error) {
	var result core.Task
	err := func() error {
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if command.ApprovedPlanVersion > 0 {
			beforeTask := taskFromDB(before)
			var latestVersion int
			var latestApproved bool
			specErr := tx.QueryRow(ctx, `SELECT version, approved FROM task_specs WHERE task_id=$1 ORDER BY version DESC LIMIT 1`, id).Scan(&latestVersion, &latestApproved)
			if errors.Is(specErr, pgx.ErrNoRows) || (specErr == nil && (beforeTask.State != core.TaskAwaiting || beforeTask.GateKind != core.GateKindPlanApproval || latestVersion != command.ApprovedPlanVersion || !latestApproved)) {
				taskops.NoteNoOpCommand(ctx)
				result = beforeTask
				return nil
			}
			if specErr != nil {
				return specErr
			}
		}
		if command.GateRefresh != nil && !store.GateRefreshDue(taskFromDB(before), command.GateRefresh) {
			// Another observer or a competing act moved the gate on first
			// (component-submission-merge invariants 21 and 31).
			taskops.NoteNoOpCommand(ctx)
			result = taskFromDB(before)
			return nil
		}
		// The caller holds the task-operation lock the plan acts take, so the
		// plan state read here is the one the proceed step commits against.
		if command, err = store.PrepareTaskCommand(command, core.TaskState(before.State), core.GateKind(before.GateKind.String), core.PlanState(before.PlanState)); err != nil {
			return err
		}
		state, err := core.TransitionTask(core.TaskState(before.State), command.Kind)
		if err != nil {
			return err
		}
		if before.ParentTaskID.Valid && core.TaskTerminal(state) {
			// A terminal child command closes its parent inline, so it takes
			// the parent's task-operation lock before its first write, in the
			// lock order above lockParentTaskOperationTx.
			if err = lockTaskOperationTx(ctx, tx, workspace(ctx), before.ParentTaskID.String); err != nil {
				return err
			}
		}
		ready, err := verifyReviewReadyTx(ctx, tx, taskFromDB(before))
		if err != nil {
			return err
		}
		if !ready {
			if state == core.TaskApproved || state == core.TaskMerged {
				return fmt.Errorf("verification is required before approval or merge")
			}
			failure, failureErr := polishFailureTx(ctx, tx, taskFromDB(before))
			if failureErr != nil {
				return failureErr
			}
			returns := store.ReviewReturnsToVerify(taskFromDB(before), failure)
			if command.NextStage == core.StageReview && returns {
				command.NextStage = core.StageVerify
			}
			if command.RecoveryStage == core.StageReview && returns {
				command.RecoveryStage = core.StageVerify
			}
		}
		store.TaskCommandRead(ctx, id, core.TaskState(before.State))
		planMove, err := store.TaskCommandPlanStateMove(id, core.PlanState(before.PlanState), command.PlanState)
		if err != nil {
			return err
		}
		if err = store.ValidateTaskCommandPlanVersion(command); err != nil {
			return err
		}
		if command.PlanVersion != nil {
			// The submitted plan version commits with its plan-state move and
			// its risk order (taskops.Command.PlanVersion;
			// req-task-plan-state AC-1.2).
			spec := *command.PlanVersion
			spec.TaskID = id
			if _, err = insertSpecVersionTx(ctx, q, spec); err != nil {
				return err
			}
		}
		var final *core.TaskApproval
		if command.FinalApproval != nil {
			prepared, prepareErr := store.PrepareFinalTaskApproval(taskFromDB(before), command.Kind, *command.FinalApproval, time.Now())
			if prepareErr != nil {
				return prepareErr
			}
			final = &prepared
		}
		var bypass *core.Event
		if command.Bypass != nil {
			event, bypassErr := store.PrepareMergeBypass(taskFromDB(before), command.Kind, *command.Bypass, final)
			if bypassErr != nil {
				return bypassErr
			}
			bypass = &event
		}
		if command.GateRefresh != nil {
			// The stale mark commits with the transition, so no reader sees
			// an unreviewed head still offered at the gate
			// (req-review-gates-evidence AC-4.7).
			refresh := *command.GateRefresh
			if _, err = tx.Exec(ctx, `UPDATE tasks SET approved_head_sha='', approval_stale=true, refresh_baseline_sha=$1, refresh_head_sha=$2, reviewed_head_sha=$2, refresh_review_scope=$3, updated_at=now() WHERE workspace_id=$4 AND id=$5`,
				refresh.Baseline, refresh.Head, refresh.Scope, workspace(ctx), id); err != nil {
				return err
			}
			if err = s.supersedeVerificationTx(ctx, tx, id, refresh.Head); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, store.GateRefreshStaleEvent(before.WorkspaceID, id, refresh)); err != nil {
				return err
			}
		}
		if command.ProjectStages {
			updated, updateErr := q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{
				ID: id, WorkspaceID: workspace(ctx), ExpectedState: before.State, State: string(state), NextStage: string(command.NextStage), RecoveryStage: string(command.RecoveryStage),
				GateKind: string(core.GateKindFor(state, command.Kind)),
			})
			if updateErr != nil {
				return taskStateGuardError(ctx, q, id, string(command.Kind), updateErr)
			}
			result = taskFromDB(updated)
		} else {
			updated, updateErr := q.UpdateTaskState(ctx, db.UpdateTaskStateParams{ID: id, WorkspaceID: workspace(ctx), ExpectedState: before.State, State: string(state), GateKind: string(core.GateKindFor(state, command.Kind))})
			if updateErr != nil {
				return taskStateGuardError(ctx, q, id, string(command.Kind), updateErr)
			}
			result = taskFromDB(updated)
		}
		if core.TaskTerminal(state) {
			if err := deleteProposedTaskContextTx(ctx, tx, id); err != nil {
				return err
			}
			actor := store.ActorFromContext(ctx)
			if _, err := cancelTaskWorkOrdersTx(ctx, tx, q, id, command.Kind, actor.ID, actor.Role, time.Now().UTC()); err != nil {
				return err
			}
		}
		// The failure that parks the task precedes its state change
		// (component-durable-queue rule 9).
		failed, failureDue, err := store.CommandDispatchFailure(id, command, func(jobID string) (bool, error) {
			_, exists, readErr := dispatchFailureTx(ctx, tx, id, jobID)
			return exists, readErr
		})
		if err != nil {
			return err
		}
		if failureDue {
			if err := insertEvent(ctx, q, failed); err != nil {
				return err
			}
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: id, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": before.State, "to": state, "command": command.Kind})}); err != nil {
			return err
		}
		if planMove != nil {
			if err := setTaskPlanStateTx(ctx, tx, id, command.PlanState.To); err != nil {
				return err
			}
			result.PlanState = command.PlanState.To
			if err := insertEvent(ctx, q, *planMove); err != nil {
				return err
			}
		}
		if recorded := store.CommandRecordsPlan(command); planMove != nil || recorded {
			if err := applyPlanRiskMoveTx(ctx, tx, q, id, core.PlanState(before.PlanState), command.PlanState.Cause, recorded, time.Now().UTC()); err != nil {
				return err
			}
		}
		if final != nil {
			// The approval that completes the count commits with the merge
			// (req-risk-based-review AC-8.7).
			if _, _, err := insertTaskApprovalTx(ctx, tx, q, *final); err != nil {
				return err
			}
		}
		if bypass != nil {
			// The bypass commits with the completion it explains, once per
			// task and head (component-submission-merge invariant 66).
			if err := insertEvent(ctx, q, *bypass); err != nil {
				return err
			}
		}
		if command.FailureMessage != "" && command.Kind != core.TaskDispatchFailFinal {
			if err := insertEvent(ctx, q, store.UnkeyedDispatchFailedEvent(id, command)); err != nil {
				return err
			}
		}
		if err := s.recordDependencyOutcomeTx(ctx, tx, id, state, time.Now().UTC()); err != nil {
			return err
		}
		if command.ProjectStages {
			if err := insertEvent(ctx, q, core.Event{TaskID: id, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{
				"from_stage": before.NextStage, "next_stage": command.NextStage, "recovery_stage": command.RecoveryStage, "state": state,
			})}); err != nil {
				return err
			}
		}
		if before.ParentTaskID.Valid && core.TaskTerminal(state) {
			if _, err := s.closeBlueprintParentTx(ctx, tx, q, before.ParentTaskID.String); err != nil {
				return err
			}
		}
		if command.Kind == core.TaskRecover {
			// The recovered task is the parent here, and the caller holds its
			// task-operation lock.
			closed, closeErr := s.closeBlueprintParentTx(ctx, tx, q, id)
			if closeErr != nil {
				return closeErr
			}
			if closed {
				result.State = core.TaskClosed
			}
		}
		// Decisions are documents, so they come after every task lock.
		if core.TaskTerminal(state) {
			if err := s.settleTaskDecisionsTx(ctx, tx, q, id, state, store.ReviewedMerge(core.TaskState(before.State), taskFromDB(before).GateKind, command.Kind)); err != nil {
				return err
			}
		}
		if result.State == core.TaskQueued {
			_, err := s.enqueueTaskTx(ctx, tx, id, before.WorkspaceID)
			return err
		}
		return nil
	}()
	return result, err
}

// closeBlueprintParentTx applies the level-triggered blueprint close edge.
// The caller already holds the parent's task-operation lock, the lock every
// ordinary lifecycle command of the parent takes, from before its first row
// write (the lock order above lockParentTaskOperationTx). The parent row lock
// is FOR NO KEY UPDATE: no parent key changes, it still excludes every other
// write of the parent row, and it does not wait on the FOR KEY SHARE that a
// child's foreign-key check holds. State and child eligibility are
// revalidated under both locks.
func (s *Store) closeBlueprintParentTx(ctx context.Context, tx pgx.Tx, q *db.Queries, parentID string) (bool, error) {
	var parentState core.TaskState
	if err := tx.QueryRow(ctx, `SELECT state FROM tasks
		WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, workspace(ctx), parentID).Scan(&parentState); err != nil {
		return false, notFound(err, "task %s", parentID)
	}
	closed, err := core.TransitionTask(parentState, core.TaskBlueprintClose)
	if err != nil {
		return false, nil
	}
	var childCount, nonTerminal int
	if err = tx.QueryRow(ctx, `SELECT count(*),
		count(*) FILTER (WHERE state NOT IN ('merged','closed'))
		FROM tasks WHERE workspace_id=$1 AND parent_task_id=$2`,
		workspace(ctx), parentID).Scan(&childCount, &nonTerminal); err != nil {
		return false, err
	}
	if childCount == 0 || nonTerminal != 0 {
		return false, nil
	}
	if _, err = q.UpdateTaskState(ctx, db.UpdateTaskStateParams{
		ID: parentID, WorkspaceID: workspace(ctx), ExpectedState: string(parentState), State: string(closed), GateKind: string(core.GateKindFor(closed, core.TaskBlueprintClose)),
	}); err != nil {
		return false, taskStateGuardError(ctx, q, parentID, string(core.TaskBlueprintClose), err)
	}
	if err = deleteProposedTaskContextTx(ctx, tx, parentID); err != nil {
		return false, err
	}
	actor := store.ActorFromContext(ctx)
	if _, err = cancelTaskWorkOrdersTx(ctx, tx, q, parentID, core.TaskBlueprintClose, actor.ID, actor.Role, time.Now().UTC()); err != nil {
		return false, err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: parentID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{
		"from": parentState, "to": closed, "command": core.TaskBlueprintClose,
	})}); err != nil {
		return false, err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: parentID, Kind: "blueprint.closed", Payload: core.JSONPayload(map[string]any{
		"children": childCount, "terminal_states": []core.TaskState{core.TaskMerged, core.TaskClosed},
	})}); err != nil {
		return false, err
	}
	if err = s.recordDependencyOutcomeTx(ctx, tx, parentID, closed, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, s.settleTaskDecisionsTx(ctx, tx, q, parentID, closed, false)
}

func (s *Store) resumeDependencyQueueClocksTx(ctx context.Context, tx pgx.Tx, taskID string, now time.Time) error {
	var blocked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM task_dependencies edge
		JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
			AND dependency.id=edge.depends_on_task_id
		WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
	)`, workspace(ctx), taskID).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE work_orders
		SET queue_deadline=queue_deadline+($1-queue_blocked_at),
			queue_blocked_at=NULL, updated_at=$1
		WHERE workspace_id=$2 AND task_id=$3 AND stage IN ('implement','verify')
			AND state='queued' AND queue_blocked_at IS NOT NULL`,
		now, workspace(ctx), taskID)
	if err == nil && tag.RowsAffected() > 0 {
		// The resume appends no event, so it raises its own deadline notice
		// (component-task-lifecycle, Dependency commands).
		raiseTx(tx, store.DependencyResumeDeadlineNotice(workspace(ctx), now))
	}
	return err
}

func (s *Store) recordDependencyOutcomeTx(ctx context.Context, tx pgx.Tx, dependencyID string, state core.TaskState, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT task_id FROM task_dependencies
		WHERE workspace_id=$1 AND depends_on_task_id=$2 ORDER BY task_id`,
		workspace(ctx), dependencyID)
	if err != nil {
		return err
	}
	var dependents []string
	for rows.Next() {
		var dependentID string
		if err = rows.Scan(&dependentID); err != nil {
			rows.Close()
			return err
		}
		dependents = append(dependents, dependentID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if state == core.TaskMerged {
		for _, dependentID := range dependents {
			if err = s.resumeDependencyQueueClocksTx(ctx, tx, dependentID, now); err != nil {
				return err
			}
		}
		return nil
	}
	if !core.TaskTerminal(state) {
		return nil
	}
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return err
	}
	for _, dependentID := range dependents {
		payload := core.JSONPayload(map[string]any{
			"task_id": dependentID, "depends_on_task_id": dependencyID, "dependency_state": state,
		})
		var insertedID int64
		err = tx.QueryRow(ctx, `INSERT INTO events
			(workspace_id,task_id,job_id,kind,actor_id,actor_role,payload_json,at)
			VALUES ($1,$2,NULL,'task.dependency_unsatisfiable',$3,$4,$5,$6)
			ON CONFLICT DO NOTHING
			RETURNING id`,
			workspace(ctx), dependentID, actor.ID, actor.Role, payload, now).Scan(&insertedID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		store.NoteCommittedTaskEvent(ctx, core.Event{TaskID: dependentID, ID: insertedID, Kind: "task.dependency_unsatisfiable", ActorID: actor.ID, ActorRole: actor.Role})
		raiseTaskNotice(ctx, tx, dependentID)
		if err = refreshTaskActivityColumns(ctx, tx, dependentID); err != nil {
			return err
		}
	}
	return nil
}

func retireWorkOrderSiblingsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID string, authoritative core.WorkOrder, reason string, now time.Time, olderOnly bool) error {
	// Review seats are intentionally parallel siblings, not superseded retries.
	if authoritative.Stage == core.StageReview {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id,job_id,state FROM work_orders
		WHERE workspace_id=$1 AND task_id=$2 AND stage=$3 AND id<>$4 AND state IN ('queued','stale','timed_out')
		AND (NOT $5 OR (created_at,id)<($6,$4))
		ORDER BY created_at,id FOR UPDATE`, workspaceID, authoritative.TaskID, authoritative.Stage, authoritative.ID, olderOnly, authoritative.CreatedAt)
	if err != nil {
		return err
	}
	type sibling struct {
		id, jobID string
		state     core.WorkOrderState
	}
	var siblings []sibling
	for rows.Next() {
		var item sibling
		if err = rows.Scan(&item.id, &item.jobID, &item.state); err != nil {
			rows.Close()
			return err
		}
		siblings = append(siblings, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range siblings {
		tag, updateErr := tx.Exec(ctx, `UPDATE work_orders SET state='cancelled',claimant_id='',session_id='',attempt_id='',
			client_token_hash='',agent='',model='',worker_id='',lease_expires_at=NULL,model_enforcement='',
			last_attempt_outcome=$1,next_retry_at=NULL,retry_suppressed=true,retry_suppression_reason='superseded',updated_at=$2
			WHERE workspace_id=$3 AND id=$4 AND state=$5`, core.WorkOrderOutcomeCancelled, now, workspaceID, item.id, item.state)
		if updateErr != nil {
			return updateErr
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("work order %s changed during sibling retirement", item.id)
		}
		if _, updateErr = tx.Exec(ctx, `UPDATE jobs SET state='failed',ended_at=COALESCE(ended_at,$1),updated_at=$1 WHERE id=$2`, now, item.jobID); updateErr != nil {
			return updateErr
		}
		if updateErr = insertEvent(ctx, q, core.Event{TaskID: authoritative.TaskID, JobID: item.jobID, Kind: "work_order.retired", Payload: core.JSONPayload(map[string]any{
			"work_order_id": item.id, "authoritative_work_order_id": authoritative.ID, "stage": authoritative.Stage,
			"prior_state": item.state, "new_state": core.WorkOrderCancelled, "reason": reason,
		}), At: now}); updateErr != nil {
			return updateErr
		}
	}
	return nil
}

func workOrderSupersessionGuardTx(ctx context.Context, tx pgx.Tx, workspaceID string, order core.WorkOrder, op core.RecoveryOperation) error {
	var task core.Task
	var policy []byte
	if err := tx.QueryRow(ctx, `SELECT id,state,next_stage,recovery_stage,setup_contract,reviewed_head_sha,approval_stale,refresh_head_sha,polish_fast_close_active,polish_fallback_delta,polish_head_sha FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, order.TaskID).
		Scan(&task.ID, &task.State, &task.NextStage, &task.RecoveryStage, &policy, &task.ReviewedHeadSHA, &task.ApprovalStale, &task.RefreshHeadSHA, &task.PolishFastCloseActive, &task.PolishFallbackDelta, &task.PolishHeadSHA); err != nil {
		return err
	}
	if len(policy) > 0 {
		if err := json.Unmarshal(policy, &task.SetupContract); err != nil {
			return err
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+workOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2 ORDER BY created_at,id FOR UPDATE`, workspaceID, order.TaskID)
	if err != nil {
		return err
	}
	var taskOrders []core.WorkOrder
	for rows.Next() {
		candidate, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		taskOrders = append(taskOrders, candidate)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err := store.WorkOrderRecoveryRefusalFor(op, task, order, taskOrders); err != nil {
		return err
	}
	eventRows, err := tx.Query(ctx, `SELECT kind, payload_json FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at,id`, workspaceID, order.TaskID)
	if err != nil {
		return err
	}
	var events []core.Event
	for eventRows.Next() {
		var kind string
		var payload []byte
		if scanErr := eventRows.Scan(&kind, &payload); scanErr != nil {
			eventRows.Close()
			return scanErr
		}
		events = append(events, core.Event{Kind: kind, Payload: payload})
	}
	if err = eventRows.Err(); err != nil {
		eventRows.Close()
		return err
	}
	eventRows.Close()
	return store.WorkOrderPlanRevisionRefusalFor(op, task, events, order.ID)
}

// setTaskPlanStateTx writes one plan-state move inside the caller's
// transaction; the caller appends its task.plan_state_changed event in the
// same transaction (component-plan-state invariant 3).
func setTaskPlanStateTx(ctx context.Context, tx pgx.Tx, id string, state core.PlanState) error {
	tag, err := tx.Exec(ctx, `UPDATE tasks SET plan_state=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, string(state))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("task %s: %w", id, store.ErrNotFound)
	}
	return nil
}
