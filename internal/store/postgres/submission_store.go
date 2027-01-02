package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Store) BindTaskApproval(ctx context.Context, id, headSHA string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "BindTaskApproval")
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return fmt.Errorf("approved head SHA is required")
	}
	return s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		task, err := q.BindTaskApproval(ctx, db.BindTaskApprovalParams{ID: id, WorkspaceID: workspace(ctx), HeadSha: headSHA})
		if err != nil {
			return notFound(err, "task %s", id)
		}
		return insertEvent(ctx, q, core.Event{TaskID: id, Kind: "approval.bound", Payload: core.JSONPayload(map[string]any{"workspace": task.WorkspaceID, "task_id": id, "approved_head": headSHA})})
	})
}

func (s *Store) MarkTaskApprovalStale(ctx context.Context, id, approvedHeadSHA, newHeadSHA, scope, reason string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MarkTaskApprovalStale")
	if approvedHeadSHA == "" || newHeadSHA == "" || approvedHeadSHA == newHeadSHA {
		return false, fmt.Errorf("distinct approved and new head SHAs are required")
	}
	created := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), id); err != nil {
			return err
		}
		task, err := q.MarkTaskApprovalStale(ctx, db.MarkTaskApprovalStaleParams{ID: id, WorkspaceID: workspace(ctx), ApprovedHeadSha: approvedHeadSHA, NewHeadSha: newHeadSHA, RefreshReviewScope: scope})
		if errors.Is(err, pgx.ErrNoRows) {
			if _, getErr := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)}); getErr != nil {
				return notFound(getErr, "task %s", id)
			}
			return nil
		}
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if err = s.supersedeVerificationTx(ctx, tx, id, newHeadSHA); err != nil {
			return err
		}
		created = true
		return insertEvent(ctx, q, core.Event{TaskID: id, Kind: "approval.stale", Payload: core.JSONPayload(map[string]any{"workspace": task.WorkspaceID, "task_id": id, "reason_code": reason, "approved_head": approvedHeadSHA, "new_head": newHeadSHA, "review_scope": scope})})
	})
	return created, err
}

// AdvanceTaskRefreshHead moves a stale approval's refresh target to the head
// most recently submitted for review, so the next refresh round contracts the
// pushed fix rather than the head recorded when the approval went stale
// . A clean-rebase exemption belongs to the recorded head alone, so the same
// update clears it, also for a head submitted again (req-review-gates-evidence
// AC-4.4). Re-advancing to the current refresh head with no exemption is an
// idempotent no-op.
func (s *Store) AdvanceTaskRefreshHead(ctx context.Context, id, newHeadSHA string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AdvanceTaskRefreshHead")
	newHeadSHA = strings.TrimSpace(newHeadSHA)
	if newHeadSHA == "" {
		return fmt.Errorf("new head SHA is required")
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), id); err != nil {
			return err
		}
		task, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if !task.ApprovalStale {
			return fmt.Errorf("task %s has no stale approval to refresh", id)
		}
		scope := store.ClearedRefreshExemption(task.RefreshReviewScope)
		if task.RefreshHeadSha == newHeadSHA && task.RefreshReviewScope == scope {
			return nil
		}
		if _, err = tx.Exec(ctx, `UPDATE tasks SET refresh_head_sha=$1, reviewed_head_sha=$1, refresh_review_scope=$4, updated_at=now() WHERE id=$2 AND workspace_id=$3`, newHeadSHA, id, workspace(ctx), scope); err != nil {
			return err
		}
		if err = s.supersedeVerificationTx(ctx, tx, id, newHeadSHA); err != nil {
			return err
		}
		return insertEvent(ctx, q, core.Event{TaskID: id, Kind: "review.refresh_head_advanced", Payload: core.JSONPayload(map[string]any{"workspace": task.WorkspaceID, "task_id": id, "approved_head": task.RefreshBaselineSha, "prior_head": task.RefreshHeadSha, "new_head": newHeadSHA, "review_scope": scope})})
	})
}

