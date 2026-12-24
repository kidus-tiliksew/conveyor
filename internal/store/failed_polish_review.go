package store

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// FailedPolishReasonCode is the settlement reason of a round whose seats all
// approved a polished commit that had failed verification. The approval does
// not bind, so the round ends as a request for changes.
const FailedPolishReasonCode = "polish_verification_failed"

// FreezePolishFailureReview sets, on an order about to be stored, whether a
// failure of it opens a review round. Only a new verify order for the commit
// of the task's active polish pass qualifies. The stored task decides, and
// values a caller sends are dropped.
func FreezePolishFailureReview(task core.Task, order *core.WorkOrder) {
	order.PolishFailureReviewEnabled = order.Stage == core.StageVerify && task.PolishFastCloseActive &&
		task.PolishHeadSHA != "" && order.HeadSHA == task.PolishHeadSHA
	order.FailedPolishContextID, order.FailedPolishFeedback = "", ""
}

// opensFailedPolishReview reports whether a verification that sealed feedback
// sends the polished commit to a review round instead of to implementation.
func opensFailedPolishReview(task core.Task, order core.WorkOrder) bool {
	return order.PolishFailureReviewEnabled && task.PolishFastCloseActive &&
		task.PolishHeadSHA != "" && order.HeadSHA == task.PolishHeadSHA
}

// ReviewRoundBinding is what every seat of a review round copies: the sealed
// verification the seat cites and, for a failed polish pass, the same context
// marked as failed with the text of the failure.
type ReviewRoundBinding struct {
	ContextID             string
	FailedPolishContextID string
	FailedPolishFeedback  string
}

// FailedPolishBinding is the binding of the round that judges failed, the
// order core.FailedPolishVerifyOrder returned.
func FailedPolishBinding(failed core.WorkOrder) ReviewRoundBinding {
	return ReviewRoundBinding{ContextID: failed.FailedPolishContextID, FailedPolishContextID: failed.FailedPolishContextID, FailedPolishFeedback: failed.FailedPolishFeedback}
}

// ReviewRoundBindingFor selects the binding of the round that opens for the
// submitted commit, and tells what is known of a failed polish pass. The
// failure comes first, so an earlier success at the same commit never hides
// it. No seat can open on a failure without its record, which binds nothing.
// The SQL stores select in the same order from their own reads.
func ReviewRoundBindingFor(task core.Task, orders []core.WorkOrder) (ReviewRoundBinding, core.PolishFailure) {
	failed, failure := core.FailedPolishVerifyOrder(task, orders)
	switch failure {
	case core.PolishFailureRecorded:
		return FailedPolishBinding(failed), failure
	case core.PolishFailureUnrecorded:
		return ReviewRoundBinding{}, failure
	}
	return ReviewRoundBinding{ContextID: ReviewVerificationContextID(task, orders)}, failure
}

// PolishFailureUnrecordedRefusal refuses to retry, recover or add a seat while
// the polished commit has a failed verification without its record. class is the
// refusal that the act already gives for a round it cannot change.
func PolishFailureUnrecordedRefusal(class error) error {
	return fmt.Errorf("%w: review requires completed verification for the submitted head", class)
}

// ReviewReturnsToVerify reports whether a move to review lands on verify,
// because the submitted commit did not pass verification. A polished commit
// with a recorded failure stays at review for the round that judges it. With
// the verify stage off there is no verification to go back to, so the task
// stays at review and its dispatch refuses.
func ReviewReturnsToVerify(task core.Task, failure core.PolishFailure) bool {
	return failure != core.PolishFailureRecorded && task.SetupContract.VerifyStage
}

// Apply writes the binding on a seat about to be stored and replaces whatever
// the caller sent.
func (b ReviewRoundBinding) Apply(seat *core.WorkOrder) {
	seat.VerificationContextID = b.ContextID
	seat.PolishFailureReviewEnabled = false
	seat.FailedPolishContextID, seat.FailedPolishFeedback = b.FailedPolishContextID, b.FailedPolishFeedback
}

// failedPolishSource reports whether source is the verify order whose failure
// the seat judges and vc is the context that order sealed. Every field that
// ties the three records together must match.
func failedPolishSource(seat core.WorkOrder, vc VerificationContext, source core.WorkOrder) bool {
	return seat.FailedPolishContextID != "" && seat.FailedPolishContextID == vc.ID && seat.VerificationContextID == vc.ID &&
		vc.Result != nil && vc.Result.Submission.Outcome == "feedback" &&
		source.ID == vc.WorkOrderID && source.TaskID == seat.TaskID && source.Stage == core.StageVerify && source.State == core.WorkOrderCompleted &&
		source.PolishFailureReviewEnabled && source.FailedPolishContextID == vc.ID && source.VerificationContextID == "" &&
		source.FailedPolishFeedback == seat.FailedPolishFeedback && source.HeadSHA == seat.HeadSHA &&
		source.ReviewScope == vc.ReviewScope && source.BaselineSHA == vc.BaselineSHA
}

