package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

func TestIdentityBootstrapAndPersonalAccessTokenLifecycleIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	identity := config.FirstOperatorIdentity{OrganizationName: "Example Org", Email: "owner@example.test", DisplayName: "Example Owner"}
	legacy := "legacy-token-value"
	seeded, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, legacy)
	if err != nil || !seeded {
		t.Fatalf("bootstrap seeded=%t err=%v", seeded, err)
	}
	var orgCount, userCount, tokenCount int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT (SELECT count(*) FROM orgs), (SELECT count(*) FROM users), (SELECT count(*) FROM user_tokens)`).Scan(&orgCount, &userCount, &tokenCount); err != nil {
		t.Fatal(err)
	}
	if orgCount != 1 || userCount != 1 || tokenCount != 1 {
		t.Fatalf("bootstrap counts org=%d user=%d token=%d, want 1/1/1", orgCount, userCount, tokenCount)
	}
	var markedCount int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM user_tokens WHERE deployment_credential`).Scan(&markedCount); err != nil || markedCount != 1 {
		t.Fatalf("bootstrap deployment marker count=%d err=%v", markedCount, err)
	}
	principal, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil || principal.Email != identity.Email || principal.Status != "active" {
		t.Fatalf("legacy verification principal=%+v err=%v", principal, err)
	}
	workspace := "identity-rotation-" + core.NewTaskID()
	if seededWorkspace, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), isolationConfig(workspace)); err != nil || !seededWorkspace {
		t.Fatalf("bootstrap rotation workspace seeded=%t err=%v", seededWorkspace, err)
	}
	var storedHash []byte
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT token_hash FROM user_tokens WHERE deployment_credential`).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256([]byte(legacy))
	if string(storedHash) != string(wantHash[:]) || string(storedHash) == legacy {
		t.Fatal("legacy token was not stored exclusively as its SHA-256 hash")
	}

	seeded, err = st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{OrganizationName: "Replacement", Email: "other@example.test", DisplayName: "Other"}, "replacement-token")
	if err != nil || !seeded {
		t.Fatalf("rotation bootstrap changed=%t err=%v, want remap", seeded, err)
	}
	var orgName, email string
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT name FROM orgs`).Scan(&orgName); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT email FROM users`).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if orgName != identity.OrganizationName || email != identity.Email {
		t.Fatalf("restart overwrote identity: org=%q email=%q", orgName, email)
	}
	if _, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("old token verification err=%v, want invalid", err)
	}
	if rotated, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), "replacement-token"); err != nil || rotated.ID != principal.ID {
		t.Fatalf("replacement token principal=%+v err=%v", rotated, err)
	}
	var rotationEvents int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM deployment_events WHERE kind='identity.legacy_token_rotated'
		AND payload_json ? 'credential_id' AND payload_json::text NOT LIKE '%replacement-token%'`).Scan(&rotationEvents); err != nil || rotationEvents != 1 {
		t.Fatalf("rotation audit count=%d err=%v", rotationEvents, err)
	}
	seeded, err = st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "replacement-token")
	if err != nil || seeded {
		t.Fatalf("healthy restart bootstrap changed=%t err=%v, want no-op", seeded, err)
	}

	issued, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), principal.ID, "CLI")
	if err != nil {
		t.Fatal(err)
	}
	if issued.Value == "" || !strings.HasPrefix(issued.Value, "cv_pat_") || strings.Count(issued.Value, ".") == 2 {
		t.Fatal("issued token does not have the opaque non-JWT format")
	}
	if verified, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), issued.Value); err != nil || verified.ID != principal.ID {
		t.Fatalf("issued token verification principal=%+v err=%v", verified, err)
	}
	systemCtx := store.WithActor(t.Context(), store.SystemActor())
	agentID, agentValue := seedStoredAgentCredential(t, systemCtx, st, principal.ID, "Codex", false)
	if resolved, err := st.VerifyCredential(systemCtx, agentValue); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("stored agent row verified as %+v err=%v, want invalid", resolved, err)
	}
	if _, err = st.VerifyPersonalAccessToken(systemCtx, agentValue); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("agent credential authenticated as PAT: %v", err)
	}
	if _, err = st.RevokePersonalAccessToken(systemCtx, agentID); err == nil {
		t.Fatal("personal-token revocation accepted an agent credential")
	}
	if revoked, err := st.RevokePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), issued.ID); err != nil || revoked.RevokedAt == nil {
		t.Fatalf("revoke token=%+v err=%v", revoked, err)
	}
	if _, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), issued.Value); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("revoked verification err=%v, want invalid", err)
	}

	second, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), principal.ID, "second")
	if err != nil {
		t.Fatal(err)
	}
	_, ownerBoundValue := seedStoredAgentCredential(t, systemCtx, st, principal.ID, "owner agent", false)
	if user, err := st.DeactivateIdentityUser(store.WithActor(t.Context(), store.SystemActor()), principal.ID); err != nil || user.Status != "deactivated" {
		t.Fatalf("deactivate user=%+v err=%v", user, err)
	}
	if _, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), second.Value); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("deactivated-user verification err=%v, want invalid", err)
	}
	if _, err := st.VerifyCredential(store.WithActor(t.Context(), store.SystemActor()), ownerBoundValue); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("deactivated-owner agent verification err=%v, want invalid", err)
	}
	if _, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), principal.ID, "forbidden"); err == nil {
		t.Fatal("issued token for deactivated user")
	}
}

