package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// bindingCountingMemberships answers workspace capabilities the way the
// durable stores do: one role-binding load per (user, workspace), memoized on
// the request context. It counts binding loads and membership listings.
type bindingCountingMemberships struct {
	*membershipFixture
	mu    sync.Mutex
	loads int
	lists int
}

func (m *bindingCountingMemberships) role(ctx context.Context, userID, workspaceID string) (core.WorkspaceRole, bool, error) {
	return store.MemoizeWorkspaceRole(ctx, userID, workspaceID, func() (core.WorkspaceRole, bool, error) {
		m.mu.Lock()
		m.loads++
		m.mu.Unlock()
		role, bound := m.roles[userID][workspaceID]
		return role, bound, nil
	})
}

func (m *bindingCountingMemberships) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	role, bound, err := m.role(ctx, userID, workspaceID)
	return bound && core.RoleAllows(role, capability), err
}

func (m *bindingCountingMemberships) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	role, bound, err := m.role(ctx, userID, workspaceID)
	if err != nil {
		return nil, err
	}
	out := make(map[core.Capability]bool, len(capabilities))
	for _, capability := range capabilities {
		out[capability] = bound && core.RoleAllows(role, capability)
	}
	return out, nil
}

func (m *bindingCountingMemberships) ListWorkspacesForUser(ctx context.Context, userID string) ([]core.Workspace, error) {
	m.mu.Lock()
	m.lists++
	m.mu.Unlock()
	return m.membershipFixture.ListWorkspacesForUser(ctx, userID)
}

func (m *bindingCountingMemberships) reset() {
	m.mu.Lock()
	m.loads, m.lists = 0, 0
	m.mu.Unlock()
}

func newResolutionCountingServer(t *testing.T) (*Server, *bindingCountingMemberships) {
	t.Helper()
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}, {ID: "beta"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"single": {"alpha": core.WorkspaceRoleViewer},
			"multi":  {"alpha": core.WorkspaceRoleOperator, "beta": core.WorkspaceRoleViewer},
		},
	}
	counted := &bindingCountingMemberships{membershipFixture: fixture}
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspaces, server.Memberships = fixture, counted
	server.WorkOrders = &workorder.Service{Store: st}
	server.Credentials = staticCredentialVerifier{
		"single-token": {ID: "pat_single", OwnerUserID: "single", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"multi-token":  {ID: "pat_multi", OwnerUserID: "multi", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	return server, counted
}

// An HTTP request that names its workspace never lists the caller's
// memberships and reads at most one role binding across resolution and the
// capability check; unknown and non-member workspaces keep the uniform 404,
// and an unnamed workspace still resolves through the membership listing.
func TestHTTPExplicitWorkspaceResolutionSkipsMembershipListing(t *testing.T) {
	server, counted := newResolutionCountingServer(t)
	handler := server.Handler()
	cases := []struct {
		name, token, path string
		status            int
		body              string
		lists             int
		maxLoads          int
	}{
		{"member by query", "single-token", "/v1/tasks?workspace_id=alpha", http.StatusOK, "", 0, 1},
		{"non-member", "single-token", "/v1/tasks?workspace_id=beta", http.StatusNotFound, canonicalWorkspaceNotFoundBody(), 0, 1},
		{"unknown workspace", "single-token", "/v1/tasks?workspace_id=ghost", http.StatusNotFound, canonicalWorkspaceNotFoundBody(), 0, 1},
		{"singleton fallback", "single-token", "/v1/tasks", http.StatusOK, "", 1, 1},
		{"several memberships need a choice", "multi-token", "/v1/tasks", http.StatusConflict, "workspace_required", 1, 0},
	}
	for _, tc := range cases {
		counted.reset()
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		request.Header.Set("Authorization", "Bearer "+tc.token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.body) {
			t.Fatalf("%s: status=%d body=%q", tc.name, response.Code, response.Body.String())
		}
		if counted.lists != tc.lists || counted.loads > tc.maxLoads {
			t.Fatalf("%s: lists=%d loads=%d, want lists=%d loads<=%d", tc.name, counted.lists, counted.loads, tc.lists, tc.maxLoads)
		}
	}
	// Header context resolves the same way as the query parameter.
	counted.reset()
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks", nil)
	request.Header.Set("Authorization", "Bearer multi-token")
	request.Header.Set("X-Workspace-ID", "beta")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || counted.lists != 0 || counted.loads > 1 {
		t.Fatalf("header: status=%d lists=%d loads=%d body=%q", response.Code, counted.lists, counted.loads, response.Body.String())
	}
}

func mcpToolCallResult(t *testing.T, handler http.Handler, token, name string, args map[string]any) (bool, string) {
	t.Helper()
	wire, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(wire)))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("MCP HTTP %d: %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || len(envelope.Result.Content) != 1 {
		t.Fatalf("unexpected MCP response %s", response.Body.String())
	}
	return envelope.Result.IsError, envelope.Result.Content[0].Text
}

// An MCP call that names its workspace follows the same rule as HTTP. An
// unnamed workspace still resolves through the membership listing.
func TestMCPExplicitWorkspaceResolutionSkipsMembershipListing(t *testing.T) {
	server, counted := newResolutionCountingServer(t)
	handler := server.Handler()
	cases := []struct {
		name, tool, token string
		args              map[string]any
		isError           bool
		text              string
		lists             int
		maxLoads          int
	}{
		{"member", "list_tasks", "single-token", map[string]any{"workspace_id": "alpha"}, false, "", 0, 1},
		{"member work orders", "list_work_orders", "single-token", map[string]any{"workspace_id": "alpha"}, false, "", 0, 1},
		{"non-member", "list_tasks", "single-token", map[string]any{"workspace_id": "beta"}, true, "workspace_not_found", 0, 1},
		{"unknown workspace", "list_tasks", "single-token", map[string]any{"workspace_id": "ghost"}, true, "workspace_not_found", 0, 1},
	}
	for _, tc := range cases {
		counted.reset()
		isError, text := mcpToolCallResult(t, handler, tc.token, tc.tool, tc.args)
		if isError != tc.isError || !strings.Contains(text, tc.text) {
			t.Fatalf("%s: isError=%v text=%q", tc.name, isError, text)
		}
		if counted.lists != tc.lists || counted.loads > tc.maxLoads {
			t.Fatalf("%s: lists=%d loads=%d, want lists=%d loads<=%d", tc.name, counted.lists, counted.loads, tc.lists, tc.maxLoads)
		}
	}
	for _, tc := range []struct {
		user, want, err string
	}{
		{"single", "alpha", ""},
		{"multi", "", "workspace_required"},
	} {
		counted.reset()
		ctx := store.WithWorkspaceRoleMemo(withCredentialActor(store.WithActor(t.Context(), store.SystemActor()), core.AuthenticatedCredential{ID: "pat", OwnerUserID: tc.user, Kind: core.CredentialUser}))
		got, err := server.resolveMCPWorkspace(ctx, "")
		if got != tc.want || (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) || counted.lists != 1 || counted.loads != 0 {
			t.Fatalf("%s fallback: got=%q err=%v lists=%d loads=%d", tc.user, got, err, counted.lists, counted.loads)
		}
	}
}