func (s *Store) SkipTaskRefresh(ctx context.Context, id, newHeadSHA, reason string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "SkipTaskRefresh")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if taskFromDB(before).SetupContract.VerifyStage {
			return fmt.Errorf("verify-stage tasks cannot skip refresh verification")
		}
		if current := taskFromDB(before); store.AtMergeApprovalGate(current) {
			// At the merge approval gate the skip moves the reviewed head
			// only: a scoped update, not the approved-task binding query
			// (req-review-gates-evidence AC-4.7).
			if err = lockWorkOrderTaskTx(ctx, tx, workspace(ctx), id); err != nil {
				return err
			}
			locked, lockErr := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
			if lockErr != nil {
				return notFound(lockErr, "task %s", id)
			}
			current = taskFromDB(locked)
			if !store.GateRefreshSkipDue(current, newHeadSHA) {
				return nil
			}
			tag, updateErr := tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1, approved_head_sha='', approval_stale=false, refresh_baseline_sha='', refresh_head_sha='', refresh_review_scope='', updated_at=now()
				WHERE workspace_id=$2 AND id=$3 AND state=$4 AND gate_kind=$5`, newHeadSHA, workspace(ctx), id, string(core.TaskAwaiting), string(core.GateKindMergeApproval))
			if updateErr != nil {
				return updateErr
			}
			if tag.RowsAffected() != 1 {
				return nil
			}
			if err = s.supersedeVerificationTx(ctx, tx, id, newHeadSHA); err != nil {
				return err
			}
			return insertEvent(ctx, q, store.RefreshSkippedEvent(locked.WorkspaceID, id, reason, current.ReviewedHeadSHA, newHeadSHA))
		}
		if _, err = q.SkipTaskRefresh(ctx, db.SkipTaskRefreshParams{ID: id, WorkspaceID: workspace(ctx), HeadSha: newHeadSHA}); err != nil {
			return err
		}
		return insertEvent(ctx, q, store.RefreshSkippedEvent(before.WorkspaceID, id, reason, before.ApprovedHeadSha, newHeadSHA))
	})
}

// ClaimBaseConflictCheck is a single conditional UPDATE, so concurrent
// dispatchers race on the row and exactly one sees RowsAffected()==1.
func (s *Store) ClaimBaseConflictCheck(ctx context.Context, workOrderID string, at time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimBaseConflictCheck")
	tag, err := s.boundary.Exec(ctx, `UPDATE work_orders SET base_conflict_checked_at=$3
		WHERE workspace_id=$1 AND id=$2 AND base_conflict_checked_at IS NULL`, workspace(ctx), workOrderID, at.UTC())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (s *Store) CreateConflictFixCommand(ctx context.Context, lease taskops.TaskLease, request store.ConflictFixRequest) (store.ConflictFixResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateConflictFixCommand")
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdCreate)) {
		return store.ConflictFixResult{}, fmt.Errorf("conflict-fix create requires a valid taskops lease")
	}
	if request.TaskID == "" || request.Job.TaskID != request.TaskID || request.Job.Stage != core.StageImplement ||
		request.WorkOrder.ID != request.Job.ID || request.WorkOrder.JobID != request.Job.ID ||
		request.WorkOrder.TaskID != request.TaskID || request.WorkOrder.Stage != core.StageImplement ||
		request.WorkOrder.ReasonCode != "merge-conflict" || request.Intervention.TaskID != request.TaskID ||
		request.Intervention.Action != core.InterventionRedirect || request.Intervention.ReasonCode != "merge-conflict" {
		return store.ConflictFixResult{}, fmt.Errorf("invalid conflict-fix command for task %s", request.TaskID)
	}
	var result store.ConflictFixResult
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		workspaceID := workspace(ctx)
		if err := lockTaskOperationTx(ctx, tx, workspaceID, request.TaskID); err != nil {
			return err
		}
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspaceID})
		if err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		rows, err := tx.Query(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 ORDER BY created_at,id", workspaceID, request.TaskID)
		if err != nil {
			return err
		}
		var orders []core.WorkOrder
		for rows.Next() {
			order, scanErr := scanWorkOrder(rows)
			if scanErr != nil {
				rows.Close()
				return scanErr
			}
			orders = append(orders, order)
			if order.Stage == core.StageImplement && order.ReasonCode == "merge-conflict" && core.WorkOrderActiveForConflictDispatch(order) {
				result.WorkOrder = order
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if result.WorkOrder.ID != "" {
			return nil
		}
		eventRows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(request.TaskID), WorkspaceID: workspaceID})
		if err != nil {
			return err
		}
		events := make([]core.Event, len(eventRows))
		for i := range eventRows {
			events[i] = eventFromDB(eventRows[i])
		}
		if store.InterruptedReviewRecoveryNeeded(taskFromDB(before), store.CurrentReviewOrders(orders, events), events) != nil {
			return store.ErrConflictReviewRecovery
		}
		state, transitionCommand, err := core.TransitionConflictDispatch(core.TaskState(before.State))
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		intervention := request.Intervention
		actor := store.ActorFromContext(ctx)
		if intervention.ActorID == "" {
			intervention.ActorID = actor.ID
		}
		if intervention.ActorRole == "" {
			intervention.ActorRole = actor.Role
		}
		if intervention.At.IsZero() {
			intervention.At = now
		}
		if _, err = q.InsertIntervention(ctx, interventionInsertParams(intervention)); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, Kind: "intervention.redirect", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"reason_code": intervention.ReasonCode, "comment": intervention.Comment}), At: intervention.At}); err != nil {
			return err
		}
		if _, err = q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{ID: request.TaskID, WorkspaceID: workspaceID, ExpectedState: before.State, State: string(state), NextStage: string(core.StageImplement), RecoveryStage: "", GateKind: string(core.GateKindFor(state, transitionCommand))}); err != nil {
			return taskStateGuardError(ctx, q, request.TaskID, string(transitionCommand), err)
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": before.State, "to": state, "command": transitionCommand})}); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": before.NextStage, "next_stage": core.StageImplement, "recovery_stage": "", "state": state})}); err != nil {
			return err
		}
		if err = insertJob(ctx, q, request.Job); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "job.created", Payload: core.JSONPayload(request.Job)}); err != nil {
			return err
		}
		order := request.WorkOrder
		if order.CreatedAt.IsZero() {
			order.CreatedAt = now
		}
		if order.QueueEnteredAt.IsZero() {
			order.QueueEnteredAt = order.CreatedAt
		}
		if order.QueueDeadline.IsZero() {
			order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
		}
		order.State, order.Claimable = core.WorkOrderQueued, true
		var blocked bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM task_dependencies edge JOIN tasks dependency
			ON dependency.workspace_id=edge.workspace_id AND dependency.id=edge.depends_on_task_id
			WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
		)`, workspaceID, request.TaskID).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			order.QueueBlockedAt, order.Claimable = order.QueueEnteredAt, false
		}
		digest, persistErr := persistGovernanceSnapshot(ctx, tx, workspaceID, order.GovernanceSnapshot)
		if persistErr != nil {
			return persistErr
		}
		_, err = tx.Exec(ctx, `INSERT INTO work_orders (
			id, workspace_id, task_id, job_id, stage, state, claimant_id,
			session_id, client_token_hash, agent, model, worker_id, lease_expires_at,
			review_round, review_seat, required_model, required_harness, required_harness_config, execution_timeout, model_enforcement,
			reason_code, review_kind, review_scope, baseline_sha, head_sha,
			queue_entered_at, queue_deadline, queue_blocked_at, execution_started_at, execution_deadline,
			last_attempt_outcome, last_failure_message, last_failure_exit_status, last_failure_at,
			automatic_retry_count, next_retry_at, retry_suppressed,
			redispatch_count, progress, cost_usd, tokens_in, tokens_out,
			usage_reported, self_reported, created_at, updated_at, served_requirement_snapshot, governance_snapshot_digest
		) VALUES ($1,$2,$3,$4,$5,$6,'','','','','','',NULL,0,0,$7,$8,$9,$10,'',$11,'','',$12,'',$13,$14,$15,NULL,NULL,'','',NULL,NULL,0,NULL,false,0,'',0,0,0,false,false,$16,$16,$17,$18)`,
			order.ID, workspaceID, request.TaskID, request.Job.ID, order.Stage, order.State,
			order.RequiredModel, order.RequiredHarness, harnessSnapshotJSON(order.RequiredHarnessConfig), order.ExecutionTimeoutText,
			order.ReasonCode, order.BaselineSHA, order.QueueEnteredAt, order.QueueDeadline,
			nullableTimeValue(order.QueueBlockedAt), order.CreatedAt, servedRequirementSnapshotJSON(order.ServedRequirementSnapshot), digest)
		if err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(order)}); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "pipeline.awaiting_work_order", Payload: core.JSONPayload(map[string]any{"stage": core.StageImplement, "execution": "mcp", "reason_code": "merge-conflict"})}); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "merge.conflict_fix_dispatched", Payload: core.JSONPayload(map[string]any{"workspace": workspaceID, "task_id": request.TaskID, "reason_code": "merge-conflict", "approved_head": request.ApprovedHead, "new_head": request.NewHead, "work_order_id": order.ID})}); err != nil {
			return err
		}
		if _, err = s.enqueueTaskTx(ctx, tx, request.TaskID, workspaceID); err != nil {
			return err
		}
		result = store.ConflictFixResult{WorkOrder: order, Created: true}
		return nil
	})
	return result, err
}

