package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// decisionModeBodyLimit bounds the one short field of a write.
const decisionModeBodyLimit = 1024

func (s *Server) decisionModeStore(w http.ResponseWriter) (store.DecisionModeStore, bool) {
	backend, ok := s.Store.(store.DecisionModeStore)
	if !ok {
		http.Error(w, "decision modes are not available on this store", http.StatusNotImplemented)
	}
	return backend, ok
}

func decisionModeTarget(r *http.Request, scope store.DecisionModeScope) store.DecisionModeTarget {
	param := "id"
	if scope == store.DecisionModeWorkspace {
		param = "workspace_id"
	}
	return store.DecisionModeTarget{Scope: scope, ID: chi.URLParam(r, param)}
}

func (s *Server) getDecisionMode(scope store.DecisionModeScope) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		backend, ok := s.decisionModeStore(w)
		if !ok {
			return
		}
		setting, err := backend.GetDecisionMode(r.Context(), decisionModeTarget(r, scope))
		if err != nil {
			writeDecisionModeError(w, r, scope, err)
			return
		}
		writeJSON(w, http.StatusOK, setting)
	}
}

func (s *Server) putDecisionMode(scope store.DecisionModeScope) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The person's own credential is the whole authority for this act. A
		// request that also names a work order or a session asks to act for an
		// agent, so any query field but the workspace is refused.
		for name := range r.URL.Query() {
			if name != "workspace_id" {
				writeDecisionModeInvalid(w, name+" is not a field of this request")
				return
			}
		}
		raw, err := readBoundedBody(w, r, decisionModeBodyLimit)
		if err != nil {
			writeBodyDecodeError(w, err)
			return
		}
		mode, problem := parseDecisionMode(raw)
		if problem != "" {
			writeDecisionModeInvalid(w, problem)
			return
		}
		backend, ok := s.decisionModeStore(w)
		if !ok {
			return
		}
		setting, err := backend.SetDecisionMode(r.Context(), decisionModeTarget(r, scope), mode)
		if err != nil {
			writeDecisionModeError(w, r, scope, err)
			return
		}
		writeJSON(w, http.StatusOK, setting)
	}
}

// parseDecisionMode reads a body that holds exactly one mode field. A null mode
// is the empty mode, which clears a level. An empty string is refused, so it
// never reads as a clear.
func parseDecisionMode(raw []byte) (mode core.DecisionMode, problem string) {
	fields, duplicate, err := strictEnvironmentObject(raw)
	if err != nil {
		return "", "The body must be one JSON object."
	}
	if duplicate != "" {
		return "", duplicate + " appears more than once"
	}
	for name := range fields {
		if name != "mode" {
			return "", name + " is not a field of this request"
		}
	}
	value, present := fields["mode"]
	if !present {
		return "", "mode is required"
	}
	if environmentNull(value) {
		return "", ""
	}
	if json.Unmarshal(value, &mode) != nil || mode == "" {
		return "", decisionModeChoices
	}
	return mode, ""
}

const decisionModeChoices = "mode must be ask, auto, or product_only. A crate or a task also takes null."

func writeDecisionModeInvalid(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_decision_mode", "message": message})
}

func writeDecisionModeError(w http.ResponseWriter, r *http.Request, scope store.DecisionModeScope, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": string(scope) + "_not_found", "message": "The " + string(scope) + " was not found."})
	case errors.Is(err, store.ErrDecisionModeInvalid):
		writeDecisionModeInvalid(w, decisionModeChoices)
	case errors.Is(err, store.ErrDecisionModeActor):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "person_required", "message": "Only a person can change a decision mode."})
	default:
		writeStoreFailure(w, r, err)
	}
}