func TestFailedInvitationRevocationLeavesInvitationRedeemableIntegration(t *testing.T) {
	st := newInstalledIdentityStore(t, 0)
	legacy := "revocation-failure-token"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Revocation Org", Email: "owner@example.test", DisplayName: "Owner",
	}, legacy); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	credential := core.AuthenticatedCredential{ID: "legacy", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}
	operatorCtx := store.WithCredential(store.WithActor(t.Context(), store.SystemActor()), credential)
	operatorCtx = store.WithActor(operatorCtx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	workspaceID := "revocation-failure-" + core.NewTaskID()
	if _, err = st.CreateWorkspace(operatorCtx, workspaceID, workspaceID, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}

	server := httpapi.NewServer(st)
	server.Workspaces, server.Workspace = st, workspaceID
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+legacy)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	missing := call(http.MethodDelete, "/v1/workspaces/"+workspaceID+"/invitations/missing@example.test", "")
	canonicalNotFound := "{\"error\":\"workspace_not_found\",\"message\":\"Conveyor cannot open this workspace.\",\"unchanged\":\"This request changed nothing.\",\"next_step\":{\"actor\":\"operator\",\"text\":\"Choose a workspace from your workspace list.\"}}\n"
	if missing.Code != http.StatusNotFound || missing.Body.String() != canonicalNotFound {
		t.Fatalf("missing invitation status=%d body=%q", missing.Code, missing.Body.String())
	}

	invitedEmail := "still-pending@example.test"
	grant := call(http.MethodPost, "/v1/workspaces/"+workspaceID+"/members", `{"email":"`+invitedEmail+`","role":"contributor"}`)
	if grant.Code != http.StatusCreated {
		t.Fatalf("grant invitation status=%d body=%s", grant.Code, grant.Body.String())
	}
	if _, err = st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `CREATE FUNCTION reject_invitation_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected invitation delete failure with secret detail'; END $$;
		CREATE TRIGGER reject_invitation_delete BEFORE DELETE ON workspace_membership_invitations
		FOR EACH ROW EXECUTE FUNCTION reject_invitation_delete()`); err != nil {
		t.Fatal(err)
	}
	failure := call(http.MethodDelete, "/v1/workspaces/"+workspaceID+"/invitations/"+invitedEmail, "")
	if failure.Code != http.StatusInternalServerError || failure.Body.String() != "internal server error\n" || strings.Contains(failure.Body.String(), "secret detail") {
		t.Fatalf("failed revocation status=%d body=%q", failure.Code, failure.Body.String())
	}
	var invitations int
	if err = st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM workspace_membership_invitations WHERE workspace_id=$1 AND email=$2`, workspaceID, invitedEmail).Scan(&invitations); err != nil || invitations != 1 {
		t.Fatalf("pending invitation count=%d err=%v", invitations, err)
	}
	if _, err = st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `DROP TRIGGER reject_invitation_delete ON workspace_membership_invitations;
		DROP FUNCTION reject_invitation_delete()`); err != nil {
		t.Fatal(err)
	}

	provision := call(http.MethodPost, "/v1/users", `{"email":"`+invitedEmail+`","display_name":"Still Pending"}`)
	if provision.Code != http.StatusOK || provision.Body.String() != "{\"accepted\":true}\n" {
		t.Fatalf("provision after failed revocation status=%d body=%s", provision.Code, provision.Body.String())
	}
	user := provisionedIdentityRow(t, st, invitedEmail)
	var bindings int
	if err = st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT
		(SELECT count(*) FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2),
		(SELECT count(*) FROM workspace_membership_invitations WHERE workspace_id=$1 AND email=$3)`,
		workspaceID, user.ID, invitedEmail).Scan(&bindings, &invitations); err != nil {
		t.Fatal(err)
	}
	if bindings != 1 || invitations != 0 {
		t.Fatalf("post-provision bindings=%d invitations=%d", bindings, invitations)
	}
}

