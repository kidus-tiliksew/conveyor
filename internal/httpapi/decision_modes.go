package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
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
		cfg, err := s.decisionModeConfig(r.Context(), scope)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		setting, err := backend.GetDecisionMode(r.Context(), decisionModeTarget(r, scope))
		if err != nil {
			writeDecisionModeError(w, r, scope, err)
			return
		}
		writeJSON(w, http.StatusOK, newDecisionModeView(scope, setting, cfg))
	}
}

// decisionModeView is one level's setting. A workspace and a crate also state
// what a new task there takes for each approval that its request leaves out. A
// task states none, because it keeps the approvals it was created with.
type decisionModeView struct {
	store.DecisionModeSetting
	TaskDefaults *store.TaskApprovalDefaults `json:"task_defaults,omitempty"`
}

// decisionModeConfig reads the configuration behind the defaults. A write reads
// it first, so a failed read never hides a mode that was saved.
func (s *Server) decisionModeConfig(ctx context.Context, scope store.DecisionModeScope) (*config.Config, error) {
	if scope == store.DecisionModeTask || s.ConfigProvider == nil {
		return nil, nil
	}
	return s.ConfigProvider(ctx)
}

// newDecisionModeView derives the defaults from the same mode that it serves,
// so one answer never mixes two of them.
func newDecisionModeView(scope store.DecisionModeScope, setting store.DecisionModeSetting, cfg *config.Config) decisionModeView {
	view := decisionModeView{DecisionModeSetting: setting}
	if scope != store.DecisionModeTask {
		defaults := store.TaskApprovalDefaultsFor(cfg, setting.EffectiveMode)
		view.TaskDefaults = &defaults
	}
	return view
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
		cfg, err := s.decisionModeConfig(r.Context(), scope)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		setting, err := backend.SetDecisionMode(r.Context(), decisionModeTarget(r, scope), mode)
		if err != nil {
			writeDecisionModeError(w, r, scope, err)
			return
		}
		writeJSON(w, http.StatusOK, newDecisionModeView(scope, setting, cfg))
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
