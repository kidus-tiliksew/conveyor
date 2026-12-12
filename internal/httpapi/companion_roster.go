package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// replaceCompanionRoster is PUT /v1/workspaces/{workspace_id}/companions/self/roster
// for the authenticated companion only. The whole roster is replaced
// atomically; a handle another active connection holds, or a handle the
// request repeats, is 409 handle_conflict and keeps the previous roster
// (req-companion-connections AC-3.1, AC-3.2; component-companions invariant
// 6).
func (s *Server) replaceCompanionRoster(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	connection, ok := companionFromContext(r.Context())
	if !ok {
		writeCompanionError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	agents, err := readCompanionRoster(w, r)
	if err != nil {
		writeCompanionFailure(w, r, "roster sync", err)
		return
	}
	replaced, err := service.ReplaceRoster(r.Context(), connection.WorkspaceID, connection.ID, agents)
	if err != nil {
		writeCompanionFailure(w, r, "roster sync", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": replaced})
}

// readCompanionRoster reads {"agents":[...]} with all four entry fields
// required and typed.
func readCompanionRoster(w http.ResponseWriter, r *http.Request) ([]store.CompanionAgentInput, error) {
	object, err := readCompanionObject(w, r)
	if err != nil {
		return nil, err
	}
	if err = requireCompanionFields(object, "agents"); err != nil {
		return nil, err
	}
	raw, ok := object["agents"]
	if !ok {
		return nil, &companions.FieldError{Field: "agents", Message: "agents is required"}
	}
	entries, err := readCompanionRosterEntries(raw)
	if err != nil {
		return nil, err
	}
	agents := make([]store.CompanionAgentInput, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			return nil, &companions.FieldError{Field: "agents", Message: "each agent must be an object"}
		}
		if err = requireCompanionFields(entry, "handle", "display_name", "role_summary", "is_admin"); err != nil {
			return nil, err
		}
		var agent store.CompanionAgentInput
		for _, field := range []struct {
			name   string
			target *string
		}{{"handle", &agent.Handle}, {"display_name", &agent.DisplayName}, {"role_summary", &agent.RoleSummary}} {
			value, present, fieldErr := companionString(entry, field.name)
			if fieldErr != nil {
				return nil, fieldErr
			}
			if !present {
				return nil, &companions.FieldError{Field: field.name, Message: field.name + " is required"}
			}
			*field.target = value
		}
		adminRaw, present := entry["is_admin"]
		if !present {
			return nil, &companions.FieldError{Field: "is_admin", Message: "is_admin is required"}
		}
		if isJSONNull(adminRaw) || json.Unmarshal(adminRaw, &agent.IsAdmin) != nil {
			return nil, &companions.FieldError{Field: "is_admin", Message: "is_admin must be a boolean"}
		}
		agents = append(agents, agent)
	}
	return agents, nil
}

// readCompanionRosterEntries decodes the agents array one element at a
// time and refuses the 201st element before it decodes it, so an oversized
// roster costs no map per element.
func readCompanionRosterEntries(raw json.RawMessage) ([]map[string]json.RawMessage, error) {
	notArray := &companions.FieldError{Field: "agents", Message: "agents must be an array of objects"}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if delim, ok := token.(json.Delim); err != nil || !ok || delim != '[' {
		return nil, notArray
	}
	entries := []map[string]json.RawMessage{}
	for decoder.More() {
		if len(entries) == store.CompanionRosterMaxAgents {
			return nil, &companions.FieldError{Field: "agents", Message: "a roster holds at most 200 agents"}
		}
		var entry map[string]json.RawMessage
		if err := decoder.Decode(&entry); err != nil {
			return nil, notArray
		}
		entries = append(entries, entry)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, notArray
	}
	return entries, nil
}
