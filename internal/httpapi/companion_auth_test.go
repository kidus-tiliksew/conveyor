package httpapi

import (
	"net/http"
	"net/http/httptest"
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
