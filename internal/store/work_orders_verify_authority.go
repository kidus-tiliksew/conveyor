package store

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// VerifyClaimRepinsAuthority reports whether a claim of a verify order
// replaces its served-requirement and governance snapshots with the task's
// current authority, given the task's verification rows. A verify order
// serves current authority until a verification record binds its pins: a
// sealed context of the order, or an unresolved operation or unconsumed
// operator recovery authorization of one of its contexts. Each of those
// compares later work with the pins it was recorded against, so the claim
// keeps them (component-work-orders, Claim admission;
// component-verification-service; req-verification-kits AC-2.1). Review
// seats never re-pin: their verdict binds to the sealed context's pins.
func VerifyClaimRepinsAuthority(order core.WorkOrder, rows []VerificationRow) bool {
	if order.Stage != core.StageVerify || order.VerificationContextID != "" || order.FailedPolishContextID != "" || (order.Checkpoint != nil && order.Checkpoint.Verification != nil) {
		return false
	}
	contexts := map[string]bool{}
	for _, r := range rows {
		if r.Table != "verification_contexts" || r.TaskID != order.TaskID {
			continue
		}
		vc := verificationDecode[VerificationContext](r)
		if vc.WorkOrderID != order.ID {
			continue
		}
		if vc.SealedAt != nil {
			return false
		}
		contexts[r.ID] = true
	}
	for _, r := range rows {
		if !contexts[r.ContextID] {
			continue
		}
		switch r.Table {
		case "verification_operations":
			if !verificationOperationResolved(r.State) {
				return false
			}
		case "verification_attempts":
			for _, authorization := range verificationDecode[VerificationAttempt](r).Recovery {
				if authorization.Successor == nil {
					return false
				}
			}
		}
	}
	return true
}

// VerificationReviewPinTables is what VerifiedReviewSeatContext decodes: the
// task's contexts only.
var VerificationReviewPinTables = VerificationTableSet{"verification_contexts"}

// ReviewSeatTakesVerifiedPins reports whether a claim of order takes its pins
// from the sealed verification context its round names. It reads only the
// stored task policy and the stored seat: a review seat of a task whose
// verify_stage is on and whose seat names a context. A caller's snapshots
// never decide it. A seat that names no context, as a round recorded before
// verification_context_id existed, keeps the claim's own pins and never
// guesses a context (DEC-185(4); feature-stops-clear-themselves change 4).
func ReviewSeatTakesVerifiedPins(task core.Task, order core.WorkOrder) bool {
	return order.Stage == core.StageReview && task.SetupContract.VerifyStage && order.VerificationContextID != ""
}

// ReviewSeatFirstPin reports whether a review seat holds no pin and has never
// been claimed. Only such a seat takes the verified pins. A seat that holds
// any pin keeps it exactly, a partial or mismatched pin included, and a seat
// claimed before keeps what it has, so a seat's versions never change after
// its first claim. The test reads the stored order before the claim changes
// it, and it reads the attempt history as well as the start time, because a
// recovery clears the start time (component-work-orders, Claim admission).
func ReviewSeatFirstPin(order core.WorkOrder) bool {
	return order.ServedRequirementSnapshot == nil && order.GovernanceSnapshot == nil && order.GovernanceSnapshotDigest == "" &&
		order.AttemptID == "" && order.LastAttemptID == "" && order.ExecutionStartedAt.IsZero()
}

// ErrReviewSeatVerifiedPins refuses a review claim whose named verification
// context cannot supply the seat's pins. The refusal writes nothing.
var ErrReviewSeatVerifiedPins = errors.New("review seat pins unavailable")

// ReviewSeatVerifiedPinsCode is the stable code of that refusal
// (req-refusal-next-step AC-1.3).
const ReviewSeatVerifiedPinsCode = "review_seat_verified_pins_unavailable"

// reviewSeatPinRefusal states what happened, that the seat and the context
// did not change, and that an operator reads the task's status next. It wraps
// ErrReviewSeatVerifiedPins (DEC-184(1); req-refusal-next-step AC-1.1).
func reviewSeatPinRefusal(seat core.WorkOrder, reason string) error {
	return core.NewRefusal(
		fmt.Errorf("%w: review seat %s, verification context %s: %s", ErrReviewSeatVerifiedPins, seat.ID, seat.VerificationContextID, reason),
		ReviewSeatVerifiedPinsCode,
		"Review seat "+seat.ID+" was not claimed because "+reason+".",
		"The seat and its sealed verification context "+seat.VerificationContextID+" did not change.",
		&core.RefusalStep{Actor: core.RefusalOperator, Text: "Check the task's verification records.", Tool: `get_task_status({"task_id":"` + seat.TaskID + `"})`, Command: "conveyor task status " + seat.TaskID},
	)
}

// VerifiedReviewSeatSourceMissing refuses a review claim whose named context
// points at a verify order the task does not hold.
func VerifiedReviewSeatSourceMissing(seat core.WorkOrder) error {
	return reviewSeatPinRefusal(seat, "the verify order of the verification context does not exist")
}

