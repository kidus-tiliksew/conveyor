package store

import (
	"bytes"
	"crypto/sha256"
	"maps"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// adminRuleMarkerForTest returns the one stored deployment marker.
func adminRuleMarkerForTest(t *testing.T, m *volatileMemory) identityCredential {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var markers []identityCredential
	for _, credential := range m.credentials {
		if credential.DeploymentCredential {
			markers = append(markers, credential)
		}
	}
	if len(markers) != 1 {
		t.Fatalf("deployment markers=%d, want 1", len(markers))
	}
	return markers[0]
}

// adminRuleBindingsForTest copies every stored workspace role binding.
func adminRuleBindingsForTest(m *volatileMemory) map[memoryScopedKey]workspaceBinding {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return maps.Clone(m.memberships)
}

// TestAdminRuleMarkerRepairMemory proves that bootstrap repairs a deployment
// marker with a wrong kind or a wrong scope for the same owner and changes no
// workspace role binding (DEC-275; component-identity-membership).
func TestAdminRuleMarkerRepairMemory(t *testing.T) {
	backend := NewVolatileBackend()
	t.Cleanup(backend.Close)
	m := backend.(*volatileMemory)
	const token, workspace = "admin-rule-repair-token", "admin-rule-repair"
	hash := sha256.Sum256([]byte(token))
	ctx := WithActor(t.Context(), SystemActor())
	if _, err := m.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Repair", Email: "repair-owner@example.test", DisplayName: "Repair Owner"}, token); err != nil {
		t.Fatal(err)
	}
	owner, err := m.VerifyPersonalAccessToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := WithCredential(ctx, core.AuthenticatedCredential{ID: "admin-rule", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	ownerCtx = WithActor(ownerCtx, Actor{ID: UserActorID(owner.ID), Role: core.ActorUser})
	if _, err := m.CreateWorkspace(WithWorkspace(ownerCtx, workspace), workspace, "Admin Rule Repair", &config.Config{Workspace: workspace}); err != nil {
		t.Fatal(err)
	}
	maintainer, err := m.ProvisionIdentityUser(ownerCtx, "repair-maintainer@example.test", "Repair Maintainer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.GrantWorkspaceRole(ownerCtx, maintainer.Email, workspace, core.WorkspaceRoleMaintainer); err != nil {
		t.Fatal(err)
	}
	for userID, want := range map[string]core.WorkspaceRole{owner.ID: core.WorkspaceRoleOperator, maintainer.ID: core.WorkspaceRoleMaintainer} {
		if caller, err := m.GetCallerIdentity(ctx, userID, workspace); err != nil || caller.Role != want {
			t.Fatalf("seeded role of %s=%q err=%v, want %s", userID, caller.Role, err, want)
		}
	}

	for _, row := range []struct {
		name  string
		kind  core.CredentialKind
		scope core.CredentialScope
	}{
		{"wrong kind", retiredAgentCredentialKind, core.CredentialScopeOperator},
		{"wrong scope", core.CredentialUser, core.CredentialScopeUser},
	} {
		t.Run(row.name, func(t *testing.T) {
			healthy := adminRuleMarkerForTest(t, m)
			if healthy.Kind != core.CredentialUser || healthy.Scope != core.CredentialScopeOperator || healthy.UserID != owner.ID {
				t.Fatalf("marker before corruption kind=%s scope=%s owner=%s", healthy.Kind, healthy.Scope, healthy.UserID)
			}
			corrupted := healthy
			corrupted.Kind, corrupted.Scope = row.kind, row.scope
			m.mu.Lock()
			m.credentials[corrupted.ID] = corrupted
			m.mu.Unlock()
			if seeded := adminRuleMarkerForTest(t, m); seeded.ID != healthy.ID || seeded.Kind != row.kind || seeded.Scope != row.scope || seeded.UserID != owner.ID || !bytes.Equal(seeded.TokenHash, hash[:]) {
				t.Fatalf("corrupted marker id=%s kind=%s scope=%s owner=%s, want %s, %s, %s and %s with the same hash", seeded.ID, seeded.Kind, seeded.Scope, seeded.UserID, healthy.ID, row.kind, row.scope, owner.ID)
			}
			before := adminRuleBindingsForTest(m)

			changed, err := m.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Other", Email: "repair-other@example.test", DisplayName: "Repair Other"}, token)
			if err != nil || !changed {
				t.Fatalf("repair changed=%t err=%v, want a change", changed, err)
			}
			repaired := adminRuleMarkerForTest(t, m)
			if repaired.Kind != core.CredentialUser {
				t.Fatalf("marker kind not user: %q", repaired.Kind)
			}
			if repaired.Scope != core.CredentialScopeOperator {
				t.Fatalf("marker scope not operator: %q", repaired.Scope)
			}
			if repaired.UserID != owner.ID {
				t.Fatalf("marker owner changed from %s to %s", owner.ID, repaired.UserID)
			}
			after := adminRuleBindingsForTest(m)
			if len(before) < 2 {
				t.Fatalf("binding snapshot holds %d bindings, want at least 2", len(before))
			}
			if !maps.Equal(before, after) {
				t.Fatalf("repair changed binding snapshot: before=%v after=%v", before, after)
			}
		})
	}
}
