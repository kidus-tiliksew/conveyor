package httpapi

import (
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// cratePlanApprovalResponse is the result of one batch plan approval. A
// failure answers the same two counts beside its own error fields
// (req-task-plan-state AC-3.6).
type cratePlanApprovalResponse struct {
	// ApprovedTaskIDs names each member whose approval committed, once, in
	// the order of the approvals.
	ApprovedTaskIDs []string `json:"approved_task_ids"`
	// SkippedCount counts the members read before the batch ended that had no
	// plan awaiting approval. It counts neither a member that failed nor the
	// members after it.
	SkippedCount int `json:"skipped_count"`
}

// approveCratePlans serves POST /v1/crates/{id}/approve-plans. It approves
// each member's plan as its own act, in creation order and then ID, and stops
// at the first failure. The crate only selects the tasks, and no crate field
// changes (req-task-plan-state AC-3.6; req-risk-based-review AC-4.8).
func (s *Server) approveCratePlans(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.crateStore(w)
	if !ok {
		return
	}
	var request struct {
		Reason string `json:"reason"`
	}
	if err := decodeOptionalBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if s.OnApproveCratePlan == nil {
		http.Error(w, "plan approval is not configured", http.StatusNotImplemented)
		return
	}
	crate, err := backend.GetCrate(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeCrateError(w, r, err)
		return
	}
	members, err := s.Store.ListTasksFilteredWithoutBody(r.Context(), store.TaskFilter{Crate: crate.ID})
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	sort.SliceStable(members, func(i, j int) bool {
		if !members[i].CreatedAt.Equal(members[j].CreatedAt) {
			return members[i].CreatedAt.Before(members[j].CreatedAt)
		}
		return members[i].ID < members[j].ID
	})
	// Each approval is the person's participation in that task, recorded
	// before the barrier releases the batch's routing
	// (component-operator-notifications invariant 17).
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	reason := strings.TrimSpace(request.Reason)
	result := cratePlanApprovalResponse{ApprovedTaskIDs: []string{}}
	for _, member := range members {
		if member.PlanState != core.PlanAwaitingApproval {
			result.SkippedCount++
			continue
		}
		approved, err := s.OnApproveCratePlan(r.Context(), crate.ID, member.ID, reason)
		if approved {
			result.ApprovedTaskIDs = append(result.ApprovedTaskIDs, member.ID)
			s.participate(r.Context(), member.Workspace, member.ID)
		}
		if err != nil {
			writeCratePlanApprovalFailure(w, r, member.ID, result, err)
			return
		}
		if !approved {
			result.SkippedCount++
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// writeCratePlanApprovalFailure answers the failure that ended a batch with
// the status, code, and details the failure has on a single task, the task it
// happened on, and the approvals that had already committed.
func writeCratePlanApprovalFailure(w http.ResponseWriter, r *http.Request, taskID string, result cratePlanApprovalResponse, err error) {
	var riskOpen *store.PlanRiskRatingOpenError
	status, body := http.StatusInternalServerError, map[string]any{"error": "internal_error", "message": "internal server error"}
	switch {
	case errors.As(err, &riskOpen):
		status, body = http.StatusConflict, planRiskRatingOpenBody(riskOpen)
	case errors.Is(err, store.ErrRetryable):
		w.Header().Set("Retry-After", "1")
		status, body = http.StatusServiceUnavailable, map[string]any{"error": "retryable", "message": storeRetryableMessage}
	case errors.Is(err, store.ErrNotFound):
		status, body = http.StatusNotFound, map[string]any{"error": "task_not_found", "message": "The task was not found."}
	case isOperationRefusal(err):
		status, body = http.StatusConflict, map[string]any{"error": "plan_approval_refused", "message": err.Error()}
	default:
		log.Printf("httpapi: crate plan approval failed: request_id=%q task=%q error=%q", middleware.GetReqID(r.Context()), taskID, redactedErrorLogText(err))
	}
	body["task_id"] = taskID
	body["approved_task_ids"] = result.ApprovedTaskIDs
	body["skipped_count"] = result.SkippedCount
	writeJSON(w, status, body)
}
