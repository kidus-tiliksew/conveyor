package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Server) updateTaskContext(w http.ResponseWriter, r *http.Request) {
	var request store.TaskContextChange
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	updateCtx, outcome := store.WithMutationOutcome(r.Context())
	context, err := s.Store.UpdateTaskContext(updateCtx, chi.URLParam(r, "id"), request)
	// Changing task context is the person's participation in the task, also
	// when only the read after the commit failed. An empty change commits
	// nothing and subscribes nobody (req-operator-notifications AC-5.4;
	// component-operator-notifications invariant 17).
	if outcome.Committed() {
		s.participate(r.Context(), "", chi.URLParam(r, "id"))
	}
	if err != nil {
		var referenceErr *store.TaskContextReferenceError
		var requirementArchived *store.RequirementArchivedError
		var designArchived *store.SystemDesignArchivedError
		switch {
		case errors.As(err, &requirementArchived):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "requirement_archived", "message": requirementArchived.Error()})
		case errors.As(err, &designArchived):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "system_design_archived", "message": designArchived.Error()})
		case errors.As(err, &referenceErr):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_context_reference", "message": referenceErr.Error()})
		case errors.Is(err, store.ErrTaskTerminal):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "task_terminal", "message": "task context can only be changed while the task is open"})
		case errors.Is(err, store.ErrNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		default:
			writeStoreFailure(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, context)
}

func (s *Server) confirmTaskContextProposal(w http.ResponseWriter, r *http.Request) {
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	decideCtx, outcome := store.WithMutationOutcome(r.Context())
	proposal, err := s.Store.ConfirmTaskContextProposal(decideCtx, chi.URLParam(r, "id"), core.TaskContextProposalTargetKind(chi.URLParam(r, "kind")), chi.URLParam(r, "target_id"))
	if err != nil {
		writeTaskContextProposalError(w, r, err)
		return
	}
	// Repeating a decision already recorded commits nothing and subscribes
	// nobody (component-operator-notifications invariant 17).
	if outcome.Committed() {
		s.participate(r.Context(), "", chi.URLParam(r, "id"))
	}
	writeJSON(w, http.StatusOK, proposal)
}

func (s *Server) dismissTaskContextProposal(w http.ResponseWriter, r *http.Request) {
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	decideCtx, outcome := store.WithMutationOutcome(r.Context())
	proposal, err := s.Store.DismissTaskContextProposal(decideCtx, chi.URLParam(r, "id"), core.TaskContextProposalTargetKind(chi.URLParam(r, "kind")), chi.URLParam(r, "target_id"))
	if err != nil {
		writeTaskContextProposalError(w, r, err)
		return
	}
	// Repeating a decision already recorded commits nothing and subscribes
	// nobody (component-operator-notifications invariant 17).
	if outcome.Committed() {
		s.participate(r.Context(), "", chi.URLParam(r, "id"))
	}
	writeJSON(w, http.StatusOK, proposal)
}

func writeTaskContextProposalError(w http.ResponseWriter, r *http.Request, err error) {
	if writeContextArchiveError(w, err) {
		return
	}
	var referenceErr *store.TaskContextReferenceError
	switch {
	case errors.As(err, &referenceErr):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_context_reference", "message": referenceErr.Error()})
	case errors.Is(err, store.ErrTaskTerminal):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "task_terminal", "message": "task context proposals can only be decided while the task is open"})
	case errors.Is(err, store.ErrTaskContextProposalTransition):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "invalid_proposal_transition", "message": err.Error()})
	case errors.Is(err, store.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	default:
		writeStoreFailure(w, r, err)
	}
}

// contextArchiveCode is shared by REST intake, proposal and bundle errors.
// MCP intake carries the same taskCreateError code in its in-band result.
func contextArchiveCode(err error) string {
	var requirement *store.RequirementArchivedError
	var design *store.SystemDesignArchivedError
	switch {
	case errors.As(err, &requirement):
		return "requirement_archived"
	case errors.As(err, &design):
		return "system_design_archived"
	}
	return ""
}

func writeContextArchiveError(w http.ResponseWriter, err error) bool {
	if code := contextArchiveCode(err); code != "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": code, "message": err.Error()})
		return true
	}
	return false
}
