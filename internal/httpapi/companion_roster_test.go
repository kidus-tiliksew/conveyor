package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func rosterHandles(t *testing.T, agents []any) []string {
	t.Helper()
	handles := []string{}
	for _, agent := range agents {
		handles = append(handles, agent.(map[string]any)["handle"].(string))
	}
	return handles
}

// TestCompanionRosterAndAgents proves roster sync and the agents read:
// atomic replacement for the authenticated companion only, 409
// handle_conflict that keeps the previous roster, 422 for invalid entries,
// 401 for a person's credential, and an agents read for members and
// companions that excludes revoked connections (req-companion-connections
// AC-3.1 to AC-3.3; component-companions invariant 6).
func TestCompanionRosterAndAgents(t *testing.T) {
	h := newCompanionHarness(t)
	first, firstToken := h.create(`{"name":"First"}`)
	second, secondToken := h.create(`{"name":"Second"}`)
	roster := `{"agents":[{"handle":"zeta","display_name":"Zeta","role_summary":"Reviews","is_admin":false},{"handle":"alpha-1","display_name":"Alpha","role_summary":"","is_admin":true}]}`
	got := h.want(http.StatusOK, firstToken, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", roster)
	requireKeys(t, "roster envelope", got, "agents")
	agents := got["agents"].([]any)
	if !slices.Equal(rosterHandles(t, agents), []string{"alpha-1", "zeta"}) {
		t.Fatalf("roster = %v", agents)
	}
	requireKeys(t, "agent", agents[0].(map[string]any), "companion_id", "companion_name", "handle", "display_name", "role_summary", "is_admin")
	if agents[0].(map[string]any)["companion_id"] != first["id"] || agents[0].(map[string]any)["is_admin"] != true {
		t.Fatalf("agent = %v", agents[0])
	}
	h.want(http.StatusOK, secondToken, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"beta","display_name":"Beta","role_summary":"","is_admin":false}]}`)
	// Another active connection's handle, or a repeated one, refuses the
	// whole sync and keeps the previous roster.
	for _, body := range []string{
		`{"agents":[{"handle":"gamma","display_name":"G","role_summary":"","is_admin":false},{"handle":"zeta","display_name":"Z","role_summary":"","is_admin":false}]}`,
		`{"agents":[{"handle":"dup","display_name":"A","role_summary":"","is_admin":false},{"handle":"dup","display_name":"B","role_summary":"","is_admin":false}]}`,
	} {
		h.wantError(http.StatusConflict, "handle_conflict", secondToken, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", body)
	}
	for _, body := range []string{
		`{"agents":[{"handle":"Bad Handle","display_name":"A","role_summary":"","is_admin":false}]}`,
		`{"agents":[{"handle":"` + strings.Repeat("a", 41) + `","display_name":"A","role_summary":"","is_admin":false}]}`,
		`{"agents":[{"handle":"ok","display_name":"","role_summary":"","is_admin":false}]}`,
		`{"agents":[{"handle":"ok","display_name":"A","role_summary":"` + strings.Repeat("r", 1001) + `","is_admin":false}]}`,
		`{"agents":[{"handle":"ok","display_name":"A","role_summary":""}]}`,
		`{"agents":[{"handle":"ok","display_name":"A","role_summary":"","is_admin":"yes"}]}`,
		`{"agents":[{"handle":"ok","display_name":"A","role_summary":"","is_admin":false,"extra":1}]}`,
		`{"agents":null}`, `{}`,
	} {
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", secondToken, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", body)
	}
	h.wantError(http.StatusBadRequest, "invalid_request", secondToken, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":`)
	// A person's credential is refused on the roster route.
	h.wantError(http.StatusUnauthorized, "unauthorized", h.operator(), http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", roster)
	h.wantError(http.StatusUnauthorized, "unauthorized", "", http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", roster)
	// A companion that names another workspace runs nothing.
	if response := h.do(firstToken, http.MethodPut, "/v1/workspaces/beta/companions/self/roster", roster); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "workspace_not_found") {
		t.Fatalf("a foreign workspace status=%d body=%s", response.Code, response.Body)
	}
	// Members and companions read the active roster.
	for _, token := range []string{h.tokens[core.WorkspaceRoleViewer], h.operator(), firstToken, secondToken} {
		read := h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/agents", "")
		requireKeys(t, "agents envelope", read, "agents")
		if handles := rosterHandles(t, read["agents"].([]any)); !slices.Equal(handles, []string{"alpha-1", "beta", "zeta"}) {
			t.Fatalf("agents = %v", handles)
		}
	}
	if response := h.do(h.foreign, http.MethodGet, "/v1/workspaces/alpha/companions/agents", ""); response.Code != http.StatusNotFound {
		t.Fatalf("a non-member agents read status=%d", response.Code)
	}
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+first["id"].(string)+"/revoke", "")
	read := h.want(http.StatusOK, secondToken, http.MethodGet, "/v1/workspaces/alpha/companions/agents", "")
	if handles := rosterHandles(t, read["agents"].([]any)); !slices.Equal(handles, []string{"beta"}) {
		t.Fatalf("agents after revocation = %v", handles)
	}
	h.wantError(http.StatusUnauthorized, "unauthorized", firstToken, http.MethodGet, "/v1/workspaces/alpha/companions/agents", "")
	// The connection list shows the active handles.
	var listed map[string][]map[string]any
	if err := json.Unmarshal(h.do(h.operator(), http.MethodGet, "/v1/workspaces/alpha/companions", "").Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, connection := range listed["companions"] {
		seen[connection["id"].(string)] = true
		if connection["name"] == "Second" {
			if agents := connection["agents"].([]any); len(agents) != 1 || agents[0].(map[string]any)["handle"] != "beta" {
				t.Fatalf("an active connection's agents = %v", agents)
			}
		}
		if connection["name"] == "First" && len(connection["agents"].([]any)) != 0 {
			t.Fatalf("a revoked connection lists agents: %v", connection)
		}
		if connection["name"] == "Second" && len(connection["agents"].([]any)) != 1 {
			t.Fatalf("an active connection's agents = %v", connection["agents"])
		}
	}
	if !seen[first["id"].(string)] || !seen[second["id"].(string)] {
		t.Fatalf("the list dropped a connection: %v", seen)
	}
	// A roster over 200 agents is refused before it is stored; a lowercase
	// Bearer scheme is accepted.
	var over strings.Builder
	over.WriteString(`{"agents":[`)
	for i := range 201 {
		if i > 0 {
			over.WriteString(",")
		}
		over.WriteString(`{"handle":"h` + strconv.Itoa(i) + `","display_name":"H","role_summary":"","is_admin":false}`)
	}
	over.WriteString(`]}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", secondToken, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", over.String())
	request := httptest.NewRequest(http.MethodGet, "/v1/workspaces/alpha/companions/agents", nil)
	request.Header.Set("Authorization", "bearer "+secondToken)
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"beta"`) {
		t.Fatalf("a lowercase scheme status=%d body=%s", response.Code, response.Body)
	}
}
