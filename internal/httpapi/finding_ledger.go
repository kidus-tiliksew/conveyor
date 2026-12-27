package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func (s *Server) listTaskFindings(w http.ResponseWriter, r *http.Request) {
	if s.Store == nil {
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.Store.ListTaskFindings(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeStoreFailure(w, r, err)
		return
	}
	if entries == nil {
		entries = []core.FindingLedgerEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"findings": entries})
}

func (s *Server) adjudicateTaskFindings(w http.ResponseWriter, r *http.Request) {
	if s.Store == nil {
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	var request struct {
		Adjudications    []core.FindingAdjudication `json:"adjudications"`
		ApproveIfCleared bool                       `json:"approve_if_cleared"`
	}
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	taskID := chi.URLParam(r, "id")
	var (
		task    core.Task
		entries []core.FindingLedgerEntry
		err     error
	)
	retryClearedApproval := false
	if len(request.Adjudications) == 0 && request.ApproveIfCleared {
		task, err = s.Store.GetTask(r.Context(), taskID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
		if err = store.ValidateAdjudicationTask(task); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		entries, err = s.Store.ListTaskFindings(r.Context(), taskID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
		hasOperatorDecided := false
		for _, entry := range entries {
			if entry.Status == core.FindingLedgerOperatorDecided {
				hasOperatorDecided = true
				break
			}
		}
		retryClearedApproval = hasOperatorDecided && !store.HasDisputedFindings(entries) && !store.HasUnresolvedBlockingFindings(entries)
	}
	if !retryClearedApproval {
		task, err = taskops.New(s.Store).AdjudicateFindings(r.Context(), taskID, request.Adjudications, request.ApproveIfCleared)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			if errors.Is(err, store.ErrRefusal) || isOperationRefusal(err) {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
		entries, err = s.Store.ListTaskFindings(r.Context(), taskID)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
	}
	if request.ApproveIfCleared && !store.HasDisputedFindings(entries) && !store.HasUnresolvedBlockingFindings(entries) && task.State == core.TaskAwaiting {
		if s.OnIntervention != nil {
			latestJob, hasJob, jobErr := s.Store.GetLatestJob(r.Context(), taskID)
			if jobErr != nil {
				writeStoreFailure(w, r, jobErr)
				return
			}
			jobID := ""
			if hasJob {
				jobID = latestJob.ID
			}
			intervention := core.Intervention{
				TaskID:     taskID,
				JobID:      jobID,
				Action:     core.InterventionApprove,
				ReasonCode: "finding_adjudication",
			}
			if intErr := s.OnIntervention(r.Context(), task, latestJob, intervention); intErr != nil {
				var interventionCommitted *dispatch.InterventionCommittedError
				if errors.As(intErr, &interventionCommitted) {
					s.participate(r.Context(), task.Workspace, taskID)
				}
				var invalidTransition *core.ErrInvalidTransition
				switch {
				case errors.Is(intErr, store.ErrApproveWithoutReview):
					writeApproveWithoutReview(w)
				case errors.As(intErr, &invalidTransition), errors.Is(intErr, dispatch.ErrReviewedHeadUnavailable), isOperationRefusal(intErr):
					http.Error(w, intErr.Error(), http.StatusConflict)
				case github.ErrorCategory(intErr) != "" && !errors.Is(intErr, store.ErrBackendOperation):
					http.Error(w, intErr.Error(), http.StatusInternalServerError)
				default:
					writeStoreFailure(w, r, intErr)
				}
				return
			}
			if recErr := s.Store.CreateIntervention(r.Context(), intervention); recErr != nil {
				writeStoreFailure(w, r, recErr)
				return
			}
			s.participate(r.Context(), task.Workspace, taskID)
			task, err = s.Store.GetTask(r.Context(), taskID)
			if err != nil {
				writeStoreFailure(w, r, err)
				return
			}
		} else {
			if refErr := store.UnreviewedApproveRefusal(r.Context(), s.Store, task); refErr != nil {
				if errors.Is(refErr, store.ErrApproveWithoutReview) {
					writeApproveWithoutReview(w)
					return
				}
				writeStoreFailure(w, r, refErr)
				return
			}
			head := task.ReviewedHeadSHA
			outcome, perfErr := taskops.New(s.Store).Perform(r.Context(), taskID, taskops.Command{Kind: core.TaskInterventionApproveReview})
			if perfErr != nil {
				var invalidTransition *core.ErrInvalidTransition
				if errors.As(perfErr, &invalidTransition) || errors.Is(perfErr, store.ErrRefusal) || isOperationRefusal(perfErr) {
					http.Error(w, perfErr.Error(), http.StatusConflict)
					return
				}
				writeStoreFailure(w, r, perfErr)
				return
			}
			task = outcome.Task
			if head != "" {
				if bindErr := s.Store.BindTaskApproval(r.Context(), taskID, head); bindErr != nil {
					writeStoreFailure(w, r, bindErr)
					return
				}
				task, err = s.Store.GetTask(r.Context(), taskID)
				if err != nil {
					writeStoreFailure(w, r, err)
					return
				}
			}
		}
	}
	if task.State == core.TaskQueued && s.OnCreate != nil {
		s.OnCreate(r.Context(), task.ID)
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, map[string]any{
		"task":     task,
		"findings": entries,
	})
}