// VerifiedReviewSeatContext finds the sealed context a review seat names
// among the task's context rows and checks it the way sealed review
// acceptance does: the row is the task's own and sealed, and its body is the
// same context with a successful result whose binding matches the body
// (ValidateSealedVerificationReview). A seat of a failed polish pass names the
// failed result instead, and that must still be the task's newest context.
// VerifiedReviewSeatPins then checks the order that sealed it. A missing,
// foreign, unsealed, or inconsistent context is refused. The caller then reads
// the verify order the context names.
func VerifiedReviewSeatContext(task core.Task, seat core.WorkOrder, rows []VerificationRow) (VerificationContext, error) {
	row, ok := verificationFind(rows, "verification_contexts", seat.VerificationContextID)
	if !ok || row.TaskID != task.ID || seat.TaskID != task.ID {
		return VerificationContext{}, reviewSeatPinRefusal(seat, "the task has no such verification context")
	}
	if row.State != "sealed" {
		return VerificationContext{}, reviewSeatPinRefusal(seat, "the verification context is not sealed")
	}
	var vc VerificationContext
	if err := json.Unmarshal(row.Body, &vc); err != nil {
		return VerificationContext{}, reviewSeatPinRefusal(seat, "the verification context record cannot be read")
	}
	if vc.ID != row.ID || vc.TaskID != task.ID || (vc.WorkspaceID != "" && vc.WorkspaceID != task.Workspace) || vc.WorkOrderID == "" {
		return VerificationContext{}, reviewSeatPinRefusal(seat, "the verification context record names another task or no verify order")
	}
	failed := seat.FailedPolishContextID != ""
	if vc.SealedAt == nil || vc.Result == nil || (vc.Result.Submission.Outcome == "feedback") != failed || (!failed && vc.Result.Submission.Outcome != "succeeded") || vc.Result.Binding.ContextID != vc.ID || vc.Result.Binding.ReviewScope != vc.ReviewScope || vc.Result.Binding.BaselineSHA != vc.BaselineSHA || !verificationEqual(vc.Result.Binding.Revisions, vc.Revisions) || !verificationEqual(vc.Result.Binding.GoverningPins, vc.GoverningPins) {
		return VerificationContext{}, reviewSeatPinRefusal(seat, "the verification context has no successful sealed result that matches it")
	}
	if failed {
		if seat.FailedPolishContextID != vc.ID {
			return VerificationContext{}, reviewSeatPinRefusal(seat, "the seat names a different failed verification context")
		}
		for _, other := range rows {
			if other.Table == "verification_contexts" && other.TaskID == task.ID && verificationDecode[VerificationContext](other).CreatedAt.After(vc.CreatedAt) {
				return VerificationContext{}, reviewSeatPinRefusal(seat, "a newer verification context replaced the failed one")
			}
		}
	}
	return vc, nil
}

// VerifiedReviewSeatPins returns the pins a review seat takes at its first
// claim: independent copies of the whole served-requirement and governance
// snapshots of the completed verify order that sealed vc, with statements,
// criteria, design content, and metadata. The verify order must be the task's
// completed verify order of that context, and its pins must equal the
// context's governing pins. Empty authority is an explicit empty snapshot, so
// a later claim cannot fill it from live documents. Live text is never a
// fallback (DEC-185(4); feature-stops-clear-themselves change 4).
func VerifiedReviewSeatPins(task core.Task, seat core.WorkOrder, vc VerificationContext, source core.WorkOrder) ([]core.ServedRequirementContext, *core.GovernanceSnapshot, error) {
	bound := source.VerificationContextID == vc.ID
	if seat.FailedPolishContextID != "" {
		bound = failedPolishSource(seat, vc, source)
	}
	if !bound || source.ID != vc.WorkOrderID || source.TaskID != task.ID || source.Stage != core.StageVerify || source.State != core.WorkOrderCompleted {
		return nil, nil, reviewSeatPinRefusal(seat, "the verify order of the verification context is not its completed verify order")
	}
	if !verificationEqual(verificationOrderPins(source), sortedVerificationPins(vc.GoverningPins)) {
		return nil, nil, reviewSeatPinRefusal(seat, "the verify order's document versions differ from the verification context's")
	}
	requirements := []core.ServedRequirementContext{}
	if len(source.ServedRequirementSnapshot) > 0 {
		if err := json.Unmarshal(core.JSONPayload(source.ServedRequirementSnapshot), &requirements); err != nil {
			return nil, nil, reviewSeatPinRefusal(seat, "the verify order's requirement snapshot cannot be copied")
		}
	}
	governance := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}, Decisions: []core.Decision{}, PendingDesignProposals: []core.PendingSystemDesignProposal{}}
	if source.GovernanceSnapshot != nil {
		governance = &core.GovernanceSnapshot{}
		if err := json.Unmarshal(core.JSONPayload(source.GovernanceSnapshot), governance); err != nil {
			return nil, nil, reviewSeatPinRefusal(seat, "the verify order's governance snapshot cannot be copied")
		}
	}
	return requirements, governance, nil
}
