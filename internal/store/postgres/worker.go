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

type workOrderRowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func cancelledSessionMatches(ctx context.Context, q workOrderRowQuerier, workspaceID, taskID, jobID, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	var matches bool
	err := q.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM events e
		JOIN tasks t ON t.id=e.task_id
		WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.job_id=$3
		  AND e.kind='work_order.cancelled' AND e.payload_json->>'session_id'=$4
	)`, workspaceID, taskID, jobID, sessionID).Scan(&matches)
	return matches, err
}

func (s *Store) RenewWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, lease time.Duration) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RenewWorkerClaimCommand")
	// The renewal and its lease_renewed event are separate statements, so the
	// event actor (the worker, or the caller for a run claim) is checked before
	// the lease changes (component-persistence, Actor context).
	if _, err := store.RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	// Refusals and the renewal itself read and return the order without its
	// authority snapshots: the single update writes only the lease and update
	// times, so the stored snapshots stay in place while no snapshot leaves the
	// database. The acknowledgement of a submitted or completed order returns
	// the order with its pin's digest and without either snapshot.
	current, err := s.GetWorkOrderWithoutSnapshots(ctx, workOrderID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if !taskLease.ValidForCommand(current.TaskID, string(core.WorkOrderCmdRenew)) {
		return core.WorkOrder{}, fmt.Errorf("work-order renewal requires a valid taskops lease")
	}
	now := time.Now().UTC()
	expires := now.Add(lease)
	// A Companion caller never renews an order that stores no Companion
	// attribution, so it never takes the companion_id IS NULL path below; a
	// Companion claim is judged against its caller in the locked path
	// (component-mcp-protocol v48 invariant 8).
	if store.ActorFromContext(ctx).Role == core.ActorCompanion && current.CompanionID == "" {
		return core.WorkOrder{}, store.ErrWorkOrderClaimUnauthorized
	}
	// A bound Companion renewal never reaches the personal UPDATE, even when
	// its first read found a terminal row: that row goes straight to the
	// acknowledgement below (component-mcp-protocol v48 invariant 8).
	_, bound := store.ClaimBindingFromContext(ctx)
	boundCompanion := bound && store.ActorFromContext(ctx).Role == core.ActorCompanion
	var order core.WorkOrder
	if boundCompanion && current.State != core.WorkOrderClaimed {
		err = pgx.ErrNoRows
	} else if current.CompanionID != "" && current.State == core.WorkOrderClaimed {
		// A Companion claim's lease is extended only after the stored claim
		// attribution is admitted again in the same transaction
		// (component-companions invariants 2 and 3). A submitted or completed
		// order takes the ordinary path, whose terminal acknowledgement below
		// needs no live eligibility.
		order, err = s.renewCompanionClaimTx(ctx, current, claim, lease)
		for attempt := 0; errors.Is(err, errCompanionOwnerMoved) && attempt < 2; attempt++ {
			// A reclaim moved the order to another owner snapshot between
			// the read and the owner locks: lock the new owner's rows.
			if current, err = s.GetWorkOrderWithoutSnapshots(ctx, workOrderID); err != nil {
				break
			}
			order, err = s.renewCompanionClaimTx(ctx, current, claim, lease)
		}
		if errors.Is(err, errCompanionOwnerMoved) {
			err = store.ErrRetryable
		}
	} else {
		row := s.boundary.QueryRow(ctx, `UPDATE work_orders SET lease_expires_at=CASE WHEN execution_deadline IS NULL THEN $1 ELSE LEAST($1,execution_deadline) END,updated_at=$2 WHERE workspace_id=$3 AND id=$4 AND worker_id=$5 AND claimant_id=$6 AND session_id=$7 AND state='claimed' AND lease_expires_at>$2 AND (execution_deadline IS NULL OR execution_deadline>$2) AND companion_id IS NULL RETURNING `+activityWorkOrderColumns, expires, now, workspace(ctx), workOrderID, claim.WorkerID, claim.ClaimantID, claim.SessionID)
		order, err = scanWorkOrder(row)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		current, getErr := s.GetWorkOrderWithoutSnapshots(ctx, workOrderID)
		if getErr == nil && current.State == core.WorkOrderCancelled {
			matches, matchErr := cancelledSessionMatches(ctx, s.boundary, workspace(ctx), current.TaskID, current.JobID, claim.SessionID)
			if matchErr != nil {
				return core.WorkOrder{}, matchErr
			}
			if (current.LastAttemptID != "" && current.LastAttemptID == claim.SessionID) || matches ||
				(current.WorkerID == claim.WorkerID && current.ClaimantID == claim.ClaimantID && current.SessionID == claim.SessionID) {
				return core.WorkOrder{}, store.OrderCancelledRefusal(store.OpRenew, current, store.ErrWorkOrderCancelled)
			}
		}
		if getErr == nil && current.WorkerID == claim.WorkerID && current.ClaimantID == claim.ClaimantID && current.SessionID == claim.SessionID && (current.State == core.WorkOrderSubmitted || current.State == core.WorkOrderCompleted) {
			if refusal := store.ClaimCommandRefusal(ctx, current); refusal != nil {
				return core.WorkOrder{}, refusal
			}
			if bound {
				return s.boundRenewalAcknowledgement(ctx, workOrderID, claim)
			}
			return s.renewalAcknowledgement(ctx, workOrderID)
		}
		if getErr == nil && current.State == core.WorkOrderQueued && current.WorkerID == "" && current.ClaimantID == "" && current.SessionID == "" &&
			(current.LastFailureMessage == core.WorkOrderReleaseReasonOperatorCheckpointReached ||
				current.LastFailureMessage == core.WorkOrderReleaseReasonPlanRevisionRequested) && current.LastAttemptID != "" {
			var releasedByClaim bool
			if matchErr := s.boundary.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM events WHERE workspace_id=$1 AND task_id=$2 AND job_id=$3
				AND kind='work_order.claimed' AND payload_json->>'id'=$4
				AND payload_json->>'attempt_id'=$5 AND (
					($6<>'' AND payload_json->>'worker_id'=$6) OR
					($6='' AND $7 LIKE 'run:%' AND length($7)>4 AND NOT (payload_json ? 'worker_id'))
				)
				AND payload_json->>'claimed_by'=$7 AND payload_json->>'session_id'=$8
			)`, workspace(ctx), current.TaskID, current.JobID, current.ID, current.LastAttemptID,
				claim.WorkerID, claim.ClaimantID, claim.SessionID).Scan(&releasedByClaim); matchErr != nil {
				return core.WorkOrder{}, matchErr
			}
			if releasedByClaim {
				return core.WorkOrder{}, store.ReleasedAtCheckpointRefusal(store.OpRenew, current, store.ErrWorkOrderReleasedAtCheckpoint)
			}
		}
		var preempted bool
		if preemptErr := s.boundary.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM work_order_preemptions
			WHERE workspace_id=$1 AND work_order_id=$2 AND revoked_worker_id=$3 AND revoked_session_id=$4
		)`, workspace(ctx), workOrderID, claim.WorkerID, claim.SessionID).Scan(&preempted); preemptErr != nil {
			return core.WorkOrder{}, preemptErr
		}
		if preempted {
			return core.WorkOrder{}, store.ClaimPreemptedRefusal(store.OpRenew, current, store.ErrWorkOrderPreempted)
		}
		// The renewal judges the row its last read returned; a failed read
		// keeps the generic answer (DEC-105(1)).
		loss := store.ClaimLoss{Op: store.OpRenew, OrderID: workOrderID, SessionID: claim.SessionID, ClaimantID: claim.ClaimantID, WorkerID: claim.WorkerID, Now: now}
		if getErr == nil {
			loss.Order = &current
		}
		// The holder read can see a newer state than the row read. That only
		// selects between two refusals, and nothing is written.
		return core.WorkOrder{}, store.RenewalClaimRefusal(loss, func() (bool, error) {
			return otherWorkOrderHoldsSession(ctx, s.boundary, workspace(ctx), workOrderID, claim.SessionID, now)
		})
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	// The lease event is a separate write: a bound renewal passes its binding,
	// and a claim refusal there is not dropped.
	if eventErr := s.AppendEvent(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.lease_renewed", Payload: core.JSONPayload(map[string]any{"attempt_id": order.AttemptID, "lease_expires_at": order.LeaseExpiresAt})}); errors.Is(eventErr, store.ErrWorkOrderClaimUnauthorized) {
		return core.WorkOrder{}, eventErr
	}
	return order, nil
}

// renewalAcknowledgement returns the order of an unbound renewal's submitted
// or completed acknowledgement with its assignee, and no snapshot.
func (s *Store) renewalAcknowledgement(ctx context.Context, workOrderID string) (core.WorkOrder, error) {
	order, err := scanWorkOrder(s.boundary.QueryRow(ctx, "SELECT "+clockWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2", workspace(ctx), workOrderID))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", workOrderID)
	}
	items := []core.WorkOrder{store.ProjectWorkOrderAt(order, time.Now().UTC())}
	if err = s.hydrateWorkOrderAssignees(ctx, items); err != nil {
		return core.WorkOrder{}, err
	}
	return items[0], nil
}

// boundRenewalAcknowledgement returns the order of a bound renewal's submitted
// or completed acknowledgement only after judging that row itself. Every read
// runs on the transaction's own connection, so the acknowledgement never waits
// for a second pool connection: it locks the row FOR UPDATE, reading only what
// the check needs, then reads the answer without either snapshot and its
// assignee in the same transaction, and checks the returned row again before
// it answers.
func (s *Store) boundRenewalAcknowledgement(ctx context.Context, workOrderID string, claim core.WorkOrderClaimIdentity) (core.WorkOrder, error) {
	check := func(order core.WorkOrder) error {
		if order.WorkerID != claim.WorkerID || order.ClaimantID != claim.ClaimantID || order.SessionID != claim.SessionID ||
			(order.State != core.WorkOrderSubmitted && order.State != core.WorkOrderCompleted) {
			return store.ErrWorkOrderClaimLost
		}
		return store.ClaimCommandRefusal(ctx, order)
	}
	var answer core.WorkOrder
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		locked, err := lockClaimRowTx(ctx, tx, workOrderID)
		if err != nil {
			return notFound(err, "work order %s", workOrderID)
		}
		if err = check(locked); err != nil {
			return err
		}
		answer, err = scanWorkOrder(tx.QueryRow(ctx, "SELECT "+clockWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2", workspace(ctx), workOrderID))
		if err != nil {
			return notFound(err, "work order %s", workOrderID)
		}
		items := []core.WorkOrder{store.ProjectWorkOrderAt(answer, time.Now().UTC())}
		if err = hydrateWorkOrderAssigneesWith(ctx, tx, items); err != nil {
			return err
		}
		answer = items[0]
		return check(answer)
	})
	if err != nil {
		return core.WorkOrder{}, err
	}
	return answer, nil
}

func (s *Store) ReleaseWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, release core.WorkOrderRelease) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReleaseWorkerClaimCommand")
	tx, err := s.begin(ctx)
	if err != nil {
		return core.WorkOrder{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	now := time.Now().UTC()
	current, err := scanWorkOrder(tx.QueryRow(ctx, `SELECT `+workOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), workOrderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.WorkOrder{}, store.ClaimLoss{Op: store.OpRelease, OrderID: workOrderID, SessionID: release.SessionID}.Refusal()
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	if !taskLease.ValidForCommand(current.TaskID, string(core.WorkOrderCmdRelease)) {
		return core.WorkOrder{}, fmt.Errorf("work-order release requires a valid taskops lease")
	}
	if current.Stage == core.StageReview {
		accepted, acceptedErr := reviewSeatAcceptedTx(ctx, tx, workspace(ctx), current.TaskID, current.ID)
		if acceptedErr != nil {
			return core.WorkOrder{}, acceptedErr
		}
		if accepted {
			return core.WorkOrder{}, store.ReviewVerdictRecordedRefusal(store.OpRelease, current, fmt.Errorf("accepted review seat %s is terminal", workOrderID))
		}
	}
	if current.State == core.WorkOrderCancelled {
		matches, matchErr := cancelledSessionMatches(ctx, tx, workspace(ctx), current.TaskID, current.JobID, release.SessionID)
		if matchErr != nil {
			return core.WorkOrder{}, matchErr
		}
		if (current.LastAttemptID != "" && current.LastAttemptID == release.SessionID) || matches ||
			(current.WorkerID == claim.WorkerID && current.SessionID == release.SessionID) {
			return core.WorkOrder{}, store.OrderCancelledRefusal(store.OpRelease, current, store.ErrWorkOrderCancelled)
		}
	}
	loss := store.ClaimLoss{Op: store.OpRelease, OrderID: workOrderID, Order: &current, SessionID: release.SessionID, ClaimantID: claim.ClaimantID, WorkerID: claim.WorkerID, Now: now}
	if current.SessionID == "" || current.SessionID != release.SessionID || current.State != core.WorkOrderClaimed {
		return core.WorkOrder{}, loss.Refusal()
	}
	if _, transitionErr := core.TransitionWorkOrder(current.State, core.WorkOrderCmdRelease); transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	if !current.ExecutionDeadline.IsZero() && !current.ExecutionDeadline.After(now) {
		if _, err = s.transitionWorkOrderTx(ctx, tx, current, core.WorkOrderCmdTimeout, "work_order.timed_out", now); err != nil {
			return core.WorkOrder{}, err
		}
		if err = tx.Commit(ctx); err != nil {
			return core.WorkOrder{}, err
		}
		return core.WorkOrder{}, loss.Refusal()
	}
	if !current.LeaseExpiresAt.After(now) {
		if _, err = s.expireWorkOrderClaimTx(ctx, tx, current, now); err != nil {
			return core.WorkOrder{}, err
		}
		if err = tx.Commit(ctx); err != nil {
			return core.WorkOrder{}, err
		}
		return core.WorkOrder{}, loss.Refusal()
	}
	if current.WorkerID != claim.WorkerID || current.ClaimantID != claim.ClaimantID {
		return core.WorkOrder{}, store.ErrWorkOrderClaimUnauthorized
	}
	// The caller is judged against the row locked FOR UPDATE above
	// (component-mcp-protocol v48 invariant 8).
	if err := store.ClaimCommandRefusal(ctx, current); err != nil {
		return core.WorkOrder{}, err
	}
	queueTimeout := current.QueueDeadline.Sub(current.QueueEnteredAt)
	if queueTimeout <= 0 {
		queueTimeout = config.DefaultWorkOrderQueueTimeout
	}
	retryCount := current.AutomaticRetryCount
	nextRetry := time.Time{}
	suppressed := true
	lastFailureMessage := current.LastFailureMessage
	lastFailureDetail := current.LastFailureDetail
	lastFailureExitStatus := current.LastFailureExitStatus
	lastFailureAt := current.LastFailureAt
	lastFailureCategory := current.LastFailureCategory
	suppressionReason := ""
	progressed := false
	if err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT kind='work_order.progress_reported' FROM events WHERE workspace_id=$1 AND task_id=$2 AND job_id=$3 AND kind IN ('work_order.claimed','work_order.progress_reported') ORDER BY at DESC, id DESC LIMIT 1), false)`, workspace(ctx), current.TaskID, current.JobID).Scan(&progressed); err != nil {
		return core.WorkOrder{}, err
	}
	previousTransientFailures := 0
	if current.LastFailureCategory == core.WorkOrderFailureTransientConnectivity {
		if err = tx.QueryRow(ctx, `SELECT COALESCE((payload_json->>'consecutive_transient_failures')::integer, 0) FROM events WHERE workspace_id=$1 AND task_id=$2 AND job_id=$3 AND kind IN ('work_order.child_failed','work_order.stalled') ORDER BY at DESC, id DESC LIMIT 1`, workspace(ctx), current.TaskID, current.JobID).Scan(&previousTransientFailures); errors.Is(err, pgx.ErrNoRows) {
			previousTransientFailures = 0
		} else if err != nil {
			return core.WorkOrder{}, err
		}
	}
	consecutiveTransientFailures := 0
	if core.WorkOrderOutcomeConsumesRetry(release.Outcome) {
		detail := strings.TrimSpace(release.FailureDetail)
		lastFailureMessage = strings.TrimSpace(release.Reason)
		lastFailureCategory = strings.TrimSpace(release.FailureCategory)
		lastFailureDetail = detail
		lastFailureExitStatus = release.ExitStatus
		lastFailureAt = now
		limit := release.AutomaticRetryLimit
		if limit <= 0 {
			limit = 3
		}
		transientConnectivity := lastFailureCategory == core.WorkOrderFailureTransientConnectivity
		consecutiveTransientFailures = core.ConsecutiveTransientFailureCount(lastFailureCategory, previousTransientFailures, progressed, current.LastAttemptOutcome == release.Outcome)
		identical := detail != "" && current.LastAttemptOutcome == release.Outcome && detail == current.LastFailureDetail && !transientConnectivity
		if retryCount < limit {
			retryCount++
			if identical {
				suppressionReason = core.IdenticalFailureSuppressionReason
			} else {
				delay := postgresRetryDelay(release, retryCount)
				if transientConnectivity {
					delay = core.TransientConnectivityRetryDelay(consecutiveTransientFailures)
				}
				nextRetry = now.Add(delay)
				suppressed = false
			}
		} else {
			suppressionReason = core.AttemptRetriesExhaustedReason
		}
		if transientConnectivity {
			lastFailureDetail = core.TransientConnectivityFailureDetail(detail, consecutiveTransientFailures, nextRetry)
		}
	} else {
		lastFailureCategory = ""
		lastFailureMessage = strings.TrimSpace(release.Reason)
		lastFailureDetail = strings.TrimSpace(release.FailureDetail)
		lastFailureExitStatus = nil
		lastFailureAt = now
	}
	attemptID := current.AttemptID
	release.Checkpoint = store.ReleasedCheckpoint(release.Checkpoint)
	order, err := scanWorkOrder(tx.QueryRow(ctx, `UPDATE work_orders SET state='queued',claimant_id='',session_id='',attempt_id='',last_attempt_id=$1,client_token_hash='',agent='',model='',worker_id='',lease_expires_at=NULL,model_enforcement='',execution_started_at=NULL,execution_deadline=NULL,`+clearExecutionPinsSQL+`,last_attempt_outcome=$2,last_failure_category=$3,last_failure_message=$4,last_failure_detail=$5,last_failure_exit_status=$6,last_failure_at=$7,automatic_retry_count=$8,next_retry_at=$9,retry_suppressed=$10,retry_suppression_reason=$11,queue_entered_at=$12,queue_deadline=$13,operator_direction='',checkpoint=$14,updated_at=$12 WHERE workspace_id=$15 AND id=$16 AND worker_id=$17 AND claimant_id=$18 AND session_id=$19 AND state='claimed' RETURNING `+workOrderColumns,
		attemptID, release.Outcome, lastFailureCategory, lastFailureMessage, lastFailureDetail, lastFailureExitStatus, nullableTimeValue(lastFailureAt), retryCount, nullableTimeValue(nextRetry), suppressed, suppressionReason, now, now.Add(queueTimeout), checkpointJSON(release.Checkpoint), workspace(ctx), workOrderID, claim.WorkerID, claim.ClaimantID, release.SessionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.WorkOrder{}, store.ErrWorkOrderClaimLost
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=$1 WHERE id=$2`, now, order.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, order.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	q := s.queries.WithTx(tx)
	eventCtx := ctx
	kind := "work_order.released"
	if core.WorkOrderOutcomeConsumesRetry(release.Outcome) {
		kind = "work_order.child_failed"
		if release.Outcome == core.WorkOrderOutcomeStalled {
			kind = "work_order.stalled"
		}
	}
	payload := map[string]any{"attempt_id": attemptID, "session_id": release.SessionID, "reason": release.Reason, "release_cause": release.Cause, "detail": order.LastFailureDetail, "outcome": release.Outcome, "failure_category": order.LastFailureCategory, "consecutive_transient_failures": consecutiveTransientFailures, "exit_status": release.ExitStatus, "automatic_retry_count": order.AutomaticRetryCount, "next_retry_at": order.NextRetryAt, "retry_suppressed": order.RetrySuppressed, "suppression_reason": order.RetrySuppressionReason}
	if release.Checkpoint != nil {
		payload["checkpoint"] = release.Checkpoint
	}
	if err = insertEvent(eventCtx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: kind, Payload: core.JSONPayload(payload), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	order.Claimable = order.ClaimableAt(now)
	return order, nil
}

func (s *Store) RequestPlanRevisionCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, rationale string) (store.PlanRevisionRequestResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RequestPlanRevisionCommand")
	rationale = strings.TrimSpace(rationale)
	if rationale == "" {
		return store.PlanRevisionRequestResult{}, fmt.Errorf("rationale is required")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var taskID string
	if err = tx.QueryRow(ctx, `SELECT task_id FROM work_orders WHERE workspace_id=$1 AND id=$2`, workspace(ctx), workOrderID).Scan(&taskID); errors.Is(err, pgx.ErrNoRows) {
		return store.PlanRevisionRequestResult{}, store.ErrWorkOrderClaimLost
	} else if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if !taskLease.ValidForCommand(taskID, string(core.WorkOrderCmdRequestPlanRevision)) {
		return store.PlanRevisionRequestResult{}, fmt.Errorf("plan revision request requires a valid taskops lease")
	}
	key := "conveyor:task-operation:" + workspace(ctx) + ":" + taskID
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	now := time.Now().UTC()
	current, err := scanWorkOrder(tx.QueryRow(ctx, `SELECT `+workOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), workOrderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.PlanRevisionRequestResult{}, store.ErrWorkOrderClaimLost
	}
	if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if current.SessionID == "" || current.SessionID != claim.SessionID || current.State != core.WorkOrderClaimed ||
		!current.LeaseExpiresAt.After(now) || (!current.ExecutionDeadline.IsZero() && !current.ExecutionDeadline.After(now)) {
		return store.PlanRevisionRequestResult{}, store.ErrWorkOrderClaimLost
	}
	if current.WorkerID != claim.WorkerID || current.ClaimantID != claim.ClaimantID {
		return store.PlanRevisionRequestResult{}, store.ErrWorkOrderClaimUnauthorized
	}
	// The caller is judged against the locked row (component-mcp-protocol
	// v48 invariant 8).
	if err := store.ClaimCommandRefusal(ctx, current); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if current.Stage != core.StageImplement {
		return store.PlanRevisionRequestResult{}, fmt.Errorf("request_plan_revision requires an implement-stage work order")
	}
	q := s.queries.WithTx(tx)
	taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: current.TaskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return store.PlanRevisionRequestResult{}, notFound(err, "task %s", current.TaskID)
	}
	// Planning completed contests the approved plan; no plan required asks
	// for planning and contests no version (component-work-orders invariant
	// 57; req-task-plan-state AC-3.3).
	if err = store.PlanRevisionRequestable(core.PlanState(taskRow.PlanState)); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	planTaskID, planVersion := current.TaskID, 0
	if core.PlanState(taskRow.PlanState) == core.PlanCompleted {
		err = tx.QueryRow(ctx, `SELECT s.version FROM task_specs s JOIN tasks t ON t.id=s.task_id WHERE s.task_id=$1 AND t.workspace_id=$2 AND s.approved ORDER BY s.version DESC LIMIT 1`, planTaskID, workspace(ctx)).Scan(&planVersion)
		if errors.Is(err, pgx.ErrNoRows) && taskRow.ParentTaskID.Valid && taskRow.OriginSpecVersion > 0 {
			planTaskID = taskRow.ParentTaskID.String
			err = tx.QueryRow(ctx, `SELECT s.version FROM task_specs s JOIN tasks t ON t.id=s.task_id WHERE s.task_id=$1 AND s.version=$2 AND t.workspace_id=$3 AND s.approved`, planTaskID, taskRow.OriginSpecVersion, workspace(ctx)).Scan(&planVersion)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return store.PlanRevisionRequestResult{}, store.ErrPlanRevisionNoApprovedPlan
		}
		if err != nil {
			return store.PlanRevisionRequestResult{}, err
		}
	}
	nextOrder, err := core.TransitionWorkOrder(current.State, core.WorkOrderCmdRequestPlanRevision)
	if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	nextTask, err := core.TransitionTask(core.TaskState(taskRow.State), core.TaskGatePlanRevision)
	if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	queueTimeout := current.QueueDeadline.Sub(current.QueueEnteredAt)
	if queueTimeout <= 0 {
		queueTimeout = config.DefaultWorkOrderQueueTimeout
	}
	attemptID := current.AttemptID
	order, err := scanWorkOrder(tx.QueryRow(ctx, `UPDATE work_orders SET state=$1,claimant_id='',session_id='',attempt_id='',last_attempt_id=$2,client_token_hash='',agent='',model='',worker_id='',lease_expires_at=NULL,model_enforcement='',execution_started_at=NULL,execution_deadline=NULL,`+clearExecutionPinsSQL+`,last_attempt_outcome=$3,last_failure_category='',last_failure_message=$4,last_failure_detail='',last_failure_exit_status=NULL,last_failure_at=$5,next_retry_at=NULL,retry_suppressed=true,retry_suppression_reason='',queue_entered_at=$5,queue_deadline=$6,operator_direction='',updated_at=$5 WHERE workspace_id=$7 AND id=$8 AND worker_id=$9 AND claimant_id=$10 AND session_id=$11 AND state='claimed' RETURNING `+workOrderColumns,
		nextOrder, attemptID, core.WorkOrderOutcomeReleased, core.WorkOrderReleaseReasonPlanRevisionRequested, now, now.Add(queueTimeout), workspace(ctx), workOrderID, claim.WorkerID, claim.ClaimantID, claim.SessionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.PlanRevisionRequestResult{}, store.ErrWorkOrderClaimLost
	}
	if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=$1 WHERE id=$2`, now, order.JobID); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, order.TaskID); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	updatedTask, err := q.UpdateTaskState(ctx, db.UpdateTaskStateParams{ID: current.TaskID, WorkspaceID: workspace(ctx), ExpectedState: taskRow.State, State: string(nextTask), GateKind: string(core.GateKindFor(nextTask, core.TaskGatePlanRevision))})
	if err != nil {
		return store.PlanRevisionRequestResult{}, taskStateGuardError(ctx, q, current.TaskID, string(core.TaskGatePlanRevision), err)
	}
	eventCtx := ctx
	if err = insertEvent(eventCtx, q, core.Event{TaskID: current.TaskID, JobID: current.JobID, Kind: "work_order.plan_revision_requested", Payload: store.PlanRevisionRequestedPayload(current.ID, attemptID, claim.SessionID, rationale, planVersion), At: now}); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if err = insertEvent(eventCtx, q, core.Event{TaskID: current.TaskID, JobID: current.JobID, Kind: "work_order.released", Payload: core.JSONPayload(map[string]any{"attempt_id": attemptID, "session_id": claim.SessionID, "reason": core.WorkOrderReleaseReasonPlanRevisionRequested, "release_cause": core.WorkOrderReleaseCauseOperatorAction, "outcome": core.WorkOrderOutcomeReleased, "automatic_retry_count": order.AutomaticRetryCount, "retry_suppressed": true}), At: now}); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if err = insertEvent(eventCtx, q, core.Event{TaskID: current.TaskID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": taskRow.State, "to": nextTask, "command": core.TaskGatePlanRevision}), At: now}); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	order.Claimable = false
	return store.PlanRevisionRequestResult{WorkOrder: order, Task: taskFromDB(updatedTask), PlanVersion: planVersion, Rationale: rationale}, nil
}

func (s *Store) CancelPlanRevisionWorkOrderCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID, attemptID string) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CancelPlanRevisionWorkOrderCommand")
	tx, err := s.begin(ctx)
	if err != nil {
		return core.WorkOrder{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var taskID string
	if err = tx.QueryRow(ctx, `SELECT task_id FROM work_orders WHERE workspace_id=$1 AND id=$2`, workspace(ctx), workOrderID).Scan(&taskID); errors.Is(err, pgx.ErrNoRows) {
		return core.WorkOrder{}, fmt.Errorf("work order %s not found", workOrderID)
	} else if err != nil {
		return core.WorkOrder{}, err
	}
	if !taskLease.ValidForCommand(taskID, string(core.WorkOrderCmdCancel)) {
		return core.WorkOrder{}, fmt.Errorf("plan-revision cancellation requires a valid taskops lease")
	}
	key := "conveyor:task-operation:" + workspace(ctx) + ":" + taskID
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
		return core.WorkOrder{}, err
	}
	current, err := scanWorkOrder(tx.QueryRow(ctx, `SELECT `+workOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), workOrderID))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", workOrderID)
	}
	if current.Stage != core.StageImplement || current.LastAttemptID != attemptID || current.LastFailureMessage != core.WorkOrderReleaseReasonPlanRevisionRequested {
		return core.WorkOrder{}, fmt.Errorf("work order %s is not the contested plan-revision attempt", workOrderID)
	}
	if current.State == core.WorkOrderCancelled {
		if err = tx.Commit(ctx); err != nil {
			return core.WorkOrder{}, err
		}
		current.Claimable = false
		return current, nil
	}
	next, err := core.TransitionWorkOrder(current.State, core.WorkOrderCmdCancel)
	if err != nil {
		return core.WorkOrder{}, err
	}
	now := time.Now().UTC()
	order, err := scanWorkOrder(tx.QueryRow(ctx, `UPDATE work_orders SET state=$1,updated_at=$2 WHERE workspace_id=$3 AND id=$4 AND state=$5 RETURNING `+workOrderColumns,
		next, now, workspace(ctx), workOrderID, current.State))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.WorkOrder{}, fmt.Errorf("work order %s changed during plan-revision cancellation", workOrderID)
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='failed',ended_at=$1,updated_at=$1 WHERE id=$2 AND state<>'done'`, now, order.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	actor := store.ActorFromContext(ctx)
	q := s.queries.WithTx(tx)
	if err = insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.cancelled", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{
		"work_order_id": order.ID, "attempt_id": attemptID, "prior_state": current.State, "state": next,
		"command": core.WorkOrderCmdCancel, "reason": "plan revision approved",
	}), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	order.Claimable = false
	return order, nil
}

func postgresRetryDelay(release core.WorkOrderRelease, retry int) time.Duration {
	initial := release.InitialRetryDelay
	if initial <= 0 {
		initial = time.Second
	}
	maximum := release.MaximumRetryDelay
	if maximum < initial {
		maximum = initial
	}
	delay := initial
	for attempt := 1; attempt < retry && delay < maximum; attempt++ {
		delay *= 2
		if delay > maximum {
			delay = maximum
		}
	}
	return delay
}

// errCompanionOwnerMoved reports that the order's owner snapshot changed
// after the renewal locked the previous owner's rows.
var errCompanionOwnerMoved = errors.New("companion order owner changed before the renewal's owner locks")

// renewCompanionClaimTx renews a lease that a Companion claim holds. It
// locks the owner rows, then the work-order row, then the task row (release
// takes the order before the task), and judges the locked order: one that
// is no longer this claim's claimed order answers pgx.ErrNoRows, which the
// caller resolves as for any renewal, terminal acknowledgements included.
// The lease is computed after the locks, and a refused check changes
// nothing.
func (s *Store) renewCompanionClaimTx(ctx context.Context, current core.WorkOrder, claim core.WorkOrderClaimIdentity, lease time.Duration) (core.WorkOrder, error) {
	var order core.WorkOrder
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		var renewErr error
		order, renewErr = renewCompanionClaimInTx(ctx, tx, current, claim, lease)
		return renewErr
	})
	return order, err
}

// renewCompanionClaimInTx runs renewCompanionClaimTx's locks, reads, and
// lease update in the caller's transaction. Every read comes before the one
// lease update, and an error from any of them returns before it with no
// order.
func renewCompanionClaimInTx(ctx context.Context, tx pgx.Tx, current core.WorkOrder, claim core.WorkOrderClaimIdentity, lease time.Duration) (core.WorkOrder, error) {
	if err := lockCompanionOwnerRowsTx(ctx, tx, workspace(ctx), current.OwnerUserID); err != nil {
		return core.WorkOrder{}, err
	}
	// The task-operation lock before the order row: cancellation takes it
	// before the task and its orders, so renewal and cancellation
	// serialize on it instead of waiting on each other's rows. Release
	// keeps its order-then-task sequence below it.
	if err := lockTaskOperationTx(ctx, tx, workspace(ctx), current.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	locked, err := scanWorkOrder(tx.QueryRow(ctx, `SELECT `+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), current.ID))
	if err != nil {
		return core.WorkOrder{}, err
	}
	if locked.State != core.WorkOrderClaimed || locked.CompanionID == "" || locked.CompanionID != current.CompanionID || locked.SessionID != claim.SessionID {
		return core.WorkOrder{}, pgx.ErrNoRows
	}
	// The caller is judged against the locked row, not the earlier read, so
	// another connection of the same owner, or a person, never renews this
	// claim (component-mcp-protocol v48 invariant 8).
	if err := store.ClaimCommandRefusal(ctx, locked); err != nil {
		return core.WorkOrder{}, err
	}
	if locked.OwnerUserID != current.OwnerUserID {
		// The owner rows locked above are the snapshot's; the order now
		// names another owner, so this attempt locked the wrong rows. The
		// caller rereads the order and tries again.
		return core.WorkOrder{}, errCompanionOwnerMoved
	}
	// The first assignee check reads without a lock, so a task that already
	// belongs to someone else is refused before the task row is locked. The
	// full check decides, because another refusal, such as a revoked
	// connection, comes before the assignment.
	assigned, err := lockedTaskAssigneeIdentityTx(ctx, tx, workspace(ctx), locked.TaskID, "")
	if err != nil {
		return core.WorkOrder{}, err
	}
	if assigned != nil && assigned.CompanionID != locked.CompanionID {
		if err := companionClaimCheckTx(ctx, tx, store.CompanionRenewalSubject(workspace(ctx), locked, assigned)); err != nil {
			return core.WorkOrder{}, err
		}
	}
	// Both assignee columns are read again under the row lock, so a reassignment
	// to a member or to another connection that commits first refuses the
	// renewal (component-companions invariant 2).
	assignee, err := lockedTaskAssigneeIdentityTx(ctx, tx, workspace(ctx), locked.TaskID, "FOR SHARE")
	if err != nil {
		return core.WorkOrder{}, err
	}
	if err := companionClaimCheckTx(ctx, tx, store.CompanionRenewalSubject(workspace(ctx), locked, assignee)); err != nil {
		return core.WorkOrder{}, err
	}
	// The locks can wait, so the lease and its expiry test use the time
	// they finished; the deadline cap stays in the update.
	now := time.Now().UTC()
	expires := now.Add(lease)
	row := tx.QueryRow(ctx, `UPDATE work_orders SET lease_expires_at=CASE WHEN execution_deadline IS NULL THEN $1 ELSE LEAST($1,execution_deadline) END,updated_at=$2 WHERE workspace_id=$3 AND id=$4 AND worker_id=$5 AND claimant_id=$6 AND session_id=$7 AND state='claimed' AND lease_expires_at>$2 AND (execution_deadline IS NULL OR execution_deadline>$2) AND companion_id=$8 RETURNING `+activityWorkOrderColumns, expires, now, workspace(ctx), current.ID, claim.WorkerID, claim.ClaimantID, claim.SessionID, current.CompanionID)
	order, err := scanWorkOrder(row)
	if err != nil {
		return core.WorkOrder{}, err
	}
	return order, nil
}