// failedPolishCitation reports whether a verdict can cite vc although its
// outcome is a failure: the seat judges exactly that failure, and it is still
// the current one of the task. A seat that already answered can repeat its
// verdict after the round ended the failure. That repeat writes no review.
func failedPolishCitation(task core.Task, state VerificationReviewState, vc VerificationContext) bool {
	current, failure := core.FailedPolishVerifyOrder(task, state.VerifyOrders)
	if failure != core.NoPolishFailure {
		return failure == core.PolishFailureRecorded && failedPolishSource(state.Order, vc, current)
	}
	return FailedPolishSeatAnswered(state.Order) && slices.ContainsFunc(state.VerifyOrders, func(source core.WorkOrder) bool {
		return failedPolishSource(state.Order, vc, source)
	})
}

// FailedPolishSeatAnswered reports whether the seat judged a failed polish pass
// and its verdict was accepted.
func FailedPolishSeatAnswered(seat core.WorkOrder) bool {
	return seat.Stage == core.StageReview && seat.State == core.WorkOrderCompleted && seat.FailedPolishContextID != ""
}

// FailedPolishRound returns the binding that the seats of a round recorded, and
// false for a round that judges no failed polish pass. The end of a round reads
// it from the seats and never from the task's settings, so turning the verify
// stage off while the round is open does not let its approvals bind. A round 0
// is a single legacy review and has only the order that settles it.
func FailedPolishRound(orders []core.WorkOrder, taskID string, round int, reviewOrderID string) (ReviewRoundBinding, bool) {
	for _, order := range orders {
		if order.TaskID != taskID || order.Stage != core.StageReview || order.ReviewRound != round || order.FailedPolishContextID == "" {
			continue
		}
		if round > 0 || order.ID == reviewOrderID {
			return FailedPolishBinding(order), true
		}
	}
	return ReviewRoundBinding{}, false
}

// RoundVerdict is the part of a settled round that a failed polish pass
// changes.
type RoundVerdict struct {
	Verdict         string
	ReasonCode      string
	Summary         string
	Feedback        string
	ApprovedHeadSHA string
}

// FailedPolishResolution is the end of a round that judged a polished commit
// which failed verification. It always requests changes and names no approved
// commit. A rejection and a head mismatch keep their own reason, because later
// submissions read them. The feedback holds the whole failure and, unless every
// seat approved, the whole review feedback after it.
func FailedPolishResolution(failure string, settled RoundVerdict) RoundVerdict {
	review := strings.TrimSpace(settled.Feedback)
	if settled.Verdict == "approve" {
		settled.ReasonCode = FailedPolishReasonCode
		settled.Summary = "Every review seat approved, but the polished commit failed verification, so the approval does not bind."
		review = ""
	} else {
		settled.Summary = strings.TrimSpace(settled.Summary + " The polished commit had also failed verification.")
	}
	settled.Verdict, settled.ApprovedHeadSHA = "changes_requested", ""
	settled.Feedback = failedPolishFailureLabel + strings.TrimSpace(failure)
	if review != "" {
		settled.Feedback += failedPolishReviewLabel + review
	}
	return settled
}

const (
	failedPolishFailureLabel = "Verification failed: "
	failedPolishReviewLabel  = "\nReview: "
)

// failedPolishEscalationFeedback is the bounded text that a person reads at the
// bounce limit. The failure and the review feedback share the limit equally,
// labels and ellipses included, and either one takes the room that the other
// leaves.
func failedPolishEscalationFeedback(failure, review string) string {
	failure, review = strings.TrimSpace(failure), strings.TrimSpace(review)
	if review == "" {
		return failedPolishFailureLabel + boundedText(failure, escalationFeedbackLimit-len([]rune(failedPolishFailureLabel)))
	}
	room := escalationFeedbackLimit - len([]rune(failedPolishFailureLabel)) - len([]rune(failedPolishReviewLabel))
	failureRoom, reviewRoom := room/2, room-room/2
	if spare := failureRoom - len([]rune(failure)); spare > 0 {
		failureRoom, reviewRoom = failureRoom-spare, reviewRoom+spare
	} else if spare = reviewRoom - len([]rune(review)); spare > 0 {
		failureRoom, reviewRoom = failureRoom+spare, reviewRoom-spare
	}
	return failedPolishFailureLabel + boundedText(failure, failureRoom) + failedPolishReviewLabel + boundedText(review, reviewRoom)
}
