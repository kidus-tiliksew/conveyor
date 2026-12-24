package store

import (
	"context"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// req-verification-kits REQ-4/REQ-7; component-verification-service and component-task-lifecycle.

type VerificationCompletion struct {
	Task         core.Task
	Order        core.WorkOrder
	Job          core.Job
	Events       []core.Event
	Intervention *core.Intervention
	// RefreshChanged is true when Task holds new approval or refresh fields.
	// The backend then writes them in the same transaction as the rest.
	RefreshChanged bool
	// PolishChanged is true when Task holds updated advisory-polish fields.
	PolishChanged bool
	// PolishRiskHold is the transaction-time RiskAcceptanceHold result when
	// completing verification for an active advisory-polish fast-close.
	PolishRiskHold bool
}

// refreshExemptionVerified reports whether a succeeded verification rebinds a
// stale approval to the verified head with no review round. It does so only for
// the exact head whose clean rebase the refresh recorded. A missing, moved, or
// replaced refresh head never qualifies (req-review-gates-evidence AC-4.4).
func refreshExemptionVerified(task core.Task, order core.WorkOrder) bool {
	return task.ApprovalStale && task.RefreshReviewScope == config.RefreshReviewNone &&
		task.RefreshHeadSHA != "" && order.HeadSHA == task.RefreshHeadSHA
}

// PrepareVerificationCompletion returns the entire lifecycle write set. Backend
// adapters commit it together with the sealed context, under the same lock.
func PrepareVerificationCompletion(ctx context.Context, task core.Task, order core.WorkOrder, job core.Job, rows []VerificationRow, events []core.Event, c VerificationCommand, polishRiskHold bool, now time.Time) (VerificationCompletion, error) {
	var out VerificationCompletion
	if c.Submission == nil || !task.SetupContract.VerifyStage || order.Stage != core.StageVerify || order.HeadSHA == "" || order.HeadSHA != core.VerifyStageHead(task) || task.NextStage != core.StageVerify || task.ID != order.TaskID || job.ID != order.JobID || job.TaskID != task.ID {
		return out, ErrVerificationState
	}
	row, ok := verificationFind(rows, "verification_contexts", c.ContextID)
	if !ok {
		return out, ErrVerificationAccess
	}
	vc := verificationDecode[VerificationContext](row)
	if err := VerifyVerificationAuthority(VerificationCommand{Kind: VerificationCreateContext, Context: &vc}, VerificationAuthoritySnapshot{Task: task}, order); err != nil {
		return out, err
	}
	for _, other := range rows {
		if other.Table != "verification_contexts" || other.TaskID != task.ID {
			continue
		}
		newer := verificationDecode[VerificationContext](other)
		if newer.CreatedAt.After(vc.CreatedAt) {
			return out, ErrVerificationState
		}
	}
	actor := ActorFromContext(ctx)
	originalAttempt, originalSession := order.AttemptID, order.SessionID
	from := task.State
	if from == core.TaskQueued {
		state, err := core.TransitionTask(from, core.TaskOrderClaim)
		if err != nil {
			return out, err
		}
		out.Events = append(out.Events, core.Event{TaskID: task.ID, JobID: job.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": from, "to": state, "command": core.TaskOrderClaim})})
		from, task.State = state, state
	}
	command := core.TaskStageAdvance
	next, recovery := core.StageReview, core.Stage("")
	orderCommand := core.WorkOrderCmdSubmitVerification
	jobCommand := "job.complete"
	switch c.Submission.Outcome {
	case "feedback":
		count, window := 1, 1
		for _, e := range events {
			if e.Kind == "pipeline.bounced" {
				count++
				window++
			}
			if e.ActorRole == core.ActorUser && len(e.Kind) > 13 && e.Kind[:13] == "intervention." {
				window = 1
			}
		}
		delivered := c.Submission.Feedback
		if c.SealedFeedback != nil && c.SealedFeedback.Text != "" {
			// component-verification-service: feedback, findings, and declaration diagnostics.
			delivered = c.SealedFeedback.Text
		}
		if opensFailedPolishReview(task, order) {
			// The reviewers judge the commit with its failure, and the end of
			// their round counts the one bounce, so nothing here records one.
			// The order keeps the failed context apart from
			// verification_context_id, which only a success sets.
			order.FailedPolishContextID, order.FailedPolishFeedback = c.ContextID, delivered
			task.PolishPending = false
			task.PolishFastCloseActive = false
			task.PolishFallbackDelta = true
			out.PolishChanged = true
			out.Events = append(out.Events, AdvisoryPolishExemptionClearedEvent(task, job.ID, task.PolishRound, task.PolishBaselineSHA, order.HeadSHA, "verification_failed"))
			break
		}
		plan := PlanChangesRequested(ChangesRequestedInput{TaskID: task.ID, JobID: job.ID, ActorID: actor.ID, ActorRole: actor.Role, ReasonCode: "verification-failed", Feedback: delivered, Source: "verification", Count: count, Window: window, MaxBounces: task.SetupContract.MaxBounces, ReviewPolicy: FrozenReviewPolicySummaryFor(task.SetupContract), Requeue: core.TaskStageAdvance, EnforceLimit: true, At: now})
		command, next, recovery = plan.Command, plan.NextStage, plan.Recovery
		out.Events = append(out.Events, plan.Events...)
		out.Intervention = &plan.Intervention
		// A failed verification ends the clean-rebase exemption, so the next
		// submission gets a full review, also at this same head
		// (req-review-gates-evidence AC-4.4).
		if scope := ClearedRefreshExemption(task.RefreshReviewScope); task.ApprovalStale && scope != task.RefreshReviewScope {
			task.RefreshReviewScope, out.RefreshChanged = scope, true
		}
		if task.PolishFastCloseActive {
			baseline := task.PolishBaselineSHA
			round := task.PolishRound
			task.PolishPending = false
			task.PolishFastCloseActive = false
			task.PolishFallbackDelta = true
			out.PolishChanged = true
			cleared := AdvisoryPolishExemptionClearedEvent(task, job.ID, round, baseline, order.HeadSHA, "verification_failed")
			out.Events = append(out.Events, cleared)
		}
	case "operator_action_required":
		// Ordinary checkpoint release preserves the verify route and suppresses
		// redispatch until authenticated recovery; it does not create review.
		orderCommand, jobCommand = core.WorkOrderCmdRelease, "job.fail"
		next, recovery = core.StageVerify, ""
		order.LastAttemptID, order.LastAttemptOutcome = order.AttemptID, "released"
		order.LastFailureMessage = core.WorkOrderReleaseReasonOperatorCheckpointReached
		if c.SealedCheckpoint == nil {
			return out, ErrVerificationState
		}
		order.LastFailureDetail, order.LastFailureCategory, order.LastFailureExitStatus = c.Submission.Feedback, "", nil
		order.LastFailureAt, order.NextRetryAt = now, time.Time{}
		queueWindow := order.QueueDeadline.Sub(order.QueueEnteredAt)
		if queueWindow <= 0 {
			queueWindow = 24 * time.Hour
		}
		order.QueueEnteredAt, order.QueueDeadline = now, now.Add(queueWindow)
		order.RetrySuppressed, order.RetrySuppressionReason = true, "operator checkpoint reached"
		// component-verification-service: the context reference is resolvable but success-only
		// verification_context_id stays empty, so review admission is impossible.
		reference := &core.WorkOrderVerificationCheckpoint{ContextID: c.ContextID, HeadSHA: order.HeadSHA, Reason: c.SealedCheckpoint.Reason, RequiredAction: c.SealedCheckpoint.RequiredAction, Summary: c.SealedCheckpoint.Summary, Grounds: []core.WorkOrderVerificationCheckpointGround{}, OperationIDs: c.SealedCheckpoint.OperationIDs}
		for _, g := range c.SealedCheckpoint.Grounds {
			reference.Grounds = append(reference.Grounds, verificationGroundReference(g))
		}
		order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: c.SealedCheckpoint.Reason + "\nRequired operator action: " + c.SealedCheckpoint.RequiredAction, Verification: reference}
		clearActiveAttempt(&order)
		order.ClearExecutionPins()
	case "succeeded":
		order.VerificationContextID = c.ContextID
		if refreshExemptionVerified(task, order) && !CleanRebaseRecorded(task, events) {
			// A refresh stored before this proof existed holds the legacy none.
			// It gets the review it always got, at the scope its sealed context
			// binds: review acceptance refuses a round of any other scope.
			task.RefreshReviewScope, out.RefreshChanged = order.ReviewScope, true
		} else if refreshExemptionVerified(task, order) {
			// The edge is the one a refresh approval takes. The skip event is
			// the evidence that the approving round's reviews carry to this
			// head; no review is invented.
			command, next = core.TaskReviewAccept, core.Stage("")
			skipped := RefreshSkippedEvent(task.Workspace, task.ID, RefreshReasonCleanRebase, task.RefreshBaselineSHA, order.HeadSHA)
			skipped.JobID = job.ID
			out.Events = append(out.Events, skipped)
			task.ReviewedHeadSHA, task.ApprovedHeadSHA, task.ApprovalStale = order.HeadSHA, order.HeadSHA, false
			task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = "", "", ""
			out.RefreshChanged = true
		} else if task.PolishFastCloseActive && task.PolishHeadSHA != "" && order.HeadSHA == task.PolishHeadSHA {
			baseline := task.PolishBaselineSHA
			round := task.PolishRound
			if !task.SetupContract.AdvisoryPolishSkipReview {
				task.PolishPending = false
				task.PolishFastCloseActive = false
				task.PolishFallbackDelta = true
				out.PolishChanged = true
				out.Events = append(out.Events, AdvisoryPolishExemptionClearedEvent(task, job.ID, round, baseline, order.HeadSHA, "advisory_polish_disabled"))
			} else {
				command, next, recovery = AdvisoryPolishFastCloseTransition(task, polishRiskHold)
				closed := AdvisoryPolishFastClosedEvent(task, job.ID, round, baseline, order.HeadSHA, true)
				out.Events = append(out.Events, closed)
				task.ReviewedHeadSHA = order.HeadSHA
				if command == core.TaskReviewAccept {
					task.ApprovedHeadSHA, task.ApprovalStale = order.HeadSHA, false
					out.RefreshChanged = true
				}
				task.PolishPending = false
				task.PolishFastCloseActive = false
				task.PolishFallbackDelta = false
				task.PolishBaselineSHA = ""
				task.PolishHeadSHA = ""
				task.PolishRound = 0
				task.PolishCitedPaths = nil
				out.PolishChanged = true
			}
		}
	default:
		return out, ErrVerificationInvalid
	}
	var err error
	order.State, err = core.TransitionWorkOrder(order.State, orderCommand)
	if err != nil {
		return out, err
	}
	job.State, err = core.TransitionJob(job.State, jobCommand)
	if err != nil {
		return out, err
	}
	task.State, err = core.TransitionTask(from, command)
	if err != nil {
		return out, err
	}
	task.NextStage, task.RecoveryStage = next, recovery
	task.GateKind = core.GateKindFor(task.State, command)
	order.Claimable, order.UpdatedAt, order.OperatorDirection = false, now, ""
	job.EndedAt = now
	if orderCommand == core.WorkOrderCmdRelease {
		job.State, err = core.TransitionJob(job.State, "job.retry")
		if err != nil {
			return out, err
		}
		job.StartedAt, job.EndedAt = time.Time{}, time.Time{}
	}
	kind := "work_order.updated"
	orderPayload := WorkOrderEventPayload(order)
	if orderCommand == core.WorkOrderCmdRelease {
		orderPayload = core.JSONPayload(map[string]any{"attempt_id": originalAttempt, "session_id": originalSession, "reason": core.WorkOrderReleaseReasonOperatorCheckpointReached, "release_cause": core.WorkOrderReleaseCauseOperatorAction, "outcome": core.WorkOrderOutcomeReleased, "checkpoint": order.Checkpoint, "retry_suppressed": true, "suppression_reason": order.RetrySuppressionReason, "verification_context_id": c.ContextID, "head_sha": order.HeadSHA})
		kind = "work_order.released"
	}
	out.Events = append(out.Events,
		core.Event{TaskID: task.ID, JobID: job.ID, Kind: kind, Payload: orderPayload},
		core.Event{TaskID: task.ID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job)},
		core.Event{TaskID: task.ID, JobID: job.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": from, "to": task.State, "command": command})},
		core.Event{TaskID: task.ID, JobID: job.ID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": core.StageVerify, "next_stage": next, "recovery_stage": recovery, "state": task.State})})
	for i := range out.Events {
		out.Events[i].ActorID, out.Events[i].ActorRole, out.Events[i].At = actor.ID, actor.Role, now
	}
	out.Task, out.Order, out.Job = task, order, job
	return out, nil
}

// verificationGroundReference bounds one sealed ground for the work-order
// reference (component-verification-service). Identifiers and
// declared permissions are copied from server records; explanation text is
// already redacted at attempt termination and is truncated here.
func verificationGroundReference(g VerificationCheckpointGround) core.WorkOrderVerificationCheckpointGround {
	limit := core.WorkOrderVerificationGroundListLimit
	out := core.WorkOrderVerificationCheckpointGround{Kind: g.Kind, Subject: g.Subject, AttemptID: g.AttemptID, ServerVerified: g.ServerVerified}
	if explanation := []rune(g.Explanation); len(explanation) > core.WorkOrderVerificationGroundTextLimit {
		out.Explanation, out.Truncated = string(explanation[:core.WorkOrderVerificationGroundTextLimit]), true
	} else {
		out.Explanation = g.Explanation
	}
	for i, p := range g.Permissions {
		if i == limit {
			out.Truncated = true
			break
		}
		out.Permissions = append(out.Permissions, core.WorkOrderVerificationCheckpointPermission{Kind: p.Kind, TargetBinding: p.TargetBinding, Path: p.Path})
	}
	if len(g.EvidenceIDs) > limit {
		out.EvidenceIDs, out.Truncated = append([]string{}, g.EvidenceIDs[:limit]...), true
	} else {
		out.EvidenceIDs = append([]string(nil), g.EvidenceIDs...)
	}
	if len(g.OperationIDs) > limit {
		out.OperationIDs, out.Truncated = append([]string{}, g.OperationIDs[:limit]...), true
	} else {
		out.OperationIDs = append([]string(nil), g.OperationIDs...)
	}
	return out
}
