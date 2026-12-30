package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const interviewBuildStaleMessage = "The interview, its review, or the workspace changed after you read this review. This request changed nothing. Read the review again and check it before you build."

// interviewBuildView is either the review of a draft or the result of its one
// Build.
type interviewBuildView struct {
	Status string                      `json:"status"`
	Review *store.InterviewBuildReview `json:"review"`
	Result *store.InterviewBuildResult `json:"result"`
}

func (s *Server) interviewBuildStore() (store.InterviewBuildStore, error) {
	backend, ok := s.Store.(store.InterviewBuildStore)
	if !ok || s.ConfigStore == nil || s.ConfigProvider == nil {
		return nil, errInterviewsUnavailable
	}
	return backend, nil
}

// interviewBuildAuthority reads the settings version before the settings. When
// the Build then finds the same version, these settings are the stored ones.
func (s *Server) interviewBuildAuthority(ctx context.Context) (store.InterviewBuildAuthority, error) {
	current, err := s.ConfigStore.WorkspaceConfig(ctx)
	if err != nil {
		return store.InterviewBuildAuthority{}, err
	}
	settings, err := s.ConfigProvider(ctx)
	if err == nil && settings == nil {
		err = errNoWorkspaceConfiguration
	}
	return store.InterviewBuildAuthority{ConfigVersion: current.Version, Settings: settings}, err
}

func (s *Server) getInterviewBuild(w http.ResponseWriter, r *http.Request) {
	view, err := s.readInterviewBuild(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeInterviewBuildError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) readInterviewBuild(ctx context.Context, id string) (interviewBuildView, error) {
	backend, err := s.interviewBuildStore()
	if err != nil {
		return interviewBuildView{}, err
	}
	interview, err := s.readInterview(ctx, id)
	if err != nil {
		return interviewBuildView{}, err
	}
	result, err := backend.GetInterviewBuild(ctx, id)
	if err == nil {
		return interviewBuildView{Status: "built", Result: &result}, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return interviewBuildView{}, err
	}
	authority, err := s.interviewBuildAuthority(ctx)
	if err != nil {
		return interviewBuildView{}, err
	}
	modes, ok := s.Store.(store.DecisionModeStore)
	if !ok {
		return interviewBuildView{}, errInterviewsUnavailable
	}
	setting, err := modes.GetDecisionMode(ctx, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: interview.WorkspaceID})
	if err != nil {
		return interviewBuildView{}, err
	}
	authority.WorkspaceMode = setting.EffectiveMode
	review, err := store.ReviewInterviewBuild(interview.Interview, authority)
	return interviewBuildView{Status: "review", Review: &review}, err
}

