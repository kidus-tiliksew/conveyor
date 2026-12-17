package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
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
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
	task, err := taskops.New(s.Store).AdjudicateFindings(r.Context(), taskID, request.Adjudications, request.ApproveIfCleared)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if errors.Is(err, store.ErrRefusal) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if task.State == core.TaskQueued && s.OnCreate != nil {
		s.OnCreate(r.Context(), task.ID)
	}
	entries, _ := s.Store.ListTaskFindings(r.Context(), taskID)
	s.writeTaskJSON(w, r, http.StatusOK, map[string]any{
		"task":     task,
		"findings": entries,
	})
}
