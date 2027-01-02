package httpapi

import (
	"errors"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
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
// A typed refusal keeps the status its cause answered before it took the
// shared shape: an invalid argument stays 400 and the seat floor stays 422
// with its counts, each with the shared fields added (req-refusal-next-step
// AC-1.1; feature-refusal-next-step change 3).
func writeWorkOrderToolError(w http.ResponseWriter, r *http.Request, err error) {
	if writeWorkOrderTokenRefusal(w, r, err) {
		return
	}
	if errors.Is(err, errWorkspaceNotVisible) {
		writeWorkspaceNotFound(w)
		return
	}
	var invalid *invalidToolArgumentError
	if errors.As(err, &invalid) {
		if !writeTypedRefusal(w, err, http.StatusBadRequest) {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}
	var belowFloor *workorder.ReviewSeatsBelowFloorError
	if errors.As(err, &belowFloor) {
		body := map[string]any{
			"error": workorder.ReviewSeatsBelowFloorCode, "message": belowFloor.Error(),
			"review_seats": belowFloor.ReviewSeats, "seat_floor": belowFloor.SeatFloor,
			"minimum_seat_count": belowFloor.MinimumSeatCount, "planned_seat_count": belowFloor.PlannedSeatCount,
		}
		if refusal, ok := refusalFromError(err); ok {
			body["unchanged"], body["next_step"] = refusal.body.Unchanged, refusal.body.NextStep
			w.Header().Set(refusalErrorCodeHeader, refusal.body.Error)
		}
		writeJSON(w, http.StatusUnprocessableEntity, body)
		return
	}
	writeOperationError(w, r, err, http.StatusConflict)
}

// refusalCauseIsOperationRefusal reports whether err answered an operation
// refusal status before a verdict refusal wrapped its cause: the cause itself
// is one, or a Refuse mark outside the typed refusal makes it one. It never
// reads error text (component-http-api invariants 15, 16).
func refusalCauseIsOperationRefusal(err error) bool {
	var typed *core.Refusal
	if !errors.As(err, &typed) {
		return isOperationRefusal(err)
	}
	return isOperationRefusal(typed.Unwrap()) || errors.Is(err, store.ErrRefusal)
}

// writeWorkOrderTokenRefusal answers a refusal of a work-order token's call on
// a REST delivery route, and reports whether err was one. A token that no
// longer works answers 401, a call outside its order answers the workspace
// refusal, a call the order's stage does not use answers 409, and a store
// failure of the token checks answers the generic 500. A missing session is
// an invalid argument, which the caller answers with 400.
func writeWorkOrderTokenRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	var failure *workOrderTokenStoreFailure
	switch {
	case errors.As(err, &failure):
		writeStoreFailure(w, r, failure.err)
	case errors.Is(err, errWorkOrderTokenEnded), errors.Is(err, store.ErrWorkOrderTokenEnded), errors.Is(err, store.ErrWorkOrderTokenBindingLost):
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case errors.Is(err, errWorkOrderTokenScope), errors.Is(err, errWorkOrderTokenToolRefused), errors.Is(err, errWorkOrderTokenRead):
		writeWorkspaceNotFound(w)
	case errors.Is(err, errWorkOrderTokenStage):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "work_order_token_stage", "message": errWorkOrderTokenStage.Error()})
	default:
		return false
	}
	return true
}