func TestIdentityBootstrapRevocationAndDeploymentAuditIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	identity := config.FirstOperatorIdentity{OrganizationName: "Audit Org", Email: "audit-owner@example.test", DisplayName: "Audit Owner"}
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "legacy-one"); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "legacy-two"); err != nil || !changed {
		t.Fatalf("zero-workspace rotation changed=%t err=%v", changed, err)
	}
	var rotated int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM deployment_events WHERE kind='identity.legacy_token_rotated'`).Scan(&rotated); err != nil || rotated != 1 {
		t.Fatalf("zero-workspace rotation events=%d err=%v", rotated, err)
	}

	principal, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), "legacy-two")
	if err != nil {
		t.Fatal(err)
	}
	workspace := "identity-preserve-" + core.NewTaskID()
	if seeded, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), isolationConfig(workspace)); err != nil || !seeded {
		t.Fatalf("workspace bootstrap seeded=%t err=%v", seeded, err)
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `DELETE FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspace, principal.ID); err != nil {
		t.Fatal(err)
	}
	// Bootstrap never heals a missing binding (DEC-75(4)).
	if changed, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "legacy-two"); err != nil || changed {
		t.Fatalf("unchanged restart changed=%t err=%v, want no-op", changed, err)
	}
	var restored int
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspace, principal.ID).Scan(&restored); err != nil || restored != 0 {
		t.Fatalf("restart restored the removed binding count=%d err=%v", restored, err)
	}
	var healed int
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM deployment_events WHERE kind='identity.legacy_bindings_healed'`).Scan(&healed); err != nil || healed != 0 {
		t.Fatalf("binding-healing events=%d err=%v", healed, err)
	}
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM deployment_events WHERE kind='identity.legacy_token_rotated'`).Scan(&rotated); err != nil || rotated != 1 {
		t.Fatalf("unchanged restart emitted rotation events=%d err=%v", rotated, err)
	}

	var tokenID string
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT id FROM user_tokens WHERE deployment_credential`).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "legacy-two"); err == nil || !strings.Contains(err.Error(), "legacy token revoked; remove CONVEYOR_API_TOKEN or issue a new PAT") {
		t.Fatalf("revoked legacy restart error=%v", err)
	}
	var revoked bool
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT revoked_at IS NOT NULL FROM user_tokens WHERE id=$1`, tokenID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("revoked legacy mapping resurrected=%t err=%v", !revoked, err)
	}
	// A new deployment token after revocation is reissued to the same owner
	// and still restores no binding (DEC-75(3), DEC-75(4)).
	if changed, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{OrganizationName: "Other Org", Email: "someone-else@example.test", DisplayName: "Someone"}, "legacy-three"); err != nil || !changed {
		t.Fatalf("reissue after revocation changed=%t err=%v", changed, err)
	}
	if reissued, err := st.VerifyPersonalAccessToken(t.Context(), "legacy-three"); err != nil || reissued.ID != principal.ID {
		t.Fatalf("reissued owner=%+v err=%v, want %s", reissued, err, principal.ID)
	}
	if _, err := st.VerifyPersonalAccessToken(t.Context(), "legacy-two"); err == nil {
		t.Fatal("revoked deployment token authenticated after reissue")
	}
	var markers, users int
	if err := st.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM user_tokens WHERE deployment_credential), (SELECT count(*) FROM users)`).Scan(&markers, &users); err != nil || markers != 1 || users != 1 {
		t.Fatalf("reissue markers=%d users=%d err=%v", markers, users, err)
	}
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspace, principal.ID).Scan(&restored); err != nil || restored != 0 {
		t.Fatalf("reissue restored the removed binding count=%d err=%v", restored, err)
	}
}

// adminRuleMarker is the stored deployment marker.
type adminRuleMarker struct {
	id, userID, kind, scope string
	tokenHash               []byte
}

// adminRuleBinding is one stored workspace role binding.
type adminRuleBinding struct {
	workspaceID, userID, role string
	createdAt, updatedAt      time.Time
}

// adminRuleInvitation is one stored workspace invitation.
type adminRuleInvitation struct {
	workspaceID, email, role, invitedBy string
	createdAt                           time.Time
}

func adminRuleReadMarker(t *testing.T, st *Store) adminRuleMarker {
	t.Helper()
	rows, err := st.pool.Query(t.Context(), `SELECT id,user_id,kind,scope,token_hash FROM user_tokens WHERE deployment_credential`)
	if err != nil {
		t.Fatal(err)
	}
	markers, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (marker adminRuleMarker, err error) {
		err = row.Scan(&marker.id, &marker.userID, &marker.kind, &marker.scope, &marker.tokenHash)
		return marker, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(markers) != 1 {
		t.Fatalf("deployment markers=%d, want 1", len(markers))
	}
	return markers[0]
}

// adminRuleReadBindings returns every stored workspace role binding.
func adminRuleReadBindings(t *testing.T, st *Store) []adminRuleBinding {
	t.Helper()
	rows, err := st.pool.Query(t.Context(), `SELECT workspace_id,user_id,role,created_at,updated_at FROM workspace_role_bindings ORDER BY workspace_id,user_id`)
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (binding adminRuleBinding, err error) {
		err = row.Scan(&binding.workspaceID, &binding.userID, &binding.role, &binding.createdAt, &binding.updatedAt)
		binding.createdAt, binding.updatedAt = binding.createdAt.UTC(), binding.updatedAt.UTC()
		return binding, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return bindings
}

func adminRuleReadInvitations(t *testing.T, st *Store, email string) []adminRuleInvitation {
	t.Helper()
	rows, err := st.pool.Query(t.Context(), `SELECT workspace_id,email,role,invited_by,created_at FROM workspace_membership_invitations WHERE email=$1 ORDER BY workspace_id`, email)
	if err != nil {
		t.Fatal(err)
	}
	invitations, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (invitation adminRuleInvitation, err error) {
		err = row.Scan(&invitation.workspaceID, &invitation.email, &invitation.role, &invitation.invitedBy, &invitation.createdAt)
		invitation.createdAt = invitation.createdAt.UTC()
		return invitation, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return invitations
}

// adminRuleRoles maps workspace ID to the role that userID holds there.
func adminRuleRoles(t *testing.T, st *Store, userID string) map[string]string {
	t.Helper()
	roles := map[string]string{}
	for _, binding := range adminRuleReadBindings(t, st) {
		if binding.userID == userID {
			roles[binding.workspaceID] = binding.role
		}
	}
	return roles
}

func adminRuleUserContext(base context.Context, userID string) context.Context {
	ctx := store.WithCredential(base, core.AuthenticatedCredential{ID: "admin-rule", OwnerUserID: userID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser})
}

// TestAdminRuleMarkerRepairPostgresIntegration proves that bootstrap repairs a
// deployment marker with a wrong kind or a wrong scope for the same owner and
// changes no workspace role binding (DEC-275; component-identity-membership).
// The schema admits kind agent only with scope user, so the first row changes
// both fields and the second isolates the scope.
func TestAdminRuleMarkerRepairPostgresIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	const token, workspace = "admin-rule-repair-token", "admin-rule-repair"
	hash := sha256.Sum256([]byte(token))
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Repair", Email: "repair-owner@example.test", DisplayName: "Repair Owner"}, token); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := adminRuleUserContext(ctx, owner.ID)
	if _, err := st.CreateWorkspace(store.WithWorkspace(ownerCtx, workspace), workspace, "Admin Rule Repair", isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	maintainer, err := st.ProvisionIdentityUser(ownerCtx, "repair-maintainer@example.test", "Repair Maintainer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(ownerCtx, maintainer.Email, workspace, core.WorkspaceRoleMaintainer); err != nil {
		t.Fatal(err)
	}
	for userID, want := range map[string]string{owner.ID: "operator", maintainer.ID: "maintainer"} {
		if roles := adminRuleRoles(t, st, userID); len(roles) != 1 || roles[workspace] != want {
			t.Fatalf("seeded roles of %s=%v, want %s in %s", userID, roles, want, workspace)
		}
	}

	for _, row := range []struct{ name, kind, scope string }{
		{"wrong kind", "agent", "user"},
		{"wrong scope", "user", "user"},
	} {
		t.Run(row.name, func(t *testing.T) {
			healthy := adminRuleReadMarker(t, st)
			if healthy.kind != "user" || healthy.scope != "operator" || healthy.userID != owner.ID {
				t.Fatalf("marker before corruption kind=%s scope=%s owner=%s", healthy.kind, healthy.scope, healthy.userID)
			}
			if _, err := st.pool.Exec(ctx, `UPDATE user_tokens SET kind=$2,scope=$3 WHERE id=$1`, healthy.id, row.kind, row.scope); err != nil {
				t.Fatal(err)
			}
			if seeded := adminRuleReadMarker(t, st); seeded.id != healthy.id || seeded.kind != row.kind || seeded.scope != row.scope || seeded.userID != owner.ID || !slices.Equal(seeded.tokenHash, hash[:]) {
				t.Fatalf("corrupted marker id=%s kind=%s scope=%s owner=%s, want %s, %s, %s and %s with the same hash", seeded.id, seeded.kind, seeded.scope, seeded.userID, healthy.id, row.kind, row.scope, owner.ID)
			}
			before := adminRuleReadBindings(t, st)

			changed, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Other", Email: "repair-other@example.test", DisplayName: "Repair Other"}, token)
			if err != nil || !changed {
				t.Fatalf("repair changed=%t err=%v, want a change", changed, err)
			}
			repaired := adminRuleReadMarker(t, st)
			if repaired.kind != "user" {
				t.Fatalf("marker kind not user: %q", repaired.kind)
			}
			if repaired.scope != "operator" {
				t.Fatalf("marker scope not operator: %q", repaired.scope)
			}
			if repaired.userID != owner.ID {
				t.Fatalf("marker owner changed from %s to %s", owner.ID, repaired.userID)
			}
			after := adminRuleReadBindings(t, st)
			if len(before) < 2 {
				t.Fatalf("binding snapshot holds %d bindings, want at least 2", len(before))
			}
			if !slices.Equal(before, after) {
				t.Fatalf("repair changed binding snapshot: before=%+v after=%+v", before, after)
			}
		})
	}
}

// TestAdminRuleInvitationRollbackPostgresIntegration proves that provisioning
// an existing active account consumes all of its pending invitations or none
// (DEC-275; component-identity-membership). A trigger fails the second role
// insert only. Two sequences, which a rollback does not undo, record that the
// first insert completed and that the second one started. The second trigger
// also requires the first row to be a write of its own open transaction.
func TestAdminRuleInvitationRollbackPostgresIntegration(t *testing.T) {
	st := newInstalledIdentityStore(t, 0)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	inviter, err := st.ProvisionIdentityUser(ctx, "admin-rule-inviter@example.test", "Inviter")
	if err != nil {
		t.Fatal(err)
	}
	target, err := st.ProvisionIdentityUser(ctx, "admin-rule-target@example.test", "Target")
	if err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{"a", "b"} {
		if _, err := st.CreateWorkspace(store.WithWorkspace(adminRuleUserContext(ctx, inviter.ID), workspace), workspace, "Admin Rule "+workspace, isolationConfig(workspace)); err != nil {
			t.Fatal(err)
		}
	}
	// A grant would bind an active account at once, so the pending rows are
	// written directly, and b before a.
	seededAt := time.Date(2026, time.January, 2, 3, 4, 5, 6000, time.UTC)
	want := []adminRuleInvitation{
		{workspaceID: "a", email: target.Email, role: "contributor", invitedBy: inviter.ID, createdAt: seededAt.Add(time.Hour)},
		{workspaceID: "b", email: target.Email, role: "maintainer", invitedBy: inviter.ID, createdAt: seededAt},
	}
	for _, invitation := range []adminRuleInvitation{want[1], want[0]} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO workspace_membership_invitations(workspace_id,email,role,invited_by,created_at) VALUES($1,$2,$3,$4,$5)`,
			invitation.workspaceID, invitation.email, invitation.role, invitation.invitedBy, invitation.createdAt); err != nil {
			t.Fatal(err)
		}
	}
	if caller, err := st.GetCallerIdentity(ctx, target.ID, ""); err != nil || caller.ID != target.ID || target.Status != "active" {
		t.Fatalf("target identity=%+v status=%q err=%v, want active %s", caller, target.Status, err, target.ID)
	}
	if roles := adminRuleRoles(t, st, target.ID); len(roles) != 0 {
		t.Fatalf("target starts with roles %v", roles)
	}
	if pending := adminRuleReadInvitations(t, st, target.Email); !slices.Equal(pending, want) {
		t.Fatalf("seeded invitations=%+v, want %+v", pending, want)
	}

	if _, err := st.pool.Exec(ctx, `CREATE SEQUENCE admin_rule_first_insert;
		CREATE SEQUENCE admin_rule_second_insert;
		CREATE FUNCTION admin_rule_first_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM nextval('admin_rule_first_insert'); RETURN NULL; END $$;
		CREATE FUNCTION admin_rule_second_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM nextval('admin_rule_second_insert');
			IF NOT EXISTS (SELECT 1 FROM workspace_role_bindings WHERE workspace_id='a' AND user_id=NEW.user_id AND xmin=pg_current_xact_id()::xid) THEN
				RAISE EXCEPTION 'first role insert is not visible in this transaction' USING ERRCODE='P4272';
			END IF;
			RAISE EXCEPTION 'injected second role insert failure' USING ERRCODE='P4271';
		END $$;
		CREATE TRIGGER admin_rule_first_insert AFTER INSERT ON workspace_role_bindings
		FOR EACH ROW WHEN (NEW.workspace_id='a' AND NEW.user_id='`+target.ID+`') EXECUTE FUNCTION admin_rule_first_insert();
		CREATE TRIGGER admin_rule_second_insert BEFORE INSERT ON workspace_role_bindings
		FOR EACH ROW WHEN (NEW.workspace_id='b' AND NEW.user_id='`+target.ID+`') EXECUTE FUNCTION admin_rule_second_insert()`); err != nil {
		t.Fatal(err)
	}
	provision := func() (user IdentityUser, logged string, err error) {
		serverLog, previousLog := &lockedBuffer{}, log.Writer()
		log.SetOutput(serverLog)
		defer log.SetOutput(previousLog)
		user, err = st.ProvisionIdentityUser(ctx, target.Email, "Ignored Name")
		return user, serverLog.String(), err
	}
	inserts := func(sequence string) (count int64) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM `+sequence).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	_, logged, err := provision()
	first, second := inserts("admin_rule_first_insert"), inserts("admin_rule_second_insert")
	t.Logf("role inserts completed in a=%d, started in b=%d", first, second)
	if first != 1 {
		t.Fatalf("first insert did not complete once: completed=%d err=%v", first, err)
	}
	if second != 1 {
		t.Fatalf("second insert not reached once: started=%d err=%v", second, err)
	}
	if !errors.Is(err, store.ErrBackendOperation) || !strings.Contains(logged, `operation=ProvisionIdentityUser sqlstate=P4271 message="server message omitted"`) {
		t.Fatalf("injected failure not returned: err=%v log=%q", err, logged)
	}
	if roles := adminRuleRoles(t, st, target.ID); len(roles) != 0 {
		t.Fatalf("first role survived rollback: roles=%v", roles)
	}
	if pending := adminRuleReadInvitations(t, st, target.Email); !slices.Equal(pending, want) {
		t.Fatalf("pending invitations changed: got %+v, want %+v", pending, want)
	}

	// Without the fault the same call consumes both invitations.
	if _, err := st.pool.Exec(ctx, `DROP TRIGGER admin_rule_first_insert ON workspace_role_bindings;
		DROP TRIGGER admin_rule_second_insert ON workspace_role_bindings`); err != nil {
		t.Fatal(err)
	}
	retried, _, err := provision()
	if err != nil || retried.ID != target.ID {
		t.Fatalf("retry user=%+v err=%v, want %s", retried, err, target.ID)
	}
	if roles := adminRuleRoles(t, st, target.ID); len(roles) != 2 || roles["a"] != "contributor" || roles["b"] != "maintainer" {
		t.Fatalf("retry roles=%v, want contributor in a and maintainer in b", roles)
	}
	if pending := adminRuleReadInvitations(t, st, target.Email); len(pending) != 0 {
		t.Fatalf("retry left pending invitations %+v", pending)
	}
}

// DEC-75(1), DEC-75(2), DEC-75(5): instance administration follows the
// deployment marker owner, never operator bindings or credential scope. A
// second operator is refused account provisioning but, as a workspace
// creator, creates a workspace and becomes its operator
// (req-accounts-and-membership AC-1.3, AC-1.4).
func TestInstanceAdministrationIgnoresOperatorBindingsIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "live-binding-http-token"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{OrganizationName: "Live Org", Email: "live-owner@example.test", DisplayName: "Live Owner"}, legacy); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	workspace := "live-binding-" + core.NewTaskID()
	operatorCtx := store.WithCredential(store.WithActor(t.Context(), store.SystemActor()), core.AuthenticatedCredential{ID: "legacy", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	operatorCtx = store.WithActor(operatorCtx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if _, err := st.CreateWorkspace(operatorCtx, workspace, workspace, isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	pat, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), owner.ID, "live binding")
	if err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewServer(st)
	server.Workspaces, server.Workspace, server.Deployment = st, workspace, &config.Config{}
	handler := server.Handler()
	callWithToken := func(token, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		return callWithToken(pat.Value, method, path, body)
	}
	if response := call(http.MethodPost, "/v1/users", `{"email":"before@example.test","display_name":"Before"}`); response.Code != http.StatusOK || response.Body.String() != "{\"accepted\":true}\n" {
		t.Fatalf("owner provisioning status=%d body=%s", response.Code, response.Body.String())
	}
	second, err := st.queries.InsertIdentityUser(store.WithActor(t.Context(), store.SystemActor()), db.InsertIdentityUserParams{ID: "usr_second_" + core.NewTaskID(), Email: "second-" + core.NewTaskID() + "@example.test", DisplayName: "Second"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(t.Context(), `INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES($1,$2,'operator')`, workspace, second.ID); err != nil {
		t.Fatal(err)
	}
	secondPAT, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), second.ID, "second operator")
	if err != nil {
		t.Fatal(err)
	}
	if response := callWithToken(secondPAT.Value, http.MethodPost, "/v1/users", `{"email":"denied@example.test","display_name":"Denied"}`); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"workspace_not_found"`) {
		t.Fatalf("nonowner operator provisioning status=%d body=%s", response.Code, response.Body.String())
	}
	secondCreated := "second-created-" + core.NewTaskID()[:8]
	if response := callWithToken(secondPAT.Value, http.MethodPost, "/v1/workspaces", `{"id":"`+secondCreated+`","name":"Second Created"}`); response.Code != http.StatusCreated {
		t.Fatalf("nonowner operator creation status=%d body=%s", response.Code, response.Body.String())
	}
	var secondRole string
	if err := st.pool.QueryRow(t.Context(), `SELECT role FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, secondCreated, second.ID).Scan(&secondRole); err != nil || secondRole != "operator" {
		t.Fatalf("nonowner creator binding=%q err=%v", secondRole, err)
	}
	var deniedUsers int
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM users WHERE email='denied@example.test'`).Scan(&deniedUsers); err != nil || deniedUsers != 0 {
		t.Fatalf("refused provisioning wrote users=%d err=%v", deniedUsers, err)
	}
	revokeCtx := store.WithCredential(store.WithWorkspace(operatorCtx, workspace), core.AuthenticatedCredential{ID: pat.ID, OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	if err := st.RevokeWorkspaceRole(revokeCtx, owner.ID, workspace); err != nil {
		t.Fatal(err)
	}
	// The owner holds no binding now and still administers the instance.
	if response := call(http.MethodPost, "/v1/users", `{"email":"after@example.test","display_name":"After"}`); response.Code != http.StatusOK {
		t.Fatalf("unbound owner provisioning status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(http.MethodPost, "/v1/workspaces", `{}`); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unbound owner creation validation status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestHTTPMutationDerivesLegacyUserAndRejectsAgentCredentialIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "legacy-http-token"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{OrganizationName: "HTTP Org", Email: "owner@example.test", DisplayName: "Owner"}, legacy); err != nil {
		t.Fatal(err)
	}
	principal, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	_, agentValue := seedStoredAgentCredential(t, store.WithActor(t.Context(), store.SystemActor()), st, principal.ID, "integration agent", false)
	workspace := "identity-http-" + core.NewTaskID()
	operatorCtx := store.WithCredential(store.WithActor(t.Context(), store.SystemActor()), core.AuthenticatedCredential{ID: "legacy", OwnerUserID: principal.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	operatorCtx = store.WithActor(operatorCtx, store.Actor{ID: store.UserActorID(principal.ID), Role: core.ActorUser})
	if _, err = st.CreateWorkspace(operatorCtx, workspace, workspace, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	ctx := store.WithWorkspace(operatorCtx, workspace)
	taskID := "identity-event-" + core.NewTaskID()
	if err = st.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Source: "test", Title: "Credential actor", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + taskID, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewServer(st)
	server.Workspace = workspace
	handler := server.Handler()
	call := func(token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/close?workspace_id="+workspace, strings.NewReader(`{"reason":"integration"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Conveyor-Actor", "attacker")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := call(agentValue); response.Code != http.StatusUnauthorized {
		t.Fatalf("agent mutation status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(legacy); response.Code != http.StatusOK {
		t.Fatalf("legacy mutation status=%d body=%s", response.Code, response.Body.String())
	}
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == "task.cancelled" {
			found = event.ActorID == store.UserActorID(principal.ID) && event.ActorRole == core.ActorUser
			if strings.Contains(string(event.Payload), legacy) || strings.Contains(string(event.Payload), agentValue) || strings.Contains(string(event.Payload), "attacker") {
				t.Fatalf("credential or asserted actor leaked into event: %s", event.Payload)
			}
		}
	}
	if !found {
		t.Fatalf("credential-derived user actor missing from events: %+v", events)
	}
}

func TestCallerIdentityHTTPUsesHumanCredentialAndOptionalWorkspaceRoleIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "caller-identity-legacy"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Caller Identity Org", Email: "caller@example.test", DisplayName: "Caller",
	}, legacy); err != nil {
		t.Fatal(err)
	}
	principal, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	_, agentValue := seedStoredAgentCredential(t, store.WithActor(t.Context(), store.SystemActor()), st, principal.ID, "caller identity agent", false)
	workspace := "caller-identity-" + core.NewTaskID()
	operatorCtx := store.WithCredential(store.WithActor(t.Context(), store.SystemActor()), core.AuthenticatedCredential{ID: "legacy", OwnerUserID: principal.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	operatorCtx = store.WithActor(operatorCtx, store.Actor{ID: store.UserActorID(principal.ID), Role: core.ActorUser})
	if _, err = st.CreateWorkspace(operatorCtx, workspace, workspace, isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	// A former worker secret matches no stored credential (DEC-97(1)).
	workerCredential := "caller-worker-" + core.NewTaskID()

	handler := httpapi.NewServer(st).Handler()
	call := func(token, target string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, target, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	unscoped := call(legacy, "/v1/me?user_id=usr-attacker")
	if unscoped.Code != http.StatusOK || !strings.Contains(unscoped.Body.String(), `"id":"`+principal.ID+`"`) ||
		!strings.Contains(unscoped.Body.String(), `"email":"caller@example.test"`) || strings.Contains(unscoped.Body.String(), `"role"`) {
		t.Fatalf("unscoped status=%d body=%s", unscoped.Code, unscoped.Body.String())
	}
	scoped := call(legacy, "/v1/me?workspace_id="+workspace+"&user_id=usr-attacker")
	if scoped.Code != http.StatusOK || !strings.Contains(scoped.Body.String(), `"id":"`+principal.ID+`"`) || !strings.Contains(scoped.Body.String(), `"role":"operator"`) {
		t.Fatalf("scoped status=%d body=%s", scoped.Code, scoped.Body.String())
	}
	for name, token := range map[string]string{"agent": agentValue, "worker": workerCredential} {
		response := call(token, "/v1/me?workspace_id="+workspace)
		if response.Code != http.StatusUnauthorized || strings.Contains(response.Body.String(), principal.Email) {
			t.Fatalf("%s status=%d body=%s", name, response.Code, response.Body.String())
		}
	}
	hidden := call(legacy, "/v1/me?workspace_id=absent")
	if hidden.Code != http.StatusNotFound || strings.Contains(hidden.Body.String(), principal.Email) {
		t.Fatalf("hidden status=%d body=%s", hidden.Code, hidden.Body.String())
	}
}

func TestOwnDisplayNameSessionMutationAndAuditIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "profile-owner-legacy"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Profile Org", Email: "profile@example.test", DisplayName: "Provisioned Name",
	}, legacy); err != nil {
		t.Fatal(err)
	}
	principal, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	actorCtx := store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(principal.ID), Role: core.ActorUser})
	issued, err := st.IssueSignInLink(actorCtx, principal.Email)
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := st.RedeemSignInLink(store.WithActor(t.Context(), store.SystemActor()), issued.Value)
	if err != nil {
		t.Fatal(err)
	}

	handler := httpapi.NewServer(st).Handler()
	request := httptest.NewRequest(http.MethodPut, "http://conveyor.example/v1/me", strings.NewReader(`{"display_name":"  Chosen Name  "}`))
	request.AddCookie(&http.Cookie{Name: "conveyor_session", Value: session.Value})
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Conveyor-CSRF", "1")
	request.Header.Set("Origin", "http://conveyor.example")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"`+principal.ID+`"`) ||
		!strings.Contains(response.Body.String(), `"display_name":"Chosen Name"`) {
		t.Fatalf("session status=%d body=%s", response.Code, response.Body.String())
	}

	bearer := httptest.NewRequest(http.MethodPut, "/v1/me", strings.NewReader(`{"display_name":"Bearer Name"}`))
	bearer.Header.Set("Authorization", "Bearer "+legacy)
	bearer.Header.Set("Content-Type", "application/json")
	bearerResponse := httptest.NewRecorder()
	handler.ServeHTTP(bearerResponse, bearer)
	if bearerResponse.Code != http.StatusBadRequest {
		t.Fatalf("bearer status=%d body=%s", bearerResponse.Code, bearerResponse.Body.String())
	}

	var storedName, actorID, payload string
	if err = st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT u.display_name,e.actor_id,e.payload_json::text
		FROM users u JOIN deployment_events e ON e.kind='identity.display_name_changed'
		WHERE u.id=$1`, principal.ID).Scan(&storedName, &actorID, &payload); err != nil {
		t.Fatal(err)
	}
	if storedName != "Chosen Name" || actorID != store.UserActorID(principal.ID) ||
		strings.Contains(payload, "Chosen Name") || strings.Contains(payload, session.Value) {
		t.Fatalf("stored=%q actor=%q payload=%s", storedName, actorID, payload)
	}
	if _, err = st.SetOwnDisplayName(actorCtx, "usr-attacker", session.ID, "Attacker Name"); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("cross-user update err=%v", err)
	}
}

