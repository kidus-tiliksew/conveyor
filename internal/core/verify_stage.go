package core

import "fmt"

// VerifyStageHead binds verification to the submitted revision, including refresh
// submissions (DEC-43; component-verification-service).
func VerifyStageHead(task Task) string {
	if task.ApprovalStale && task.RefreshHeadSHA != "" {
		return task.RefreshHeadSHA
	}
	return task.ReviewedHeadSHA
}

// VerifyReviewReady requires a completed order carrying its sealed context.
// Backend review acceptance rechecks the referenced result and pins (component-verification-service).
func VerifyReviewReady(task Task, orders []WorkOrder) bool {
	if !task.SetupContract.VerifyStage {
		return true
	}
	head := VerifyStageHead(task)
	if head == "" {
		return false
	}
	for _, order := range orders {
		if order.TaskID == task.ID && order.Stage == StageVerify && order.State == WorkOrderCompleted && order.HeadSHA == head && order.VerificationContextID != "" {
			return true
		}
	}
	return false
}

// ValidateVerifyDispatch is the claim's verify-order check:
// ValidateVerifyDispatchFor with RecoveryOpClaim.
func ValidateVerifyDispatch(task Task, order WorkOrder) error {
	if refusal := ValidateVerifyDispatchFor(RecoveryOpClaim, task, order); refusal != nil {
		return refusal
	}
	return nil
}

// ValidateVerifyDispatchFor refuses op on a verify order that the task's
// frozen policy, its next stage, or its verify head no longer admits. Each
// cause has its own code and plain message, and the refusal wraps the earlier
// formatted diagnostic (req-refusal-next-step AC-1.1, AC-1.3). The message
// names no order, task, or commit, and op states what did not change.
func ValidateVerifyDispatchFor(op RecoveryOperation, task Task, order WorkOrder) *Refusal {
	if order.Stage != StageVerify {
		return nil
	}
	prefix := fmt.Sprintf("verify order %s cannot be claimed: ", order.ID)
	if !task.SetupContract.VerifyStage {
		return RecoveryRefusal(fmt.Errorf("%sverify stage is off in task %s's frozen policy", prefix, task.ID), op, task.ID,
			VerifyDisabledCode, "The verify stage is off in the task's frozen policy.")
	}
	if task.NextStage != StageVerify {
		return RecoveryRefusal(fmt.Errorf("%stask %s next_stage is %s, not verify", prefix, task.ID, task.NextStage), op, task.ID,
			VerifyStageChangedCode, "The task is no longer at the verify stage.")
	}
	if order.HeadSHA == "" {
		return RecoveryRefusal(fmt.Errorf("%sthe order has no head", prefix), op, task.ID,
			VerifyHeadMissingCode, "This verify order has no commit to verify.")
	}
	want := VerifyStageHead(task)
	if order.HeadSHA != want {
		suffix := ""
		message := "This verify order is for a different commit than the one the task must verify."
		if task.ApprovalStale && task.RefreshHeadSHA != "" {
			suffix = " (the refresh head, because approval_stale is set)"
			message = "This verify order is for a different commit than the new commits the task must verify."
		}
		return RecoveryRefusal(fmt.Errorf("%sorder head %s differs from the verify head %s%s", prefix, order.HeadSHA, want, suffix), op, task.ID,
			VerifyHeadMismatchCode, message)
	}
	return nil
}

// ConflictingExecutorClaims preserves same-stage exclusivity and prevents an
// implementer and verifier from executing against one task concurrently
// (component-task-lifecycle, executor exclusivity).
func ConflictingExecutorClaims(a, b WorkOrder) bool {
	if a.ID == b.ID || a.TaskID != b.TaskID || b.State != WorkOrderClaimed {
		return false
	}
	if a.Stage == b.Stage {
		// Review seats and risk orders run beside their peers: a plan version
		// and a head may each have an open risk order (component-work-orders
		// invariant 62).
		return a.Stage != StageReview && a.Stage != StageRisk
	}
	return (a.Stage == StageVerify && b.Stage == StageImplement) || (a.Stage == StageImplement && b.Stage == StageVerify)
}