func (s *Server) postInterviewBuild(w http.ResponseWriter, r *http.Request) {
	// The person's own credential is the whole authority for this act. A request
	// that also names a work order or a session asks to act for an agent.
	for name := range r.URL.Query() {
		if name != "workspace_id" {
			writeInterviewBuildError(w, r, interviewArgumentError("the request takes no query field"))
			return
		}
	}
	fields, ok := interviewBody(w, r, "expected_revision", "review_digest", "requirement_refs", "decision_refs", "human_reviewed_decision_ids", "mode")
	if !ok {
		return
	}
	request, err := parseInterviewBuildRequest(fields)
	if err != nil {
		writeInterviewBuildError(w, r, err)
		return
	}
	request.InterviewID = chi.URLParam(r, "id")
	result, replayed, err := s.buildInterview(r.Context(), request)
	if err != nil {
		writeInterviewBuildError(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, interviewBuildView{Status: "built", Result: &result})
}

func (s *Server) buildInterview(ctx context.Context, request store.InterviewBuildRequest) (store.InterviewBuildResult, bool, error) {
	backend, err := s.interviewBuildStore()
	if err != nil {
		return store.InterviewBuildResult{}, false, err
	}
	authority, err := s.interviewBuildAuthority(ctx)
	if err != nil {
		return store.InterviewBuildResult{}, false, err
	}
	credential, _ := store.CredentialFromContext(ctx)
	request.UserID, request.ConfigVersion, request.Settings = credential.OwnerUserID, authority.ConfigVersion, authority.Settings
	result, replayed, err := backend.BuildInterview(ctx, request)
	if err != nil || replayed {
		return result, replayed, err
	}
	// The Build committed. These steps follow every new task and cannot undo it.
	workspace, _ := store.WorkspaceFromContext(ctx)
	for _, task := range result.Tasks {
		s.subscribeCreated(ctx, workspace, core.Task{ID: task.TaskID, Workspace: workspace})
	}
	if s.OnCreate != nil {
		for _, task := range result.Tasks {
			s.OnCreate(ctx, task.TaskID)
		}
	}
	if result.CrateID != "" {
		s.startCrateBriefingAfterJoin(ctx, result.CrateID)
	}
	return result, false, nil
}

func parseInterviewBuildRequest(fields map[string]json.RawMessage) (store.InterviewBuildRequest, error) {
	var request store.InterviewBuildRequest
	var err error
	if request.ExpectedRevision, err = exactWholeNumber("expected_revision", fields["expected_revision"], 1, math.MaxInt64); err != nil {
		return request, err
	}
	if json.Unmarshal(fields["review_digest"], &request.ReviewDigest) != nil || request.ReviewDigest == "" || len(request.ReviewDigest) > 128 {
		return request, interviewArgumentError("review_digest must be the digest of a review")
	}
	for _, list := range []struct {
		name   string
		target *[]string
		limit  int
	}{
		{"requirement_refs", &request.RequirementRefs, core.InterviewMaxRequirements},
		{"decision_refs", &request.DecisionRefs, core.InterviewMaxDecisions},
		{"human_reviewed_decision_ids", &request.HumanReviewedDecisionIDs, core.InterviewMaxDecisions},
	} {
		var values []*string
		if json.Unmarshal(fields[list.name], &values) != nil || values == nil || len(values) > list.limit {
			return request, interviewArgumentError(fmt.Sprintf("%s must be a list of at most %d texts", list.name, list.limit))
		}
		*list.target = []string{}
		for _, value := range values {
			if value == nil || *value == "" || len(*value) > 128 {
				return request, interviewArgumentError(fmt.Sprintf("%s must hold texts of 1 to 128 bytes", list.name))
			}
			*list.target = append(*list.target, *value)
		}
	}
	if environmentNull(fields["mode"]) {
		return request, nil
	}
	mode, duplicate, err := strictEnvironmentObject(fields["mode"])
	var proposal core.InterviewModeProposal
	if err != nil || duplicate != "" || len(mode) != 2 || json.Unmarshal(mode["mode"], &proposal.Mode) != nil || json.Unmarshal(mode["scope"], &proposal.Scope) != nil {
		return request, interviewArgumentError("mode must be null or hold exactly mode and scope")
	}
	request.Mode = &proposal
	return request, nil
}

func writeInterviewBuildError(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *store.InterviewBuildInvalidError
	switch {
	case errors.As(err, &invalid):
		status := http.StatusConflict
		if invalid.Code == store.InterviewBuildBadReferences || invalid.Code == store.InterviewBuildBadMode {
			status = http.StatusBadRequest
		}
		problems := invalid.Problems
		if problems == nil {
			problems = []store.InterviewBuildProblem{}
		}
		writeJSON(w, status, map[string]any{"error": invalid.Code, "message": invalid.Message + " This request changed nothing.", "problems": problems})
	case errors.Is(err, store.ErrInterviewBuildStale), isInterviewBuildCollision(err):
		writeInterviewRefusal(w, http.StatusConflict, "interview_build_stale", interviewBuildStaleMessage)
	case errors.Is(err, store.ErrInterviewBuildActor):
		// The person lost the role after the route checked it, so the answer is
		// the one that the route gives without the role.
		writeWorkspaceNotFound(w)
	default:
		writeInterviewError(w, r, err)
	}
}

// isInterviewBuildCollision reports a document that took a reviewed ID or slug
// after the review was read.
func isInterviewBuildCollision(err error) bool {
	var exists *store.RequirementExistsError
	return errors.As(err, &exists) || errors.Is(err, store.ErrRequirementSlugConflict)
}