// SubmitImplementationCommand records the submitted implement order and
// completes the job named by the order in one transaction. A refused order
// update, missing job, or non-running job rolls back every write
// (component-work-orders).
func (s *Store) SubmitImplementationCommand(ctx context.Context, lease taskops.TaskLease, request store.ImplementationSubmission) (core.Job, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SubmitImplementationCommand")
	request, err := store.NormalizeImplementationSubmission(ctx, request)
	if err != nil {
		return core.Job{}, err
	}
	order := request.Order
	decisions, err := store.PrepareTaskDecisions(ctx, s, order.TaskID, request.Decisions)
	if err != nil {
		return core.Job{}, err
	}
	var lifecycleErr error
	var completed core.Job
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var storedTask, storedJob, storedStage string
		if err := tx.QueryRow(ctx, `SELECT task_id, job_id, stage FROM work_orders WHERE workspace_id=$1 AND id=$2`, workspace(ctx), order.ID).Scan(&storedTask, &storedJob, &storedStage); err != nil {
			return notFound(err, "work order %s", order.ID)
		}
		if storedTask != order.TaskID || storedJob != order.JobID || core.Stage(storedStage) != core.StageImplement {
			return fmt.Errorf("work order %s does not match its submission", order.ID)
		}
		// The order update takes the task lock first, matching claim and
		// release ordering; any later refusal rolls the update back.
		var err error
		var claimed core.WorkOrder
		if decisions != nil {
			if claimed, err = lockedUploadOrderTx(ctx, tx, order.TaskID, order.ID); err != nil {
				return err
			}
		}
		lifecycleErr, err = s.updateWorkOrderSubmissionTx(ctx, tx, q, lease, order, request.ReviewSeats, request.Governance, request.SubmissionNotes, core.WorkOrderCmdSubmitForReview)
		if err != nil || lifecycleErr != nil {
			return err
		}
		if err = s.recordSubmittedDecisionsTx(ctx, tx, q, order.TaskID, order.HeadSHA, decisions, claimed); err != nil {
			return err
		}
		var current core.JobState
		var jobTaskID string
		found := true
		if err = tx.QueryRow(ctx, `SELECT j.task_id, j.state
			FROM jobs j
			JOIN tasks t ON t.id=j.task_id
			WHERE t.workspace_id=$1 AND j.id=$2
			FOR UPDATE OF j`, workspace(ctx), order.JobID).Scan(&jobTaskID, &current); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			found = false
		}
		if err = store.ValidateSubmissionJob(order, core.Job{ID: order.JobID, TaskID: jobTaskID, State: current}, found); err != nil {
			return err
		}
		if len(request.FindingDispositions) > 0 {
			if err = recordFindingDispositionsTx(ctx, tx, workspace(ctx), order.TaskID, request.FindingDispositions); err != nil {
				return err
			}
		}
		if request.ResetSeatCoverage {
			if err = clearSeatApprovalCoverageTx(ctx, tx, workspace(ctx), order.TaskID); err != nil {
				return err
			}
		}
		jobs, err := q.ListJobs(ctx, db.ListJobsParams{TaskID: order.TaskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		for _, row := range jobs {
			if row.ID == order.JobID {
				completed = jobFromDB(row)
			}
		}
		if completed.ID == "" {
			return fmt.Errorf("work order %s job %s not found for task %s", order.ID, order.JobID, order.TaskID)
		}
		ended := request.EndedAt.UTC()
		if ended.IsZero() {
			ended = time.Now().UTC()
		}
		completed.State, completed.EndedAt = core.JobDone, ended
		if _, err = q.UpdateJob(ctx, jobUpdateParams(completed, workspace(ctx))); err != nil {
			return notFound(err, "job %s", completed.ID)
		}
		if request.DocumentationChecked {
			if request.DocumentationEvidence == nil {
				_, err = tx.Exec(ctx, `DELETE FROM documentation_gate_evidence WHERE workspace_id=$1 AND task_id=$2 AND head_sha=$3`, workspace(ctx), order.TaskID, order.HeadSHA)
			} else {
				_, err = tx.Exec(ctx, `INSERT INTO documentation_gate_evidence(workspace_id,task_id,head_sha,payload_json) VALUES($1,$2,$3,$4) ON CONFLICT(workspace_id,task_id,head_sha) DO UPDATE SET payload_json=EXCLUDED.payload_json`, workspace(ctx), order.TaskID, order.HeadSHA, core.JSONPayload(request.DocumentationEvidence))
			}
			if err != nil {
				return err
			}
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: completed.TaskID, JobID: completed.ID, Kind: "job.updated", Payload: core.JSONPayload(completed)}); err != nil {
			return err
		}
		// The head's risk order is created, and earlier heads' open risk
		// orders cancelled, in the act that completes the implement order
		// (component-submission-merge invariant 68).
		if request.HeadRisk != nil {
			_, err = applyHeadRiskOrderTx(ctx, tx, q, order.TaskID, *request.HeadRisk)
			if err != nil {
				return err
			}
		}
		if request.DisputeEscalation != nil {
			var taskState, fromStage string
			if err = tx.QueryRow(ctx, `SELECT state, next_stage FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), order.TaskID).Scan(&taskState, &fromStage); err != nil {
				return notFound(err, "task %s", order.TaskID)
			}
			nextState, transErr := core.TransitionTask(core.TaskState(taskState), core.TaskGateFindingDispute)
			if transErr != nil {
				return transErr
			}
			if _, err = q.UpdateTaskState(ctx, db.UpdateTaskStateParams{ID: order.TaskID, WorkspaceID: workspace(ctx), ExpectedState: taskState, State: string(nextState), GateKind: string(core.GateKindFor(nextState, core.TaskGateFindingDispute))}); err != nil {
				return taskStateGuardError(ctx, q, order.TaskID, string(core.TaskGateFindingDispute), err)
			}
			if _, err = tx.Exec(ctx, `UPDATE tasks SET next_stage='', recovery_stage=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), order.TaskID, string(core.StageImplement)); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{
				TaskID:  order.TaskID,
				JobID:   order.JobID,
				Kind:    store.FindingDisputeEscalatedEventKind,
				Payload: core.JSONPayload(map[string]any{"work_order_id": order.ID, "head_sha": request.DisputeEscalation.HeadSHA, "rationale": request.DisputeEscalation.Rationale, "review_round": request.DisputeEscalation.ReviewRound}),
			}); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{
				TaskID:  order.TaskID,
				JobID:   order.JobID,
				Kind:    "task.state_changed",
				Payload: core.JSONPayload(map[string]any{"from": taskState, "to": nextState, "command": core.TaskGateFindingDispute, "recovery_stage": core.StageImplement}),
			}); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{
				TaskID:  order.TaskID,
				JobID:   order.JobID,
				Kind:    "pipeline.transition_decided",
				Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": "", "recovery_stage": core.StageImplement, "state": nextState}),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return core.Job{}, err
	}
	if lifecycleErr != nil {
		return core.Job{}, lifecycleErr
	}
	return completed, nil
}

