package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

var (
	environmentProposalFields = []string{"request_id", "kind", "environment_id", "payload"}
	// environmentProposalPayloadFields lists what each kind takes. The automatic
	// fix policy and a key value are in no list, so no proposal can hold them.
	environmentProposalPayloadFields = map[store.EnvironmentProposalKind][]string{
		store.EnvironmentProposalCreate:    environmentPatchFields,
		store.EnvironmentProposalUpdate:    environmentPatchFields,
		store.EnvironmentProposalIssueKey:  {"label"},
		store.EnvironmentProposalRevokeKey: {"key_id"},
		store.EnvironmentProposalPipeline:  {"repository", "pipeline", "config_references"},
		store.EnvironmentProposalWatcher:   {"repository", "service", "config_references"},
	}
)

func (s *Server) environmentProposalStore(w http.ResponseWriter) (store.EnvironmentProposalStore, bool) {
	backend, ok := s.Store.(store.EnvironmentProposalStore)
	if !ok {
		http.Error(w, "environment proposals are not available on this store", http.StatusNotImplemented)
	}
	return backend, ok
}

// environmentProposalInput reads one request for both transports. It refuses an
// unknown or repeated field, and no refusal repeats a value or a field name of
// the payload.
func environmentProposalInput(fields map[string]json.RawMessage) (store.EnvironmentProposalInput, error) {
	var in store.EnvironmentProposalInput
	text := func(from map[string]json.RawMessage, name string, target *string, required bool) error {
		raw, present := from[name]
		if !present {
			if required {
				return environmentFieldRefusal(name, name+" is required")
			}
			return nil
		}
		return environmentValue(raw, name, "a string", target)
	}
	var kind string
	for _, field := range []struct {
		name     string
		target   *string
		required bool
	}{{"request_id", &in.RequestID, true}, {"kind", &kind, true}, {"environment_id", &in.EnvironmentID, false}} {
		if err := text(fields, field.name, field.target, field.required); err != nil {
			return in, err
		}
	}
	in.Kind = store.EnvironmentProposalKind(kind)
	allowed, known := environmentProposalPayloadFields[in.Kind]
	if !known {
		return in, environmentFieldRefusal("kind", "kind must be create_environment, update_environment, issue_key, revoke_key, deploy_pipeline, or watcher_binding")
	}
	raw, present := fields["payload"]
	if !present {
		return in, environmentFieldRefusal("payload", "payload is required")
	}
	payload, duplicate, err := strictEnvironmentObject(raw)
	if err != nil {
		return in, environmentFieldRefusal("payload", "payload must be a JSON object")
	}
	if duplicate != "" {
		return in, environmentFieldRefusal("payload", "payload holds a field more than once")
	}
	for name := range payload {
		if !slices.Contains(allowed, name) {
			return in, environmentFieldRefusal("payload", "payload holds a field that this kind does not take")
		}
	}
	switch in.Kind {
	case store.EnvironmentProposalCreate, store.EnvironmentProposalUpdate:
		patch, err := environmentPatchFrom(payload)
		if err != nil {
			return in, err
		}
		in.Payload = store.EnvironmentProposalPayloadFromPatch(patch)
		return in, nil
	case store.EnvironmentProposalIssueKey:
		return in, text(payload, "label", &in.Payload.Label, true)
	case store.EnvironmentProposalRevokeKey:
		return in, text(payload, "key_id", &in.Payload.KeyID, true)
	}
	if err := text(payload, "repository", &in.Payload.Repository, true); err != nil {
		return in, err
	}
	if in.Kind == store.EnvironmentProposalPipeline {
		err = text(payload, "pipeline", &in.Payload.Pipeline, true)
	} else {
		err = text(payload, "service", &in.Payload.Service, true)
	}
	if references, present := payload["config_references"]; present && err == nil {
		in.Payload.ConfigReferences, err = environmentTextsValue(references, "config_references")
	}
	return in, err
}

// postEnvironmentProposal serves POST /v1/environment-proposals. It stores a
// pending proposal and changes no environment, whoever sends it.
func (s *Server) postEnvironmentProposal(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.environmentProposalStore(w)
	if !ok {
		return
	}
	fields, ok := decodeEnvironmentObject(w, r, environmentProposalFields...)
	if !ok {
		return
	}
	in, err := environmentProposalInput(fields)
	if err != nil {
		writeEnvironmentProposalError(w, r, err)
		return
	}
	proposal, created, err := backend.CreateEnvironmentProposal(r.Context(), in)
	if err != nil {
		writeEnvironmentProposalError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, proposal)
}