func TestIdentityBootstrapConcurrentStartsConvergeIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	identity := config.FirstOperatorIdentity{OrganizationName: "Concurrent Org", Email: "owner@example.test", DisplayName: "Owner"}
	var wait sync.WaitGroup
	wait.Add(2)
	results := make(chan bool, 2)
	errors := make(chan error, 2)
	// A start barrier releases both bootstraps together; the advisory lock
	// must still yield exactly one owner and one deployment marker.
	start := make(chan struct{})
	for range 2 {
		go func() {
			defer wait.Done()
			<-start
			seeded, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "shared-legacy-token")
			results <- seeded
			errors <- err
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	close(errors)
	seededCount := 0
	for seeded := range results {
		if seeded {
			seededCount++
		}
	}
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if seededCount != 1 {
		t.Fatalf("concurrent bootstrap seeded count=%d, want 1", seededCount)
	}
	var users, tokens, marked int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT (SELECT count(*) FROM users), (SELECT count(*) FROM user_tokens), (SELECT count(*) FROM user_tokens WHERE deployment_credential)`).Scan(&users, &tokens, &marked); err != nil {
		t.Fatal(err)
	}
	if users != 1 || tokens != 1 || marked != 1 {
		t.Fatalf("concurrent bootstrap rows users=%d tokens=%d marked=%d, want 1/1/1", users, tokens, marked)
	}
}

func TestDeploymentCredentialMarkerMigrationBackfillAndRerunIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 97)
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO users(id,email,display_name,status)
		VALUES('usr_marker_owner','marker-owner@example.test','Marker Owner','active')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO user_tokens(id,user_id,label,token_hash,kind,scope)
		VALUES('pat_legacy_marker','usr_marker_owner','legacy API token',decode(repeat('01',32),'hex'),'user','operator')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateControlPlaneToVersion(store.WithActor(t.Context(), store.SystemActor()), st.pool, 98); err != nil {
		t.Fatalf("apply marker migration: %v", err)
	}

	var marked bool
	var markedCount int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT deployment_credential FROM user_tokens WHERE id='pat_legacy_marker'`).Scan(&marked); err != nil || !marked {
		t.Fatalf("backfilled marker=%t err=%v", marked, err)
	}
	// The legacy label is display-only after migration and may collide.
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO user_tokens(id,user_id,label,token_hash,kind,scope)
		VALUES('pat_label_collision','usr_marker_owner','legacy API token',decode(repeat('02',32),'hex'),'user','operator')`); err != nil {
		t.Fatalf("duplicate display label rejected: %v", err)
	}

	raw, err := migrationFiles.ReadFile("migrations/098_deployment_credential_marker.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql, err := renderMigration(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), string(sql)); err != nil {
		t.Fatalf("rerun marker migration: %v", err)
	}
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM user_tokens WHERE deployment_credential`).Scan(&markedCount); err != nil || markedCount != 1 {
		t.Fatalf("marker count after rerun=%d err=%v", markedCount, err)
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO user_tokens(id,user_id,label,token_hash,kind,scope,deployment_credential)
		VALUES('pat_second_marker','usr_marker_owner','other label',decode(repeat('03',32),'hex'),'user','operator',true)`); err == nil {
		t.Fatal("deployment marker uniqueness accepted a second marked row")
	}
}

func TestIdentityMigrationsUpgradeExistingWorkspaceIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 80)
	workspace := "identity-upgrade-" + core.NewTaskID()
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO workspaces (id,name,config_yaml) VALUES ($1,$1,'')`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO users(id,identity_provider_ref,role) VALUES('phase2-user','legacy-subject','operator')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateControlPlaneToVersion(store.WithActor(t.Context(), store.SystemActor()), st.pool, 0); err != nil {
		t.Fatalf("upgrade from migration 080: %v", err)
	}
	identity := config.FirstOperatorIdentity{OrganizationName: "Upgraded Org", Email: "upgrade-owner@example.test", DisplayName: "Upgrade Owner"}
	if seeded, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "upgrade-legacy-token"); err != nil || !seeded {
		t.Fatalf("upgrade bootstrap seeded=%t err=%v", seeded, err)
	}
	principal, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), "upgrade-legacy-token")
	if err != nil || principal.Email != identity.Email {
		t.Fatalf("upgrade legacy token principal=%+v err=%v", principal, err)
	}
	var legacyUsers, orgs int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT
		(SELECT count(*) FROM users WHERE email LIKE '%@legacy.invalid'),
		(SELECT count(*) FROM orgs)`).Scan(&legacyUsers, &orgs); err != nil || legacyUsers != 1 || orgs != 1 {
		t.Fatalf("upgrade preserved users=%d orgs=%d err=%v", legacyUsers, orgs, err)
	}
	if seeded, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), identity, "upgrade-legacy-token"); err != nil || seeded {
		t.Fatalf("upgrade healthy restart seeded=%t err=%v", seeded, err)
	}
	// Upgrade adds no membership to the established workspace (DEC-75(4)).
	var ownerBindings int
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspace, principal.ID).Scan(&ownerBindings); err != nil || ownerBindings != 0 {
		t.Fatalf("upgrade bootstrap bound the owner count=%d err=%v", ownerBindings, err)
	}
	var orgID string
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT org_id FROM workspaces WHERE id=$1`, workspace).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if orgID != "deployment" {
		t.Fatalf("upgraded workspace org_id=%q, want deployment", orgID)
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `INSERT INTO orgs (id,name) VALUES ('second','Second')`); err == nil {
		t.Fatal("singleton organization constraint accepted a second row")
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `DELETE FROM orgs WHERE id='deployment'`); err == nil {
		t.Fatal("singleton organization could be deleted")
	}
	if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), `UPDATE workspaces SET org_id='missing' WHERE id=$1`, workspace); err == nil {
		t.Fatal("workspace organization foreign key accepted a missing organization")
	}
}

