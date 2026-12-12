package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestCompanionAuthFailsClosed proves the live owner and revocation checks
// on every request: a demoted or deactivated owner refuses the token with
// 401 until ownership or membership is restored, and an authenticated
// request carries a typed companion actor and no person's credential
// (req-companion-connections AC-1.4, AC-2.5; req-accounts-and-membership
// AC-3.5; component-companions invariants 3 and 5).
func TestCompanionAuthFailsClosed(t *testing.T) {
	h := newCompanionHarness(t)
	record, token := h.create(`{"name":"Owner check","capabilities":["claim_work"]}`)
	path := "/v1/workspaces/alpha/companions/events"
	h.want(http.StatusOK, token, http.MethodGet, path, "")
	// A second operator lets the owner be demoted.
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, "maintainer@example.test", "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, "operator@example.test", "alpha", core.WorkspaceRoleMaintainer); err != nil {
		t.Fatal(err)
	}
	h.wantError(http.StatusUnauthorized, "unauthorized", token, http.MethodGet, path, "")
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, "operator@example.test", "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	h.want(http.StatusOK, token, http.MethodGet, path, "")
	// Reassign to the second operator, then demote that owner: the token is
	// refused again.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+record["id"].(string), `{"owner_user_id":"`+h.users[core.WorkspaceRoleMaintainer]+`"}`)
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, "maintainer@example.test", "alpha", core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	h.wantError(http.StatusUnauthorized, "unauthorized", token, http.MethodGet, path, "")

	// The authenticated request context holds the companion actor only.
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, "maintainer@example.test", "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	server := NewServer(h.st)
	var seen store.Actor
	var credentialSeen bool
	router := chi.NewRouter()
	router.With(server.requireCompanion).Get("/v1/workspaces/{workspace_id}/probe", func(w http.ResponseWriter, r *http.Request) {
		seen = store.ActorFromContext(r.Context())
		_, credentialSeen = store.CredentialFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodGet, "/v1/workspaces/alpha/probe", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || seen.Role != core.ActorCompanion || seen.CompanionID != record["id"] || seen.OwnerUserID != h.users[core.WorkspaceRoleMaintainer] || credentialSeen {
		t.Fatalf("status=%d actor=%+v credential=%v", response.Code, seen, credentialSeen)
	}
}

// TestCompanionWorkspaceSourcesMustAgree applies component-http-api
// invariant 10 to the three Companion-authenticated routes: a header and
// path, a query and path, or a header and query that disagree answer 400
// workspace_conflict with the plan v5 body and write nothing; agreeing
// sources answer as before, and the token still authorizes only the path's
// workspace. Several spaces after the Bearer scheme are accepted.
func TestCompanionWorkspaceSourcesMustAgree(t *testing.T) {
	h := newCompanionHarness(t)
	_, token := h.create(`{"name":"Sources"}`)
	roster := `{"agents":[{"handle":"conflict","display_name":"C","role_summary":"","is_admin":false}]}`
	send := func(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		for key, value := range header {
			request.Header.Set(key, value)
		}
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response
	}
	bearer := map[string]string{"Authorization": "Bearer " + token}
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/workspaces/alpha/companions/agents", ""},
		{http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", roster},
		{http.MethodGet, "/v1/workspaces/alpha/companions/events", ""},
	} {
		for _, c := range []struct {
			name, query, header, message string
		}{
			{"header and path", "", "beta", "Workspace context conflicts."},
			{"query and path", "workspace_id=beta", "", "Workspace context conflicts."},
			{"header and query", "workspace_id=alpha", "beta", "Workspace context conflicts."},
		} {
			path := route.path
			if c.query != "" {
				path += "?" + c.query
			}
			header := map[string]string{"Authorization": "Bearer " + token}
			if c.header != "" {
				header["X-Workspace-ID"] = c.header
			}
			response := send(route.method, path, route.body, header)
			var body map[string]string
			if response.Code != http.StatusBadRequest || json.Unmarshal(response.Body.Bytes(), &body) != nil || body["error"] != "workspace_conflict" || body["message"] != c.message {
				t.Fatalf("%s %s with %s: status=%d body=%s", route.method, route.path, c.name, response.Code, response.Body)
			}
		}
		// Agreeing sources answer as before.
		agree := map[string]string{"Authorization": "Bearer " + token, "X-Workspace-ID": "alpha"}
		if response := send(route.method, route.path+"?workspace_id=alpha", route.body, agree); response.Code != http.StatusOK {
			t.Fatalf("%s %s with agreeing sources status=%d body=%s", route.method, route.path, response.Code, response.Body)
		}
		// A token for alpha on beta's path is still the concealed 404, and
		// no credential is still 401.
		if response := send(route.method, strings.Replace(route.path, "/alpha/", "/beta/", 1), route.body, bearer); response.Code != http.StatusNotFound {
			t.Fatalf("%s on beta status=%d", route.method, response.Code)
		}
		if response := send(route.method, route.path, route.body, map[string]string{"X-Workspace-ID": "beta"}); response.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a credential status=%d", route.method, response.Code)
		}
	}
	agents, err := h.st.ListCompanionAgents(h.ctx, "alpha")
	if err != nil || len(agents) != 1 {
		t.Fatalf("roster after conflicting requests = %+v err=%v", agents, err)
	}
	// Several spaces after the scheme are one separator.
	if response := send(http.MethodGet, "/v1/workspaces/alpha/companions/events", "", map[string]string{"Authorization": "Bearer   " + token}); response.Code != http.StatusOK {
		t.Fatalf("a multi-space separator status=%d", response.Code)
	}
}

// verifyFailingStore fails token verification with a backend error.
type verifyFailingStore struct {
	store.CompanionStore
}

func (verifyFailingStore) VerifyCompanionToken(context.Context, string) (store.CompanionConnection, error) {
	return store.CompanionConnection{}, errors.New("verify read failed")
}

// TestCompanionAuthenticationReadError injects a backend error into the
// token verification read: the request answers the plain-text 500
// "credential verification failed" that the existing credential guards
// write, runs no handler, and carries no error text (approved plan v5;
// component-http-api invariant 4).
func TestCompanionAuthenticationReadError(t *testing.T) {
	h := newCompanionHarness(t)
	_, token := h.create(`{"name":"Verify"}`)
	server := NewServer(h.st)
	server.Workspaces, server.ConfigStore = h.st, h.st
	server.CompanionStore = verifyFailingStore{CompanionStore: h.st}
	handler := server.Handler()
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/workspaces/alpha/companions/agents"},
		{http.MethodPut, "/v1/workspaces/alpha/companions/self/roster"},
		{http.MethodGet, "/v1/workspaces/alpha/companions/events"},
	} {
		request := httptest.NewRequest(route.method, route.path, strings.NewReader(`{"agents":[]}`))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusInternalServerError || response.Body.String() != "credential verification failed\n" || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") || strings.Contains(response.Body.String(), "verify read failed") {
			t.Fatalf("%s %s status=%d body=%s", route.method, route.path, response.Code, response.Body)
		}
	}
}
