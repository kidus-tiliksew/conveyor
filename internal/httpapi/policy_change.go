package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Server) changeTaskPolicy(w http.ResponseWriter, r *http.Request) {
	var input struct {
		PlanState                *string           `json:"plan_state"`
		VerifyStage              *bool             `json:"verify_stage"`
		StageTimeouts            map[string]string `json:"stage_timeouts"`
		ReviewDistinctModels     *bool             `json:"review_distinct_models"`
		LaterRoundReview         *string           `json:"later_round_review"`
		MaxBounces               *int              `json:"max_bounces"`
		RefreshReview            *string           `json:"refresh_review"`
		ReviewMinSeats           *int              `json:"review_min_seats"`
		AdvisoryPolishSkipReview *bool             `json:"advisory_polish_skip_review"`
		AdvisoryPolishMaxLines   *int              `json:"advisory_polish_max_lines"`
		Reason                   string            `json:"reason"`
		RequestID                string            `json:"request_id"`
	}
	body, err := readBoundedBody(w, r, 16384)
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected one policy object"})
		return
	}
	// later_round_review, max_bounces, refresh_review, and review_min_seats
	// update the task's frozen policy without moving stages or mutating
	// in-flight rounds (feature-delta-review-rounds DR-6).
	policy := store.TaskPolicyChange{
		VerifyStage:              input.VerifyStage,
		StageTimeouts:            input.StageTimeouts,
		ReviewDistinctModels:     input.ReviewDistinctModels,
		LaterRoundReview:         input.LaterRoundReview,
		MaxBounces:               input.MaxBounces,
		RefreshReview:            input.RefreshReview,
		ReviewMinSeats:           input.ReviewMinSeats,
		AdvisoryPolishSkipReview: input.AdvisoryPolishSkipReview,
		AdvisoryPolishMaxLines:   input.AdvisoryPolishMaxLines,
	}
	// plan_state is needed or not_required and travels alone; Validate
	// answers any other value or any other policy field with 400
	// (component-plan-state invariant 4; component-task-lifecycle
	// invariant 44).
	if input.PlanState != nil {
		state := core.PlanState(strings.TrimSpace(*input.PlanState))
		policy.PlanState = &state
	}
	if err := policy.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(input.RequestID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nonblank request_id is required"})
		return
	}
	if policy.PlanState == nil && strings.TrimSpace(input.Reason) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nonblank reason is required unless plan_state is the change"})
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	result, err := s.WorkOrders.ChangeTaskPolicy(r.Context(), chi.URLParam(r, "id"), input.Reason, input.RequestID, policy)
	if err != nil {
		if !isOperationRefusal(err) {
			writeStoreFailure(w, r, err)
			return
		}
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrSetupChangeConflict) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	// Changing the task's policy is the person's participation in the task
	// (req-operator-notifications AC-5.4).
	s.participate(r.Context(), "", chi.URLParam(r, "id"))
	s.writeTaskJSON(w, r, http.StatusOK, result)
}
