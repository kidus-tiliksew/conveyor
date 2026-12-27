package httpapi

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Server) attachTaskBranch(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Branch string `json:"branch"`
	}
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	attachCtx, outcome := store.WithMutationOutcome(r.Context())
	task, err := s.Store.AttachTaskBranch(attachCtx, chi.URLParam(r, "id"), request.Branch)
	if err != nil {
		writeTaskBranchAttachError(w, r, err)
		return
	}
	// Attaching a new branch is the person's participation in the task.
	// Attaching the branch the task already uses commits nothing and
	// subscribes nobody (req-operator-notifications AC-5.4;
	// component-operator-notifications invariant 17).
	if outcome.Committed() {
		s.participate(r.Context(), task.Workspace, chi.URLParam(r, "id"))
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, task)
}

func writeTaskBranchAttachError(w http.ResponseWriter, r *http.Request, err error) {
	code, status, otherTaskID := classifyTaskBranchAttachError(err)
	if status == http.StatusNotFound {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if code == "" {
		writeStoreFailure(w, r, err)
		return
	}
	body := map[string]string{"error": code, "message": err.Error()}
	if otherTaskID != "" {
		body["other_task_id"] = otherTaskID
	}
	writeJSON(w, status, body)
}

func classifyTaskBranchAttachError(err error) (code string, status int, otherTaskID string) {
	var inUse *store.BranchInUseError
	switch {
	case errors.Is(err, store.ErrInvalidBranch):
		return "invalid_branch", http.StatusBadRequest, ""
	case errors.Is(err, store.ErrTaskTerminal):
		return "task_terminal", http.StatusConflict, ""
	case errors.Is(err, store.ErrWorkOrderClaimed):
		return "work_order_claimed", http.StatusConflict, ""
	case errors.Is(err, store.ErrPullRequestRecorded):
		return "pull_request_recorded", http.StatusConflict, ""
	case errors.Is(err, store.ErrBranchNotAttachable):
		return "branch_not_attachable", http.StatusConflict, ""
	case errors.As(err, &inUse):
		return "branch_in_use", http.StatusConflict, inUse.OtherTaskID
	case errors.Is(err, store.ErrTaskBranchConflict):
		return "branch_in_use", http.StatusConflict, ""
	case errors.Is(err, store.ErrNotFound):
		return "", http.StatusNotFound, ""
	default:
		return "", 0, ""
	}
}

func taskBranchAttachMCPError(err error) error {
	code, status, otherTaskID := classifyTaskBranchAttachError(err)
	if code == "" {
		return err
	}
	if status == http.StatusNotFound {
		return err
	}
	if otherTaskID != "" {
		return fmt.Errorf("branch_in_use: branch already belongs to task %s", otherTaskID)
	}
	return fmt.Errorf("%s: %s", code, err.Error())
}
