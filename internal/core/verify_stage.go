package core

import (
	"fmt"
	"time"
)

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
// A commit whose polish pass failed verification is not ready, also when it
// passed an earlier one or when the verify stage is off now.
func VerifyReviewReady(task Task, orders []WorkOrder) bool {
	if _, failure := FailedPolishVerifyOrder(task, orders); failure != NoPolishFailure {
		return false
	}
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

// PolishFailure answers whether the submitted commit is a polished commit whose
// verification failed, and whether the record of that failure is there.
type PolishFailure int

const (
	// NoPolishFailure means that no failed polish pass stands. The ordinary
	// verification rules decide.
	NoPolishFailure PolishFailure = iota
	// PolishFailureRecorded means that the polish pass failed and its verify
	// order names the failed context. A review round judges the failure.
	PolishFailureRecorded
	// PolishFailureUnrecorded means that the polish pass has a completed
	// verification with neither a success nor a failed context. The commit
	// cannot be reviewed, approved or merged, because nothing shows what its
	// verification found.
	PolishFailureUnrecorded
)

// FailedPolishVerifyOrder returns the verify order whose failure the task's
// polish review round judges, and what is known of that failure. Every check
// that depends on it reads this one rule. The task must stand at review, or be
// parked with a return to review, for the commit that its cleared polish pass
// submitted. The newest completed verify order of that commit decides alone: a
// later verification of the commit ends the failure, and an earlier success
// never stands in for it, also not when the record of the failure is missing.
// A later submission ends it too, also when it returns to the same commit. A
// recorded failure admits a review and never an approval. The rule does not
// read the verify stage setting, because the failure stands after an operator
// turns the stage off.
func FailedPolishVerifyOrder(task Task, orders []WorkOrder) (WorkOrder, PolishFailure) {
	atReview := task.NextStage == StageReview || (task.NextStage == "" && task.RecoveryStage == StageReview)
	head := task.PolishHeadSHA
	if !atReview || !task.PolishFallbackDelta || task.PolishFastCloseActive || head == "" || head != VerifyStageHead(task) {
		return WorkOrder{}, NoPolishFailure
	}
	var newest *WorkOrder
	for i := range orders {
		order := &orders[i]
		verified := order.Stage == StageVerify && order.State == WorkOrderCompleted && order.HeadSHA == head
		submitted := order.Stage == StageImplement && (order.State == WorkOrderSubmitted || order.State == WorkOrderCompleted)
		if order.TaskID != task.ID || (!verified && !submitted) {
			continue
		}
		if newest == nil || verifyOrderCreatedAfter(*order, *newest) {
			newest = order
		}
	}
	if newest == nil || newest.Stage != StageVerify || !newest.PolishFailureReviewEnabled || newest.VerificationContextID != "" {
		return WorkOrder{}, NoPolishFailure
	}
	if newest.FailedPolishContextID == "" {
		return *newest, PolishFailureUnrecorded
	}
	return *newest, PolishFailureRecorded
}

// verifyOrderCreatedAfter orders two orders as the SQL stores do, by
// creation time at the microsecond they store and then by ID.
func verifyOrderCreatedAfter(a, b WorkOrder) bool {
	left, right := a.CreatedAt.Truncate(time.Microsecond), b.CreatedAt.Truncate(time.Microsecond)
	if left.Equal(right) {
		return a.ID > b.ID
	}
	return left.After(right)
}

// ReviewRoundReady reports whether a review round can open for the submitted
// commit: its verification passed, or its polish pass failed verification and
// the round judges that failure. An approval or a merge asks VerifyReviewReady
// instead.
func ReviewRoundReady(task Task, orders []WorkOrder) bool {
	_, failure := FailedPolishVerifyOrder(task, orders)
	return failure == PolishFailureRecorded || VerifyReviewReady(task, orders)
}

func ValidateVerifyDispatch(task Task, order WorkOrder) error {
	if order.Stage != StageVerify {
		return nil
	}
	prefix := fmt.Sprintf("verify order %s cannot be claimed: ", order.ID)
	if !task.SetupContract.VerifyStage {
		return fmt.Errorf("%sverify stage is off in task %s's frozen policy", prefix, task.ID)
	}
	if task.NextStage != StageVerify {
		return fmt.Errorf("%stask %s next_stage is %s, not verify", prefix, task.ID, task.NextStage)
	}
	if order.HeadSHA == "" {
		return fmt.Errorf("%sthe order has no head", prefix)
	}
	want := VerifyStageHead(task)
	if order.HeadSHA != want {
		suffix := ""
		if task.ApprovalStale && task.RefreshHeadSHA != "" {
			suffix = " (the refresh head, because approval_stale is set)"
		}
		return fmt.Errorf("%sorder head %s differs from the verify head %s%s", prefix, order.HeadSHA, want, suffix)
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
