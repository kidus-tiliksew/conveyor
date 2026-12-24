package httpapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// retryVerificationDeliveries starts a new round for every failed verification
// summary of the task. The body holds only the request ID: Conveyor sends the
// summary it already stored to the pull request it already recorded, and the
// recorded person is the signed-in caller.
func (s *Server) retryVerificationDeliveries(w http.ResponseWriter, r *http.Request) {
	var request struct {
		RequestID string `json:"request_id"`
	}
	if err := decodeOptionalBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if request.RequestID == "" {
		request.RequestID = r.Header.Get("X-Idempotency-Key")
	}
	requestID := strings.TrimSpace(request.RequestID)
	if requestID == "" {
		http.Error(w, "verification summary retry request_id is required", http.StatusBadRequest)
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	taskID := chi.URLParam(r, "id")
	ids, err := store.RetryVerificationDeliveries(r.Context(), s.Store, taskID, requestID)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "task not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeOperationError(w, r, err, http.StatusConflict)
		return
	}
	// Retrying a summary is the person's participation in the task.
	s.participate(r.Context(), "", taskID)
	writeJSON(w, http.StatusOK, map[string]any{"task_id": taskID, "delivery_ids": ids})
}
