package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// staleContextBodyLimit bounds the two small stale-context request bodies.
const staleContextBodyLimit = 4 << 10

// decodeStrictStaleBody reads exactly one JSON object with no unknown member,
// so a body that names a work order or a session is refused.
func decodeStrictStaleBody(w http.ResponseWriter, r *http.Request, target any) bool {
	body, err := readBoundedBody(w, r, staleContextBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
		return false
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected one JSON object"})
		return false
	}
	return true
}

// getStaleContextPolicy is GET /v1/workspaces/{workspace_id}/stale-context-policy.
// A workspace that never set one reads warn.
func (s *Server) getStaleContextPolicy(w http.ResponseWriter, r *http.Request) {
	setting, err := s.Store.GetStaleContextPolicy(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, setting)
}

// putStaleContextPolicy is PUT /v1/workspaces/{workspace_id}/stale-context-policy
// under manage_workspace. Its strict body is {policy}, warn or block. The
// store records who changed it. The setting applies to every member and
// non-member alike, and no crate changes it.
func (s *Server) putStaleContextPolicy(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Policy string `json:"policy"`
	}
	if !decodeStrictStaleBody(w, r, &input) {
		return
	}
	policy, ok := core.ParseStaleContextPolicy(input.Policy)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_input", "message": "policy must be warn or block"})
		return
	}
	setting, err := s.Store.SetStaleContextPolicy(r.Context(), policy)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, setting)
}

// acknowledgeStaleContext is POST /v1/tasks/{id}/ack-stale under
// operate_gates. Its strict body is {revision}, the revision the person read.
// The route admits only a person's own credential, so an executor, a
// Companion, or a claim-bound delivery route never reaches it, and no agent
// tool calls it. The store rechecks the task and the changes in the task
// transaction and refuses an older revision without changing anything.
func (s *Server) acknowledgeStaleContext(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Revision string `json:"revision"`
	}
	if !decodeStrictStaleBody(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.Revision) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_input", "message": "revision is required. Read the task and send its stale_context.revision."})
		return
	}
	result, err := s.Store.AcknowledgeStaleContext(r.Context(), chi.URLParam(r, "id"), input.Revision)
	if err != nil {
		if writeTypedRefusal(w, err, http.StatusConflict) {
			return
		}
		writeTaskReadFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// taskStaleContext reads one task's current stale context and, when a
// delivery claim ended detection, the difference that claim saw.
func (s *Server) taskStaleContext(ctx context.Context, taskID string) (*core.StaleContext, *core.StaleContextClaim, error) {
	found, err := s.Store.StaleContextForTasks(ctx, []string{taskID})
	if err != nil {
		return nil, nil, err
	}
	if stale, ok := found[taskID]; ok {
		return &stale, nil, nil
	}
	record, saved, err := s.Store.StaleContextClaim(ctx, taskID)
	if err != nil || !saved {
		return nil, nil, err
	}
	return nil, &record, nil
}

// staleContextByTask reads the current stale context of a page of tasks in
// one store call.
func (s *Server) staleContextByTask(ctx context.Context, tasks []core.Task) (map[string]core.StaleContext, error) {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if !core.TaskTerminal(task.State) {
			ids = append(ids, task.ID)
		}
	}
	if len(ids) == 0 {
		return map[string]core.StaleContext{}, nil
	}
	return s.Store.StaleContextForTasks(ctx, ids)
}

// parseStaleFilter reads the stale query member, which takes true or false.
func parseStaleFilter(value string) (bool, error) {
	switch strings.TrimSpace(value) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, errors.New("invalid stale value: use true or false")
}
