package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Server) mountVerificationKitChangeRoutes(r chi.Router) {
	const base = "/workspaces/{workspace_id}/tasks/{task_id}/verification-kit-changes"
	view := r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace))
	view.Get(base, s.getVerificationKitChanges)
	view.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post(base+"/approval", s.approveVerificationKitChanges)
	view.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post(base+"/rejection", s.rejectVerificationKitChanges)
}

// kitChangeTask reads the route's task. A task of another workspace reads as
// missing.
func (s *Server) kitChangeTask(w http.ResponseWriter, r *http.Request) (core.Task, bool) {
	task, err := s.Store.GetTask(r.Context(), chi.URLParam(r, "task_id"))
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return core.Task{}, false
	}
	if workspace, scoped := store.WorkspaceFromContext(r.Context()); !scoped || task.Workspace != workspace {
		http.Error(w, "task not found", http.StatusNotFound)
		return core.Task{}, false
	}
	return task, true
}

// getVerificationKitChanges answers how the task's pull request changes
// approved kits now. Missing GitHub evidence is a state of a 200 answer, so a
// person sees why the merge is held.
func (s *Server) getVerificationKitChanges(w http.ResponseWriter, r *http.Request) {
	if s.OnReadKitChanges == nil {
		http.Error(w, "verification kit changes are not configured", http.StatusNotImplemented)
		return
	}
	task, ok := s.kitChangeTask(w, r)
	if !ok {
		return
	}
	changes, err := s.OnReadKitChanges(r.Context(), task)
	if err != nil {
		writeKitChangeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, changes)
}

// kitChangeDecision reads one decision on the change that the request names.
// The person comes from the credential alone. A request that also names a work
// order, a session or a claim asks to act for an agent, so it is refused.
func (s *Server) kitChangeDecision(w http.ResponseWriter, r *http.Request, want string, required []string, optional ...string) (dispatch.VerificationKitChangeDecision, bool) {
	none := dispatch.VerificationKitChangeDecision{}
	if len(r.Header.Values("X-Conveyor-Client-Token")) > 0 {
		writeKitProposalError(w, r, refuseKitProposal(http.StatusForbidden, "person_required", "A work-order session cannot %s a change to an approved verification kit.", want))
		return none, false
	}
	fields, err := kitProposalBody(w, r, append([]string{"decision", "base_sha", "head_sha", "change_digest"}, required...), optional...)
	if err != nil {
		writeKitProposalBodyError(w, r, err)
		return none, false
	}
	if fields["decision"] != want {
		writeKitProposalError(w, r, refuseKitProposal(http.StatusBadRequest, "invalid_request", "decision must be %s", want))
		return none, false
	}
	redactor, err := s.mcpReadRedactor(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return none, false
	}
	reason, _ := redactor.Redact(fields["reason"])
	return dispatch.VerificationKitChangeDecision{BaseSHA: fields["base_sha"], HeadSHA: fields["head_sha"], ChangeDigest: fields["change_digest"], Reason: reason}, true
}

// approveVerificationKitChanges records a person's approval of the change that
// the request names.
func (s *Server) approveVerificationKitChanges(w http.ResponseWriter, r *http.Request) {
	if s.OnApproveKitChanges == nil {
		http.Error(w, "verification kit changes are not configured", http.StatusNotImplemented)
		return
	}
	decision, ok := s.kitChangeDecision(w, r, "approve", nil, "reason")
	if !ok {
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	task, ok := s.kitChangeTask(w, r)
	if !ok {
		return
	}
	changes, err := s.OnApproveKitChanges(r.Context(), task, decision)
	if err != nil {
		writeKitChangeError(w, r, err)
		return
	}
	s.kitChangeDecided(r, task)
	writeJSON(w, http.StatusOK, changes)
}

// rejectVerificationKitChanges sends the task back to the agent with the
// person's reason. The reason is required, because it is all that the agent
// learns about the refusal.
func (s *Server) rejectVerificationKitChanges(w http.ResponseWriter, r *http.Request) {
	if s.OnRejectKitChanges == nil {
		http.Error(w, "verification kit changes are not configured", http.StatusNotImplemented)
		return
	}
	decision, ok := s.kitChangeDecision(w, r, "reject", []string{"reason"})
	if !ok {
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	task, ok := s.kitChangeTask(w, r)
	if !ok {
		return
	}
	updated, err := s.OnRejectKitChanges(r.Context(), task, decision)
	if err != nil {
		writeKitChangeError(w, r, err)
		return
	}
	s.kitChangeDecided(r, task)
	// A durable store queued the next work order with the decision. The
	// volatile one needs the wakeup.
	if updated.State == core.TaskQueued && !s.Store.IsDurable() && s.OnCreate != nil {
		s.OnCreate(r.Context(), task.ID)
	}
	s.writeRedactedTaskJSON(w, r, http.StatusAccepted, map[string]any{"task": updated, "feedback": decision.Reason})
}

// kitChangeDecided records who took part and drops the readiness that a reader
// last saw, because it still says that the merge is held.
func (s *Server) kitChangeDecided(r *http.Request, task core.Task) {
	s.participate(r.Context(), task.Workspace, task.ID)
	s.mergeReadiness.forget(r.Context(), task.ID)
}

func writeKitChangeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrVerificationKitChangeActor) {
		writeKitProposalError(w, r, refuseKitProposal(http.StatusForbidden, "person_required", "Only a person can decide a change to an approved verification kit."))
		return
	}
	if errors.Is(err, store.ErrVerificationKitProposalInvalid) {
		writeKitProposalError(w, r, err)
		return
	}
	if writeTypedRefusal(w, err, http.StatusConflict) {
		return
	}
	writeStoreFailure(w, r, err)
}