func TestSelfServicePersonalAccessTokensAreOwnerScopedIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "self-service-legacy-token"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Self Service Org", Email: "owner@example.test", DisplayName: "Owner",
	}, legacy); err != nil {
		t.Fatal(err)
	}
	suffix := core.NewTaskID()
	alice, err := st.queries.InsertIdentityUser(store.WithActor(t.Context(), store.SystemActor()), db.InsertIdentityUserParams{ID: "usr_alice_" + suffix, Email: "alice-" + suffix + "@example.test", DisplayName: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.queries.InsertIdentityUser(store.WithActor(t.Context(), store.SystemActor()), db.InsertIdentityUserParams{ID: "usr_bob_" + suffix, Email: "bob-" + suffix + "@example.test", DisplayName: "Bob"})
	if err != nil {
		t.Fatal(err)
	}
	// Each account's first credential is seeded the way provisioning hands one
	// out; from there the surface under test is the only way to mint more.
	aliceSeed, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), alice.ID, "seed")
	if err != nil {
		t.Fatal(err)
	}
	bobSeed, err := st.IssuePersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), bob.ID, "seed")
	if err != nil {
		t.Fatal(err)
	}

	handler := httpapi.NewServer(st).Handler()
	call := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+bearer)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	// The bootstrap credential is marked only in its owner's non-secret list.
	owner, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	ownerListed := call(http.MethodGet, "/v1/tokens", legacy, "")
	var ownerTokens []core.PersonalAccessToken
	if ownerListed.Code != http.StatusOK {
		t.Fatalf("deployment token list status=%d body=%s", ownerListed.Code, ownerListed.Body.String())
	}
	if err := json.Unmarshal(ownerListed.Body.Bytes(), &ownerTokens); err != nil {
		t.Fatalf("decode deployment token list: %v", err)
	}
	if len(ownerTokens) != 1 || ownerTokens[0].UserID != owner.ID || !ownerTokens[0].DeploymentCredential {
		t.Fatalf("deployment token list=%+v", ownerTokens)
	}
	deploymentTokenID := ownerTokens[0].ID
	for _, forbidden := range []string{legacy, "token_hash", `"value"`} {
		if strings.Contains(ownerListed.Body.String(), forbidden) {
			t.Fatalf("deployment token list carried secret material %q: %s", forbidden, ownerListed.Body.String())
		}
	}

	ordinary := call(http.MethodPost, "/v1/tokens", legacy, `{"label":"operator laptop"}`)
	if ordinary.Code != http.StatusCreated {
		t.Fatalf("ordinary operator token status=%d body=%s", ordinary.Code, ordinary.Body.String())
	}
	ownerListed = call(http.MethodGet, "/v1/tokens", legacy, "")
	if err := json.Unmarshal(ownerListed.Body.Bytes(), &ownerTokens); err != nil {
		t.Fatal(err)
	}
	marked := 0
	for _, item := range ownerTokens {
		if item.DeploymentCredential {
			marked++
			if item.ID != deploymentTokenID {
				t.Fatalf("deployment marker moved to ordinary token: %+v", ownerTokens)
			}
		}
	}
	if marked != 1 {
		t.Fatalf("deployment marker count=%d tokens=%+v", marked, ownerTokens)
	}

	spoofed := call(http.MethodPost, "/v1/tokens", legacy, `{"label":"legacy API token"}`)
	if spoofed.Code != http.StatusCreated {
		t.Fatalf("spoof-label issue status=%d body=%s", spoofed.Code, spoofed.Body.String())
	}
	var spoofedToken core.IssuedPersonalAccessToken
	if err := json.Unmarshal(spoofed.Body.Bytes(), &spoofedToken); err != nil {
		t.Fatal(err)
	}
	if spoofedToken.DeploymentCredential {
		t.Fatalf("spoof-label issuance received deployment marker: %+v", spoofedToken)
	}
	ownerListed = call(http.MethodGet, "/v1/tokens", spoofedToken.Value, "")
	if err := json.Unmarshal(ownerListed.Body.Bytes(), &ownerTokens); err != nil {
		t.Fatal(err)
	}
	marked = 0
	for _, item := range ownerTokens {
		if item.DeploymentCredential {
			marked++
			if item.ID != deploymentTokenID {
				t.Fatalf("spoof label moved deployment marker: %+v", ownerTokens)
			}
		}
		if item.ID == spoofedToken.ID && item.DeploymentCredential {
			t.Fatalf("spoofed token listed as deployment credential: %+v", item)
		}
	}
	if marked != 1 {
		t.Fatalf("deployment marker count after label spoof=%d tokens=%+v", marked, ownerTokens)
	}

	// Existing bootstrap rotation re-maps the credential without changing list
	// secrecy; the marker follows the row that now authenticates the env value.
	rotatedLegacy := "self-service-rotated-legacy-token"
	if rotated, rotateErr := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Self Service Org", Email: "owner@example.test", DisplayName: "Owner",
	}, rotatedLegacy); rotateErr != nil || !rotated {
		t.Fatalf("rotate deployment credential rotated=%t err=%v", rotated, rotateErr)
	}
	if stale := call(http.MethodGet, "/v1/tokens", legacy, ""); stale.Code != http.StatusUnauthorized {
		t.Fatalf("pre-rotation env token status=%d body=%s", stale.Code, stale.Body.String())
	}
	if inert := call(http.MethodGet, "/v1/tokens", spoofedToken.Value, ""); inert.Code != http.StatusOK {
		t.Fatalf("spoof-label token was altered by bootstrap rotation: status=%d body=%s", inert.Code, inert.Body.String())
	}
	ownerListed = call(http.MethodGet, "/v1/tokens", rotatedLegacy, "")
	if err := json.Unmarshal(ownerListed.Body.Bytes(), &ownerTokens); err != nil {
		t.Fatal(err)
	}
	marked = 0
	for _, item := range ownerTokens {
		if item.DeploymentCredential {
			marked++
			if item.ID != deploymentTokenID {
				t.Fatalf("rotated deployment marker token=%+v want id=%s", item, deploymentTokenID)
			}
		}
	}
	if marked != 1 || strings.Contains(ownerListed.Body.String(), rotatedLegacy) {
		t.Fatalf("rotated deployment token list=%s", ownerListed.Body.String())
	}

	created := call(http.MethodPost, "/v1/tokens", aliceSeed.Value, `{"label":"laptop"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("issue status=%d body=%s", created.Code, created.Body.String())
	}
	var issued core.IssuedPersonalAccessToken
	if err := json.Unmarshal(created.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	if issued.Value == "" || issued.UserID != alice.ID {
		t.Fatalf("issued token=%+v", issued)
	}
	var storedValues int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM user_tokens WHERE id=$1 AND encode(token_hash,'escape')=$2`, issued.ID, issued.Value).Scan(&storedValues); err != nil {
		t.Fatal(err)
	}
	if storedValues != 0 {
		t.Fatal("issued token value was persisted in cleartext")
	}
	var issueEvents int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM deployment_events
		WHERE kind='identity.personal_token_issued'
		  AND actor_id=$1 AND actor_role='human'
		  AND payload_json=jsonb_build_object('credential_id',$2::text,'label','laptop')
		  AND payload_json::text NOT LIKE $3`, store.UserActorID(alice.ID), issued.ID, "%"+issued.Value+"%").Scan(&issueEvents); err != nil || issueEvents != 1 {
		t.Fatalf("personal-token issue audit count=%d err=%v", issueEvents, err)
	}

	// The new credential authenticates, and listing never reproduces its value.
	listed := call(http.MethodGet, "/v1/tokens", issued.Value, "")
	if listed.Code != http.StatusOK || strings.Contains(listed.Body.String(), issued.Value) {
		t.Fatalf("list status=%d body=%s", listed.Code, listed.Body.String())
	}
	var aliceTokens []core.PersonalAccessToken
	if err := json.Unmarshal(listed.Body.Bytes(), &aliceTokens); err != nil {
		t.Fatal(err)
	}
	if len(aliceTokens) != 2 {
		t.Fatalf("alice tokens=%+v", aliceTokens)
	}
	for _, item := range aliceTokens {
		if item.UserID != alice.ID || item.RevokedAt != nil {
			t.Fatalf("alice token=%+v", item)
		}
	}

	// Bob sees only his own, and cannot revoke one of Alice's.
	bobListed := call(http.MethodGet, "/v1/tokens", bobSeed.Value, "")
	if bobListed.Code != http.StatusOK || strings.Contains(bobListed.Body.String(), issued.ID) {
		t.Fatalf("bob list status=%d body=%s", bobListed.Code, bobListed.Body.String())
	}
	var bobTokens []core.PersonalAccessToken
	if err := json.Unmarshal(bobListed.Body.Bytes(), &bobTokens); err != nil {
		t.Fatal(err)
	}
	for _, item := range bobTokens {
		if item.DeploymentCredential {
			t.Fatalf("deployment marker leaked to another owner: %+v", bobTokens)
		}
	}
	if crossUser := call(http.MethodDelete, "/v1/tokens/"+issued.ID, bobSeed.Value, ""); crossUser.Code != http.StatusNotFound {
		t.Fatalf("cross-user revocation status=%d body=%s", crossUser.Code, crossUser.Body.String())
	}
	if survived := call(http.MethodGet, "/v1/tokens", issued.Value, ""); survived.Code != http.StatusOK {
		t.Fatalf("alice token stopped working after another user's revocation attempt: status=%d", survived.Code)
	}

	// Self-revocation fails the credential closed and is still listed as revoked.
	if revoked := call(http.MethodDelete, "/v1/tokens/"+issued.ID, aliceSeed.Value, ""); revoked.Code != http.StatusNoContent {
		t.Fatalf("self revocation status=%d body=%s", revoked.Code, revoked.Body.String())
	}
	if closed := call(http.MethodGet, "/v1/tokens", issued.Value, ""); closed.Code != http.StatusUnauthorized {
		t.Fatalf("revoked credential status=%d body=%s", closed.Code, closed.Body.String())
	}
	if _, err := st.VerifyCredential(store.WithActor(t.Context(), store.SystemActor()), issued.Value); !errors.Is(err, ErrInvalidPersonalAccessToken) {
		t.Fatalf("revoked credential verification err=%v", err)
	}
	after := call(http.MethodGet, "/v1/tokens", aliceSeed.Value, "")
	if err := json.Unmarshal(after.Body.Bytes(), &aliceTokens); err != nil {
		t.Fatal(err)
	}
	var revokedRows int
	for _, item := range aliceTokens {
		if item.ID == issued.ID && item.RevokedAt != nil {
			revokedRows++
		}
	}
	if revokedRows != 1 || strings.Contains(after.Body.String(), issued.Value) {
		t.Fatalf("post-revocation list=%s", after.Body.String())
	}
	var revokeEvents int
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT count(*) FROM deployment_events
		WHERE kind='identity.personal_token_revoked'
		  AND actor_id=$1 AND actor_role='human'
		  AND payload_json=jsonb_build_object('credential_id',$2::text,'label','laptop')
		  AND payload_json::text NOT LIKE $3`, store.UserActorID(alice.ID), issued.ID, "%"+issued.Value+"%").Scan(&revokeEvents); err != nil || revokeEvents != 1 {
		t.Fatalf("personal-token revoke audit count=%d err=%v", revokeEvents, err)
	}
	for _, statement := range []string{
		`UPDATE deployment_events SET actor_id='tampered' WHERE payload_json->>'credential_id'=$1`,
		`DELETE FROM deployment_events WHERE payload_json->>'credential_id'=$1`,
	} {
		if _, err := st.pool.Exec(store.WithActor(t.Context(), store.SystemActor()), statement, issued.ID); err == nil {
			t.Fatalf("deployment token audit accepted append-only mutation: %s", statement)
		}
	}

	// A stored agent row shares the user_tokens table but is refused at
	// verification: it can neither enumerate nor mint its owner's tokens.
	_, agentValue := seedStoredAgentCredential(t, store.WithActor(t.Context(), store.SystemActor()), st, alice.ID, "execution", false)
	for _, route := range [][3]string{
		{http.MethodGet, "/v1/tokens", ""},
		{http.MethodPost, "/v1/tokens", `{"label":"smuggled"}`},
		{http.MethodDelete, "/v1/tokens/" + aliceSeed.ID, ""},
	} {
		if response := call(route[0], route[1], agentValue, route[2]); response.Code != http.StatusUnauthorized {
			t.Fatalf("agent credential %s %s status=%d body=%s", route[0], route[1], response.Code, response.Body.String())
		}
	}
}

