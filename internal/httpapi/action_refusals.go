package httpapi

import (
	"errors"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// writeActionRefusal answers a typed refusal that a person's task act built
// in the route, with status and the shared body (DEC-184(2);
// feature-refusal-next-step change 1). The route keeps the status it answered
// before the refusal had a shape.
func writeActionRefusal(w http.ResponseWriter, status int, refusal *core.Refusal) {
	writeRefusal(w, status, httpRefusal{body: refusal.Body()})
}

// taskActRefusal reads err from a person's task act on taskID as a typed
// refusal of op: a refusal the store or a guard already built, a merged or
// closed task, a work order that holds the task's stage, or a transition that
// the lifecycle refuses from the current state. It reports nil for any other
// error, so a store failure stays a store failure (DEC-105(1)).
func taskActRefusal(err error, op core.RecoveryOperation, taskID string) *core.Refusal {
	if err == nil || errors.Is(err, store.ErrBackendOperation) {
		return nil
	}
	var refusal *core.Refusal
	if errors.As(err, &refusal) {
		return nil
	}
	switch {
	case errors.Is(err, store.ErrTaskTerminal):
		return core.TaskTerminalRefusal(err, op, taskID)
	case errors.Is(err, store.ErrTaskHeldByWorkOrder):
		return core.TaskStageHeld(err, taskID)
	}
	return core.InvalidTransitionRefusal(err, op, taskID)
}

// Refusals of a recovery request that the route reads as invalid. Each keeps
// its 400 status and states its cause under its own code
// (req-refusal-next-step AC-1.3). A request that failed before it resolved a
// task carries text only, with no task ID.

const (
	recoveryInvalidRequestCode          = "recovery_invalid_request"
	recoveryInvalidDirectionCode        = "recovery_invalid_direction"
	reviewRecoveryRequestIDMissingCode  = "review_recovery_request_id_missing"
	recoveryVerificationRequiredCode    = "recovery_verification_required"
	recoveryVerificationUnexpectedCode  = "recovery_verification_unexpected"
	recoveryRequestUnchanged            = "Conveyor did not recover anything."
	recoveryRequestFixText              = "Send the recovery request again in the documented form."
	recoveryDirectionFixText            = "Send the recovery again with a shorter direction, or with none."
	recoveryVerificationDispositionText = "Send the recovery again with one disposition for each verification attempt."
)

func recoveryInvalidRequest(cause error, taskID string) *core.Refusal {
	return core.NewRefusal(cause, recoveryInvalidRequestCode, "Conveyor cannot read the recovery request.",
		recoveryRequestUnchanged, recoveryCorrectionStep(taskID, recoveryRequestFixText))
}

func recoveryInvalidDirection(cause error, taskID string) *core.Refusal {
	return core.NewRefusal(cause, recoveryInvalidDirectionCode, "The direction of the recovery request is not valid.",
		recoveryRequestUnchanged, recoveryCorrectionStep(taskID, recoveryDirectionFixText))
}

// recoveryCorrectionStep asks the operator for a corrected request in text and
// names the status read of taskID. An empty taskID leaves the text alone
// (component-next-action rule 6; DEC-255).
func recoveryCorrectionStep(taskID, text string) *core.RefusalStep {
	step := core.StatusStep(taskID, core.RefusalOperator)
	step.Text = text
	return step
}

func reviewRecoveryRequestIDMissing(taskID string) *core.Refusal {
	return core.NewRefusal(errors.New("interrupted review recovery request_id is required"), reviewRecoveryRequestIDMissingCode,
		"The recovery request of the interrupted review has no request ID.", recoveryRequestUnchanged,
		&core.RefusalStep{Actor: core.RefusalOperator, Text: "Send the recovery again with a request ID.", Command: recoverCommand(taskID)})
}

func recoveryVerificationRequired(taskID string) *core.Refusal {
	return core.NewRefusal(errors.New("verification dispositions are required when recovering a verification order"), recoveryVerificationRequiredCode,
		"This recovery needs a disposition for each verification attempt.", recoveryRequestUnchanged,
		&core.RefusalStep{Actor: core.RefusalOperator, Text: recoveryVerificationDispositionText, Command: recoverCommand(taskID)})
}

func recoveryVerificationUnexpected(taskID string) *core.Refusal {
	return core.NewRefusal(errors.New("verification dispositions are only valid when recovering a verification order"), recoveryVerificationUnexpectedCode,
		"Verification dispositions apply only to the recovery of a verify order.", recoveryRequestUnchanged,
		&core.RefusalStep{Actor: core.RefusalOperator, Text: "Send the recovery again with no verification dispositions.", Command: recoverCommand(taskID)})
}

// recoverCommand is the task recover command for taskID, or empty when the
// request resolved no task.
func recoverCommand(taskID string) string {
	if taskID == "" {
		return ""
	}
	return "conveyor task recover " + taskID
}

// writeGateNotReady answers a merge gate refusal with 409, the shared body,
// and the readiness state at the top level, as the gate answered before the
// refusal had a shape (DEC-64(2,3); req-refusal-next-step AC-1.1).
func writeGateNotReady(w http.ResponseWriter, refusal *core.Refusal, readiness string) {
	body := struct {
		core.RefusalBody
		Readiness string `json:"readiness"`
	}{refusal.Body(), readiness}
	w.Header().Set(refusalErrorCodeHeader, refusal.Code)
	writeJSON(w, http.StatusConflict, body)
}
