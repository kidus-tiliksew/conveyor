package httpapi

import (
	"errors"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// errWorkspaceNotVisible is the one workspace-visibility refusal: no binding,
// a missing capability, or a missing membership authority. Its text is the long-standing MCP in-band
// error, so tool callers see no change; REST callers get the canonical 404
// that a nonexistent workspace gets (req-accounts-and-membership AC-4.2;
// DEC-19; component-http-api).
var errWorkspaceNotVisible = errors.New("workspace_not_found: workspace not found")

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