// identityFixtureShared says which stores can share the one migrated schema: a
// store at every migration. A bound names a history that the shared schema has
// already passed.
func identityFixtureShared(maxVersion int) bool { return maxVersion == 0 }

// newIdentityIntegrationStore returns an empty store at maxVersion, or at every
// migration for zero. A test at every migration gets the shared schema, reset.
// It must not change the schema, because the reset restores rows and sequences
// only. A test that does, or that reads how its schema was installed, calls
// newInstalledIdentityStore instead.
func newIdentityIntegrationStore(t *testing.T, maxVersion int) *Store {
	t.Helper()
	if identityFixtureShared(maxVersion) {
		return conformanceStore(t)
	}
	return newInstalledIdentityStore(t, maxVersion)
}

// newInstalledIdentityStore runs the real migrations up to maxVersion, or all
// of them for zero, in a new schema that only this test uses.
func newInstalledIdentityStore(t *testing.T, maxVersion int) *Store {
	t.Helper()
	databaseURL := integrationDatabaseURL(t)
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "identity_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := migrateControlPlaneToVersion(store.WithActor(t.Context(), store.SystemActor()), pool, maxVersion); err != nil {
		t.Fatalf("migrate identity fixture to %d: %v", maxVersion, err)
	}
	return newStore(pool)
}