func (s *Server) listEnvironmentProposals(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.environmentProposalStore(w)
	if !ok {
		return
	}
	for name, values := range r.URL.Query() {
		if !slices.Contains([]string{"state", "limit", "offset", "workspace_id"}, name) || len(values) != 1 {
			writeEnvironmentProposalError(w, r, environmentFieldRefusal("query", "the query takes state, limit, and offset, each once"))
			return
		}
	}
	query := store.EnvironmentProposalQuery{State: store.EnvironmentProposalState(r.URL.Query().Get("state"))}
	if query.State != "" && !query.State.Known() {
		writeEnvironmentProposalError(w, r, environmentFieldRefusal("state", "state must be pending, approved, or rejected"))
		return
	}
	var err error
	if query.Limit, query.Offset, err = interviewPageQuery(r); err != nil {
		writeEnvironmentProposalError(w, r, environmentFieldRefusal("query", "limit must be a whole number from 1 to 100, and offset a whole number from 0"))
		return
	}
	page, err := backend.ListEnvironmentProposals(r.Context(), query)
	if err != nil {
		writeEnvironmentProposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		store.EnvironmentProposalPage
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	}{page, query.Limit, query.Offset})
}

func (s *Server) getEnvironmentProposal(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.environmentProposalStore(w)
	if !ok {
		return
	}
	proposal, err := backend.GetEnvironmentProposal(r.Context(), chi.URLParam(r, "proposal_id"))
	if err != nil {
		writeEnvironmentProposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposal)
}

// decideEnvironmentProposal serves POST /v1/environment-proposals/{id}/decision.
// The answer to an approved key issue is the only one that holds the value, so
// no cache keeps any answer of this route.
func (s *Server) decideEnvironmentProposal(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	backend, ok := s.environmentProposalStore(w)
	if !ok {
		return
	}
	fields, ok := decodeEnvironmentObject(w, r, "decision", "digest", "reason")
	if !ok {
		return
	}
	texts := map[string]string{}
	for _, name := range []string{"decision", "digest", "reason"} {
		raw, present := fields[name]
		if !present {
			if name == "reason" {
				continue
			}
			writeEnvironmentProposalError(w, r, environmentFieldRefusal(name, name+" is required"))
			return
		}
		var value string
		if err := environmentValue(raw, name, "a string", &value); err != nil {
			writeEnvironmentProposalError(w, r, err)
			return
		}
		texts[name] = value
	}
	state, known := map[string]store.EnvironmentProposalState{"approve": store.EnvironmentProposalApproved, "reject": store.EnvironmentProposalRejected}[texts["decision"]]
	if !known {
		writeEnvironmentProposalError(w, r, environmentFieldRefusal("decision", "decision must be approve or reject"))
		return
	}
	outcome, err := backend.DecideEnvironmentProposal(r.Context(), store.EnvironmentProposalDecision{
		ProposalID: chi.URLParam(r, "proposal_id"), Digest: texts["digest"], State: state, Reason: texts["reason"],
	})
	if err != nil {
		writeEnvironmentProposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, outcome)
}

// environmentProposalRefusal gives an error that the caller can act on its
// status, code, and message. The refusals of an ordinary environment change
// keep their own answers.
func environmentProposalRefusal(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, store.ErrEnvironmentProposalNotFound):
		return http.StatusNotFound, "environment_proposal_not_found", "The environment proposal was not found."
	case errors.Is(err, store.ErrEnvironmentProposalConflict):
		return http.StatusConflict, "environment_proposal_conflict", "You already used this request_id for other content, and nothing changed. Send a new request_id."
	case errors.Is(err, store.ErrEnvironmentProposalDecided):
		return http.StatusConflict, "environment_proposal_decided", "This proposal already has another decision, and nothing changed. Read the proposal again."
	case errors.Is(err, store.ErrEnvironmentProposalChanged):
		return http.StatusConflict, "environment_proposal_changed", "The decision names other content than this proposal, and nothing changed. Read the proposal again."
	case errors.Is(err, store.ErrEnvironmentProposalStale):
		return http.StatusConflict, "environment_proposal_stale", "The environment changed after this proposal, and nothing was applied. Reject the proposal, and ask for a new one."
	case errors.Is(err, store.ErrEnvironmentProposalActor):
		return http.StatusForbidden, "person_required", "Only a person can propose or decide an environment change."
	}
	return 0, "", ""
}

func writeEnvironmentProposalError(w http.ResponseWriter, r *http.Request, err error) {
	if status, code, message := environmentProposalRefusal(err); status != 0 {
		writeJSON(w, status, map[string]string{"error": code, "message": message})
		return
	}
	writeEnvironmentError(w, r, err)
}
