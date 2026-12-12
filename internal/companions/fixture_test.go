package companions

import (
	"context"
	"crypto/rand"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// fixture is a volatile backend with a generated process key, workspace
// alpha, and an active operator who owns the connections it creates.
type fixture struct {
	st       store.Backend
	system   context.Context
	operator string
	opCtx    context.Context
	ownerCtx context.Context
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	system := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, "alpha"), &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	const ownerPAT = "companions-fixture-owner"
	if _, err := st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Companions", Email: "owner@example.test", DisplayName: "Owner"}, ownerPAT); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(system, ownerPAT)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "owner", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	f := fixture{st: st, system: store.WithWorkspace(system, "alpha"), ownerCtx: ownerCtx}
	f.operator = f.member(t, "operator@example.test", core.WorkspaceRoleOperator)
	f.opCtx = store.WithWorkspace(store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "op", OwnerUserID: f.operator, Kind: core.CredentialUser}), store.Actor{ID: store.UserActorID(f.operator), Role: core.ActorUser}), "alpha")
	return f
}

func (f fixture) member(t *testing.T, email string, role core.WorkspaceRole) string {
	t.Helper()
	user, err := f.st.ProvisionIdentityUser(f.ownerCtx, email, "Display "+email)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.GrantWorkspaceRole(f.ownerCtx, email, "alpha", role); err != nil {
		t.Fatal(err)
	}
	return user.ID
}

func (f fixture) create(t *testing.T, name string, input store.CompanionConnectionInput) store.IssuedCompanionConnection {
	t.Helper()
	input.Name, input.OwnerUserID = name, f.operator
	issued, err := f.st.CreateCompanionConnection(f.opCtx, "alpha", input)
	if err != nil {
		t.Fatal(err)
	}
	return issued
}
