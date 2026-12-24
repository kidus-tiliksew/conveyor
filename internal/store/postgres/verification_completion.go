package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

func (s *Store) completeVerificationTx(ctx context.Context, tx pgx.Tx, q *db.Queries, c store.VerificationCommand, order core.WorkOrder, rows []store.VerificationRow) error {
	task, err := q.GetTask(ctx, db.GetTaskParams{ID: order.TaskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return err
	}
	job, err := q.GetJob(ctx, db.GetJobParams{ID: order.JobID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return err
	}
	history, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(order.TaskID), WorkspaceID: workspace(ctx)})
	if err != nil {
		return err
	}
	events := make([]core.Event, len(history))
	for i, e := range history {
		events[i] = eventFromDB(e)
	}
	decodedTask := taskFromDB(task)
	polishRiskHold := false
	if decodedTask.PolishFastCloseActive && c.Submission != nil && c.Submission.Outcome == "succeeded" && decodedTask.SetupContract.Risk.Enforcing() {
		ratings, ratingsErr := listRiskRatings(ctx, tx, decodedTask.ID)
		if ratingsErr != nil {
			return ratingsErr
		}
		hold, holdErr := riskAcceptanceHoldTx(ctx, tx, q, decodedTask, ratings)
		if holdErr != nil {
			return holdErr
		}
		polishRiskHold = hold
	}
	v, err := store.PrepareVerificationCompletion(ctx, decodedTask, order, jobFromDB(job), rows, events, c, polishRiskHold, time.Now().UTC())
	if err != nil {
		return err
	}
	o := v.Order
	_, err = tx.Exec(ctx, `UPDATE work_orders SET last_failure_detail=$23,last_failure_category=$24,last_failure_exit_status=$25,last_failure_at=$26,next_retry_at=$27,queue_entered_at=$28,queue_deadline=$29,attempt_id=$17,agent=$18,model=$19,model_enforcement=$20,execution_started_at=$21,execution_deadline=$22,verification_context_id=$16,state=$1,claimant_id=$2,session_id=$3,client_token_hash=$4,worker_id=$5,lease_expires_at=$6,last_attempt_id=$7,last_attempt_outcome=$8,retry_suppressed=$9,retry_suppression_reason=$10,last_failure_message=$11,checkpoint=$12,operator_direction='',updated_at=$13 WHERE workspace_id=$14 AND id=$15`, o.State, o.ClaimantID, o.SessionID, o.ClientTokenHash, o.WorkerID, nullableTimeValue(o.LeaseExpiresAt), o.LastAttemptID, o.LastAttemptOutcome, o.RetrySuppressed, o.RetrySuppressionReason, o.LastFailureMessage, checkpointJSON(o.Checkpoint), o.UpdatedAt, workspace(ctx), o.ID, o.VerificationContextID, o.AttemptID, o.Agent, o.Model, o.ModelEnforcement, nullableTimeValue(o.ExecutionStartedAt), nullableTimeValue(o.ExecutionDeadline), o.LastFailureDetail, o.LastFailureCategory, o.LastFailureExitStatus, nullableTimeValue(o.LastFailureAt), nullableTimeValue(o.NextRetryAt), nullableTimeValue(o.QueueEnteredAt), nullableTimeValue(o.QueueDeadline))
	if err != nil {
		return err
	}
	if err = writeFailedPolishTx(ctx, tx, workspace(ctx), o); err != nil {
		return err
	}
	if o.State == core.WorkOrderQueued {
		// A checkpoint release re-enters the queue without execution pins
		// (req-worker AC-2.2).
		if _, err = tx.Exec(ctx, `UPDATE work_orders SET `+clearExecutionPinsSQL+` WHERE workspace_id=$1 AND id=$2`, workspace(ctx), o.ID); err != nil {
			return err
		}
	}
	if _, err = q.UpdateJob(ctx, jobUpdateParams(v.Job, workspace(ctx))); err != nil {
		return err
	}
	if _, err = q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{ID: v.Task.ID, WorkspaceID: workspace(ctx), ExpectedState: task.State, State: string(v.Task.State), NextStage: string(v.Task.NextStage), RecoveryStage: string(v.Task.RecoveryStage), GateKind: string(v.Task.GateKind)}); err != nil {
		return taskStateGuardError(ctx, q, v.Task.ID, string(core.WorkOrderCmdSubmitVerification), err)
	}
	if v.RefreshChanged {
		if _, err = tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1, approved_head_sha=$2, approval_stale=$3, refresh_baseline_sha=$4, refresh_head_sha=$5, refresh_review_scope=$6, updated_at=now() WHERE id=$7 AND workspace_id=$8`, v.Task.ReviewedHeadSHA, v.Task.ApprovedHeadSHA, v.Task.ApprovalStale, v.Task.RefreshBaselineSHA, v.Task.RefreshHeadSHA, v.Task.RefreshReviewScope, v.Task.ID, workspace(ctx)); err != nil {
			return err
		}
	}
	if v.PolishChanged {
		cited := v.Task.PolishCitedPaths
		if cited == nil {
			cited = []string{}
		}
		citedJSON, _ := json.Marshal(cited)
		if _, err = tx.Exec(ctx, `UPDATE tasks SET polish_pending=$1, polish_fast_close_active=$2, polish_fallback_delta=$3, polish_baseline_sha=$4, polish_head_sha=$5, polish_round=$6, polish_cited_paths=$7, updated_at=now() WHERE id=$8 AND workspace_id=$9`,
			v.Task.PolishPending, v.Task.PolishFastCloseActive, v.Task.PolishFallbackDelta, v.Task.PolishBaselineSHA, v.Task.PolishHeadSHA, v.Task.PolishRound, string(citedJSON), v.Task.ID, workspace(ctx)); err != nil {
			return err
		}
	}
	if v.Intervention != nil {
		if _, err = q.InsertIntervention(ctx, interventionInsertParams(*v.Intervention)); err != nil {
			return err
		}
	}
	for _, e := range v.Events {
		if err = insertEvent(ctx, q, e); err != nil {
			return err
		}
	}
	if v.Task.State == core.TaskQueued && !v.Order.RetrySuppressed {
		_, err = s.enqueueTaskTx(ctx, tx, v.Task.ID, workspace(ctx))
	}
	return err
}
