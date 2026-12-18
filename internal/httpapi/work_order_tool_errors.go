package httpapi

import (
	"errors"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// errWorkspaceNotVisible is the one workspace-visibility refusal: no binding,
// a missing capability, a missing membership authority, or a workspace that
// does not exist. Every cause answers this one value, so no answer tells the
// causes apart: the same code, message, unchanged text, and next step, with
// no identifier, role hint, or existence signal (req-accounts-and-membership
// AC-4.2; req-refusal-next-step AC-1.1, AC-1.6; DEC-19). MCP answers it in
// band with the workspace_not_found code prefix, and REST callers get the 404
// that a nonexistent workspace gets (component-http-api).
var errWorkspaceNotVisible = core.NewRefusal(
	errors.New("workspace_not_found: workspace not found"),
	workspaceNotFoundCode,
	"Conveyor cannot open this workspace.",
	"This request changed nothing.",
	&core.RefusalStep{Actor: core.RefusalOperator, Text: "Choose a workspace from your workspace list."},
)

// workspaceNotFoundCode is the stable code of errWorkspaceNotVisible.
const workspaceNotFoundCode = "workspace_not_found"

// invalidToolArgumentError marks a malformed or missing tool argument. Error
// and Unwrap pass the cause through unchanged so MCP text is preserved.
type invalidToolArgumentError struct{ err error }

func (e *invalidToolArgumentError) Error() string { return e.err.Error() }
func (e *invalidToolArgumentError) Unwrap() error { return e.err }

func invalidToolArgument(err error) error {
	if err == nil {
		return nil
	}
	return &invalidToolArgumentError{err: err}
}

// writeWorkOrderToolError answers the agent work-order routes
// (pull-request-template, submit-for-review, context-refresh, usage). Only typed
// categories are classified, never error text: a workspace-visibility refusal
// answers the canonical 404 workspace_not_found, an invalid argument answers
// 400, a declared review seat count below the task's floor answers 422 with
// its counts (component-review), every other claim or lifecycle refusal and a
// forge failure keep 409, and anything else is a store failure that answers the
// generic 500 (req-accounts-and-membership AC-4.2; DEC-105(1);
// component-http-api). The visibility, argument, and seat floor answers come
// first. A typed refusal then answers the shared refusal body with its 409
// through writeOperationError (DEC-184(2); feature-refusal-next-step change 1).
func writeWorkOrderToolError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errWorkspaceNotVisible) {
		writeWorkspaceNotFound(w)
		return
	}
	var invalid *invalidToolArgumentError
	if errors.As(err, &invalid) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var belowFloor *workorder.ReviewSeatsBelowFloorError
	if errors.As(err, &belowFloor) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": workorder.ReviewSeatsBelowFloorCode, "message": belowFloor.Error(),
			"review_seats": belowFloor.ReviewSeats, "seat_floor": belowFloor.SeatFloor,
			"minimum_seat_count": belowFloor.MinimumSeatCount, "planned_seat_count": belowFloor.PlannedSeatCount,
		})
		return
	}
	writeOperationError(w, r, err, http.StatusConflict)
}
