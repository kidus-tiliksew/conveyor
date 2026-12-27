package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// CreateMonitorTask is the only monitor-to-task bridge. It deliberately calls
// the same durable intake path as REST and MCP, preserving setup freezing,
// gates, title generation, idempotency, and triage enqueueing (component-monitor-drift).
func (s *Server) CreateMonitorTask(ctx context.Context, request monitor.TaskRequest) (monitor.IntakeResult, error) {
	var result taskCreateResult
	if request.ReuseExistingByKey {
		if existing, found, err := s.Store.GetTaskByIntakeKey(ctx, request.IntakeKey); err != nil {
			return monitor.IntakeResult{}, err
		} else if found {
			result.Task = existing
		}
	}
	if result.Task.ID == "" {
		var err error
		result, err = s.createTaskRecord(ctx, createTaskReq{
			Body: request.Body, Repo: request.Repository, Source: request.Source,
		}, request.IntakeKey, request.Source)
		if err != nil && request.ReuseExistingByKey {
			// A different attempt may have won the unique intake-key race with a
			// different task body. The first task remains the durable authority.
			if existing, found, getErr := s.Store.GetTaskByIntakeKey(ctx, request.IntakeKey); getErr != nil {
				return monitor.IntakeResult{}, getErr
			} else if found {
				result = taskCreateResult{Task: existing}
				err = nil
			}
		}
		if err != nil {
			return monitor.IntakeResult{}, err
		}
	}
	eventKind := "monitor.task_reused"
	if result.Created {
		eventKind = "monitor.task_created"
	}
	_ = s.Store.AppendEvent(ctx, core.Event{
		TaskID: result.Task.ID, Kind: eventKind,
		Payload: core.JSONPayload(map[string]any{
			"workspace_id": result.Task.Workspace, "repository": result.Task.Repo,
			"source": result.Task.Source, "intake_key": request.IntakeKey,
		}),
	})
	if request.Hints != nil {
		_ = s.Store.AppendEvent(ctx, core.Event{
			TaskID: result.Task.ID, Kind: "repository_hints.loaded",
			Payload: core.JSONPayload(map[string]any{
				"path": request.Hints.Path, "revision": request.Hints.Revision,
				"fingerprint": request.Hints.Fingerprint, "authority": "advisory_only",
			}),
		})
	}
	return monitor.IntakeResult{Task: result.Task, Created: result.Created}, nil
}

// defaultMonitorPageLimit is the default page of each monitor history
// and of the open drift (component-monitor-drift; DEC-197).
const defaultMonitorPageLimit = 50

// getMonitorStatus serves GET /v1/monitor. limit and offset bound the
// observations, activity, and open drift, each on its own, with a default page
// of 50. The histories are newest first and drift is oldest first. The body
// carries both history totals, and drift_count and oldest_drift_age cover
// every open record. X-Conveyor-Total carries the observation total, and the
// repository rows are never paged. An invalid page answers 400 before any
// store read, and a store failure answers a generic 500 with no partial body
// (component-monitor-drift; component-http-api; DEC-197).
func (s *Server) getMonitorStatus(w http.ResponseWriter, r *http.Request) {
	if s.Monitor == nil {
		http.Error(w, "monitor is not configured", http.StatusNotImplemented)
		return
	}
	// URL.Query drops a pair it cannot decode, so a malformed limit or offset
	// would read as absent and serve the default page.
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		http.Error(w, "the query must hold valid percent-encoded values", http.StatusBadRequest)
		return
	}
	page, ok := readListPage(w, r, defaultMonitorPageLimit)
	if !ok {
		return
	}
	status, err := s.Monitor.StatusPage(r.Context(), monitor.StatusPageQuery{Limit: page.Limit, Offset: page.Offset})
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	observationsTotal := 0
	if status.ObservationsTotal != nil {
		observationsTotal = *status.ObservationsTotal
	}
	page.writeHeaders(w, observationsTotal)
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) observeMonitorSignal(w http.ResponseWriter, r *http.Request) {
	if s.Monitor == nil {
		http.Error(w, "monitor is not configured", http.StatusNotImplemented)
		return
	}
	var observation monitor.Observation
	reader, err := boundedJSONReader(w, r, taskRouteBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	var raw json.RawMessage
	if err := json.NewDecoder(reader).Decode(&raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A named merge can spare a design its drift, so only the merge step names
	// one, and it calls the monitor without this route. The decoder itself finds
	// the key here, because it also matches other spellings of the field name.
	// The raw value tells a null or a zero apart from a missing key.
	if bytes.HasPrefix(raw, []byte("{")) {
		var submitted struct {
			Cause json.RawMessage `json:"causal_event_id"`
		}
		if err := json.Unmarshal(raw, &submitted); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if submitted.Cause != nil {
			http.Error(w, "Do not submit causal_event_id.", http.StatusBadRequest)
			return
		}
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&observation); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	record, err := s.Monitor.Process(r.Context(), observation)
	if err != nil {
		writeObservationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, record)
}

// writeObservationError answers an error of the monitor's processing. The
// monitor and task intake name their refusals by type. Any other error is a
// failure, whose text stays in the log.
func writeObservationError(w http.ResponseWriter, r *http.Request, err error) {
	var observation *monitor.ObservationRefusal
	var intake *taskCreateError
	status := 0
	switch {
	case errors.Is(err, monitor.ErrUnknownRequirementID):
		status = http.StatusUnprocessableEntity
	case errors.As(err, &observation):
		status = map[monitor.ObservationRefusalReason]int{
			monitor.ObservationInvalid:      http.StatusBadRequest,
			monitor.ObservationOutsideScope: http.StatusUnprocessableEntity,
			monitor.ObservationDisabled:     http.StatusConflict,
		}[observation.Reason]
	case errors.As(err, &intake):
		if intake.cause != nil {
			writeStoreFailure(w, r, intake.cause)
			return
		}
		status = intake.Status
	}
	if status == 0 {
		writeStoreFailure(w, r, err)
		return
	}
	http.Error(w, fmt.Sprintf("observe signal: %v", err), status)
}

func (s *Server) resolveMonitorDrift(w http.ResponseWriter, r *http.Request) {
	if s.Monitor == nil {
		http.Error(w, "monitor is not configured", http.StatusNotImplemented)
		return
	}
	var request struct {
		Outcome       string `json:"outcome"`
		RequirementID string `json:"requirement_id"`
	}
	reader, err := boundedJSONReader(w, r, taskRouteBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	if err := json.NewDecoder(reader).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	driftID, err := url.PathUnescape(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "drift id is not valid path encoding", http.StatusBadRequest)
		return
	}
	drift, err := s.Monitor.Resolve(r.Context(), driftID, request.Outcome, request.RequirementID)
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseNamed(monitor.ErrRequirementIDMissing, http.StatusUnprocessableEntity),
			refuseNamed(monitor.ErrUnknownRequirementID, http.StatusUnprocessableEntity),
			refuseNamed(monitor.ErrRequirementIDInvalid, http.StatusUnprocessableEntity),
			refuseNamed(monitor.ErrRequirementIDNotAllowed, http.StatusUnprocessableEntity),
			refuseTyped[*store.RequirementArchivedError](http.StatusConflict),
			refuseNamed(store.ErrNotFound, http.StatusNotFound),
			refuseNamed(store.ErrRefusal, http.StatusConflict),
		)
		return
	}
	writeJSON(w, http.StatusOK, drift)
}