// HasFreshVerificationAttempt reports whether task has a succeeded verification
// attempt on headSHA under order's governing authority pins since the given time.
func (s *Store) HasFreshVerificationAttempt(ctx context.Context, task core.Task, order core.WorkOrder, headSHA string, since time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "HasFreshVerificationAttempt")
	var rows []store.VerificationRow
	err := s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		records, listErr := q.ListVerificationRecords(ctx, workspace(ctx), task.ID, store.VerificationTableSet{"verification_contexts", "verification_attempts"})
		if listErr != nil {
			return listErr
		}
		rows = verificationRows(records)
		return nil
	})
	if err != nil {
		return false, err
	}
	return store.HasFreshVerificationAttempt(task, order, headSHA, since, rows), nil
}

// ListCheckStatusEvents reads only the check-status event kinds of the
// requested tasks in one query (component-submission-merge, Check status).
func (s *Store) ListCheckStatusEvents(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCheckStatusEvents")
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($3::text[])
ORDER BY e.task_id, e.at, e.id`, workspace(ctx), taskIDs, store.CheckStatusEventKinds)
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		converted := eventFromDB(event)
		out[converted.TaskID] = append(out[converted.TaskID], converted)
	}
	return out, nil
}

// RecordCheckStatusDeadline records the deadline and its event in one
// transaction unless the head already holds one (req-review-gates-evidence
// AC-1.5). The guard is in the update, so a concurrent read never moves it.
func (s *Store) RecordCheckStatusDeadline(ctx context.Context, id, head string, deadline time.Time, event core.Event) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordCheckStatusDeadline")
	head = strings.TrimSpace(head)
	if head == "" {
		return false, store.ErrCheckStatusHeadRequired
	}
	recorded := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)}); err != nil {
			return notFound(err, "task %s", id)
		}
		tag, err := tx.Exec(ctx, `UPDATE tasks SET check_status_deadline=$1, check_status_deadline_head=$2, updated_at=now()
WHERE workspace_id=$3 AND id=$4 AND (check_status_deadline IS NULL OR check_status_deadline_head IS DISTINCT FROM $2)`, deadline.UTC(), head, workspace(ctx), id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		recorded = true
		event.TaskID = id
		return insertEvent(ctx, q, event)
	})
	if err != nil {
		return false, err
	}
	return recorded, nil
}

// ClearCheckStatusDeadline clears the deadline and keeps its head.
func (s *Store) ClearCheckStatusDeadline(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClearCheckStatusDeadline")
	cleared := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)}); err != nil {
			return notFound(err, "task %s", id)
		}
		tag, err := tx.Exec(ctx, `UPDATE tasks SET check_status_deadline=NULL, updated_at=now() WHERE workspace_id=$1 AND id=$2 AND check_status_deadline IS NOT NULL`, workspace(ctx), id)
		if err != nil {
			return err
		}
		cleared = tag.RowsAffected() != 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return cleared, nil
}

// EnqueueCheckStatusRetry enqueues the dispatch_task job of an approved task
// with the merge gate off (component-submission-merge invariant 60).
func (s *Store) EnqueueCheckStatusRetry(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "EnqueueCheckStatusRetry")
	inserted := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		task, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if core.TaskState(task.State) != core.TaskApproved || task.MergeApproval {
			return nil
		}
		inserted, err = s.enqueueTaskTx(ctx, tx, id, task.WorkspaceID)
		return err
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

func (s *Store) CompleteAdvisoryPolishSubmissionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA string, verifyStage bool) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CompleteAdvisoryPolishSubmissionCommand")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("advisory polish completion requires a valid taskops lease")
	}
	var updated core.Task
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		task := taskFromDB(before)
		fromState, fromStage := task.State, task.NextStage
		if verifyStage {
			state, transErr := core.TransitionTask(fromState, core.TaskStageAdvance)
			if transErr != nil {
				return transErr
			}
			if _, err = tx.Exec(ctx, `UPDATE tasks SET polish_pending=false, polish_fast_close_active=true, polish_fallback_delta=false, polish_head_sha=$1, reviewed_head_sha=$1, updated_at=now() WHERE id=$2 AND workspace_id=$3`, headSHA, taskID, workspace(ctx)); err != nil {
				return err
			}
			if _, err = q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{
				ID: taskID, WorkspaceID: workspace(ctx), ExpectedState: before.State,
				State: string(state), NextStage: string(core.StageVerify), RecoveryStage: "",
				GateKind: string(core.GateKindFor(state, core.TaskStageAdvance)),
			}); err != nil {
				return taskStateGuardError(ctx, q, taskID, string(core.TaskStageAdvance), err)
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": core.TaskStageAdvance})}); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": core.StageVerify, "recovery_stage": "", "state": state})}); err != nil {
				return err
			}
			if state == core.TaskQueued {
				if _, err = s.enqueueTaskTx(ctx, tx, taskID, workspace(ctx)); err != nil {
					return err
				}
			}
			after, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
			if err != nil {
				return err
			}
			updated = taskFromDB(after)
			return nil
		}
		var ratings []core.RiskRating
		if task.SetupContract.Risk.Enforcing() {
			if ratings, err = listRiskRatings(ctx, tx, taskID); err != nil {
				return err
			}
		}
		riskHold, err := riskAcceptanceHoldTx(ctx, tx, q, task, ratings)
		if err != nil {
			return err
		}
		command, next, recovery := store.AdvisoryPolishFastCloseTransition(task, riskHold)
		state, transErr := core.TransitionTask(fromState, command)
		if transErr != nil {
			return transErr
		}
		if command == core.TaskReviewAccept {
			if _, err = tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1, approved_head_sha=$1, approval_stale=false, polish_pending=false, polish_fast_close_active=false, polish_fallback_delta=false, polish_baseline_sha='', polish_head_sha='', polish_round=0, polish_cited_paths='[]', updated_at=now() WHERE id=$2 AND workspace_id=$3`, headSHA, taskID, workspace(ctx)); err != nil {
				return err
			}
		} else {
			if _, err = tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1, polish_pending=false, polish_fast_close_active=false, polish_fallback_delta=false, polish_baseline_sha='', polish_head_sha='', polish_round=0, polish_cited_paths='[]', updated_at=now() WHERE id=$2 AND workspace_id=$3`, headSHA, taskID, workspace(ctx)); err != nil {
				return err
			}
		}
		if _, err = q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{
			ID: taskID, WorkspaceID: workspace(ctx), ExpectedState: before.State,
			State: string(state), NextStage: string(next), RecoveryStage: string(recovery),
			GateKind: string(core.GateKindFor(state, command)),
		}); err != nil {
			return taskStateGuardError(ctx, q, taskID, string(command), err)
		}
		if err = insertEvent(ctx, q, store.AdvisoryPolishFastClosedEvent(task, jobID, task.PolishRound, task.PolishBaselineSHA, headSHA, false)); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": command})}); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": next, "recovery_stage": recovery, "state": state})}); err != nil {
			return err
		}
		if state == core.TaskQueued {
			if _, err = s.enqueueTaskTx(ctx, tx, taskID, workspace(ctx)); err != nil {
				return err
			}
		}
		after, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		updated = taskFromDB(after)
		return nil
	})
	return updated, err
}

func (s *Store) ClearAdvisoryPolishExemptionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA, reason string, nextStage core.Stage) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClearAdvisoryPolishExemptionCommand")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("advisory polish exemption clear requires a valid taskops lease")
	}
	var updated core.Task
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		task := taskFromDB(before)
		if nextStage != "" {
			fromState, fromStage := task.State, task.NextStage
			state, transErr := core.TransitionTask(fromState, core.TaskStageAdvance)
			if transErr != nil {
				return transErr
			}
			if _, err = q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{
				ID: taskID, WorkspaceID: workspace(ctx), ExpectedState: before.State,
				State: string(state), NextStage: string(nextStage), RecoveryStage: "",
				GateKind: string(core.GateKindFor(state, core.TaskStageAdvance)),
			}); err != nil {
				return taskStateGuardError(ctx, q, taskID, string(core.TaskStageAdvance), err)
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": core.TaskStageAdvance})}); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": nextStage, "recovery_stage": "", "state": state})}); err != nil {
				return err
			}
			if state == core.TaskQueued {
				if _, err = s.enqueueTaskTx(ctx, tx, taskID, workspace(ctx)); err != nil {
					return err
				}
			}
		}
		if headSHA != "" {
			if _, err = tx.Exec(ctx, `UPDATE tasks SET polish_pending=false, polish_fast_close_active=false, polish_fallback_delta=true, polish_head_sha=$1, updated_at=now() WHERE id=$2 AND workspace_id=$3`, headSHA, taskID, workspace(ctx)); err != nil {
				return err
			}
		} else {
			if _, err = tx.Exec(ctx, `UPDATE tasks SET polish_pending=false, polish_fast_close_active=false, polish_fallback_delta=true, updated_at=now() WHERE id=$1 AND workspace_id=$2`, taskID, workspace(ctx)); err != nil {
				return err
			}
		}
		if reason != "" {
			if err = insertEvent(ctx, q, store.AdvisoryPolishExemptionClearedEvent(task, jobID, task.PolishRound, task.PolishBaselineSHA, headSHA, reason)); err != nil {
				return err
			}
		}
		after, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		updated = taskFromDB(after)
		return nil
	})
	return updated, err
}