// TestIdentityRouteModel checks the routing decision without a database.
func TestIdentityRouteModel(t *testing.T) {
	files, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".sql") {
			continue
		}
		version, err := migrationVersion(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if checked++; identityFixtureShared(version) {
			t.Fatalf("a store bound to migration %d uses the shared schema", version)
		}
	}
	if checked == 0 || !identityFixtureShared(0) {
		t.Fatalf("checked %d migrations, shared at every migration = %t", checked, identityFixtureShared(0))
	}
}

// TestIdentityFixtureRoutes proves which schema and which migration ledger
// each kind of fixture gets.
func TestIdentityFixtureRoutes(t *testing.T) {
	type route struct {
		schema string
		newest int
	}
	read := func(st *Store) (got route) {
		t.Helper()
		if err := st.pool.QueryRow(t.Context(), `SELECT current_schema()::text, max(version) FROM conveyor_schema_migrations`).Scan(&got.schema, &got.newest); err != nil {
			t.Fatal(err)
		}
		return got
	}
	const bound = 80
	shared := read(newIdentityIntegrationStore(t, 0))
	if shared.schema != conformanceSchema.name || shared.newest <= bound {
		t.Fatalf("an ordinary fixture has %+v, want schema %s at every migration", shared, conformanceSchema.name)
	}
	again := read(newIdentityIntegrationStore(t, 0))
	if again != shared {
		t.Fatalf("a second ordinary fixture has %+v, want %+v", again, shared)
	}
	bounded := read(newIdentityIntegrationStore(t, bound))
	if bounded.newest != bound || bounded.schema == shared.schema {
		t.Fatalf("a fixture bound to %d has %+v", bound, bounded)
	}
	installed := read(newInstalledIdentityStore(t, 0))
	if installed.newest != shared.newest || installed.schema == shared.schema || installed.schema == bounded.schema {
		t.Fatalf("an installed fixture has %+v, want migration %d in a schema of its own", installed, shared.newest)
	}
}
