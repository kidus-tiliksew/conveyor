package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// Instance administration and membership preservation on PostgreSQL
// (req-accounts-and-membership AC-1.3, AC-1.4, AC-1.5, AC-4.3; DEC-75;
// component-identity-membership, Verification). Every case uses its own
// schema through newIdentityIntegrationStore.

var instanceOwnerIdentity = config.FirstOperatorIdentity{OrganizationName: "Instance Org", Email: "instance-owner@example.test", DisplayName: "Instance Owner"}

func instanceUserContext(base context.Context, userID string) context.Context {
	ctx := store.WithCredential(base, core.AuthenticatedCredential{ID: "fixture-" + userID, OwnerUserID: userID, Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser})
}

func instanceSystemContext(base context.Context) context.Context {
	return store.WithActor(base, store.Actor{ID: "system", Role: core.ActorSystem})
}

func instanceRole(t *testing.T, st *Store, userID, workspaceID string) string {
	t.Helper()
	var role string
	err := st.pool.QueryRow(t.Context(), `SELECT role FROM workspace_role_bindings WHERE user_id=$1 AND workspace_id=$2`, userID, workspaceID).Scan(&role)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return role
}

func countRows(t *testing.T, st *Store, query string, args ...any) int {
	t.Helper()
	var count int
	if err := st.pool.QueryRow(t.Context(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestInstanceAdministrationHTTPIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx := instanceSystemContext(t.Context())
	if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "instance-owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "instance-owner-token")
	if err != nil {
		t.Fatal(err)
	}
	workspace := "instance-" + core.NewTaskID()
	if _, err := st.CreateWorkspace(instanceSystemContext(store.WithWorkspace(ctx, workspace)), workspace, "Instance Workspace", isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, `SELECT count(*) FROM workspace_role_bindings WHERE user_id=$1`, owner.ID) != 0 {
		t.Fatal("owner must start without bindings")
	}
	nonowner, err := st.ProvisionIdentityUser(ctx, "instance-operator@example.test", "Instance Operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, owner.ID), nonowner.Email, workspace, core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	nonownerPAT, err := st.IssuePersonalAccessToken(ctx, nonowner.ID, "nonowner")
	if err != nil {
		t.Fatal(err)
	}
	// A contributor-only account holds no operator binding anywhere, so it is
	// neither the principal nor a workspace creator (DEC-75(2)).
	contributor, err := st.ProvisionIdentityUser(ctx, "instance-contributor@example.test", "Instance Contributor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, owner.ID), contributor.Email, workspace, core.WorkspaceRoleContributor); err != nil {
		t.Fatal(err)
	}
	contributorPAT, err := st.IssuePersonalAccessToken(ctx, contributor.ID, "contributor")
	if err != nil {
		t.Fatal(err)
	}
	ownerPAT, err := st.IssuePersonalAccessToken(ctx, owner.ID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewServer(st)
	server.Workspaces, server.Deployment = st, &config.Config{}
	handler := server.Handler()
	call := func(token, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	notFound := "{\"error\":\"workspace_not_found\",\"message\":\"Conveyor cannot open this workspace.\",\"unchanged\":\"This request changed nothing.\",\"next_step\":{\"actor\":\"operator\",\"text\":\"Choose a workspace from your workspace list.\"}}\n"
	// Provisioning stays owner-only: the nonowner operator is refused there.
	// The contributor-only account is refused on both routes.
	refusals := []struct{ token, path, body string }{
		{nonownerPAT.Value, "/v1/users", `{"email":"refused@example.test","display_name":"Refused"}`},
		{nonownerPAT.Value, "/v1/users", `{"email":"instance-owner@example.test","display_name":"Existing"}`},
		{contributorPAT.Value, "/v1/users", `{"email":"refused@example.test","display_name":"Refused"}`},
		{contributorPAT.Value, "/v1/workspaces", `{"id":"refused-workspace","name":"Refused"}`},
		{contributorPAT.Value, "/v1/workspaces", `{"id":"` + workspace + `","name":"Collision"}`},
	}
	for _, request := range refusals {
		if response := call(request.token, request.path, request.body); response.Code != http.StatusNotFound || response.Body.String() != notFound {
			t.Fatalf("refused %s %s status=%d body=%q", request.path, request.body, response.Code, response.Body.String())
		}
	}
	if countRows(t, st, `SELECT count(*) FROM users WHERE email='refused@example.test'`) != 0 || countRows(t, st, `SELECT count(*) FROM workspaces WHERE id='refused-workspace'`) != 0 {
		t.Fatal("refused requests wrote rows")
	}

	if _, err := st.pool.Exec(ctx, `INSERT INTO users(id,email,display_name,status) VALUES('usr_inactive_instance','inactive-instance@example.test','Inactive','deactivated')`); err != nil {
		t.Fatal(err)
	}
	ack := "{\"accepted\":true}\n"
	for _, body := range []string{
		`{"email":"fresh-instance@example.test","display_name":"Fresh"}`,
		`{"email":"INSTANCE-OPERATOR@example.test","display_name":"Renamed"}`,
		`{"email":"inactive-instance@example.test","display_name":"Reactivate"}`,
	} {
		if response := call(ownerPAT.Value, "/v1/users", body); response.Code != http.StatusOK || response.Body.String() != ack {
			t.Fatalf("owner provisioning %s status=%d body=%q", body, response.Code, response.Body.String())
		}
	}
	var name, status string
	if err := st.pool.QueryRow(ctx, `SELECT display_name,status FROM users WHERE id=$1`, nonowner.ID).Scan(&name, &status); err != nil || name != "Instance Operator" || status != "active" {
		t.Fatalf("existing account changed name=%q status=%q err=%v", name, status, err)
	}
	if err := st.pool.QueryRow(ctx, `SELECT status FROM users WHERE id='usr_inactive_instance'`).Scan(&status); err != nil || status != "deactivated" {
		t.Fatalf("deactivated account status=%q err=%v", status, err)
	}

	created := "created-" + core.NewTaskID()
	if response := call(ownerPAT.Value, "/v1/workspaces", `{"id":"`+created+`","name":"Created Workspace"}`); response.Code != http.StatusCreated {
		t.Fatalf("owner creation status=%d body=%s", response.Code, response.Body.String())
	}
	if role := instanceRole(t, st, owner.ID, created); role != "operator" {
		t.Fatalf("creator binding=%q", role)
	}
	var actorID string
	if err := st.pool.QueryRow(ctx, `SELECT actor_id FROM events WHERE workspace_id=$1 AND kind='workspace.created'`, created).Scan(&actorID); err != nil || actorID != store.UserActorID(owner.ID) {
		t.Fatalf("creation actor=%q err=%v", actorID, err)
	}
	// A nonowner operator is a workspace creator: it becomes operator of
	// the workspace it creates, and the event names it as the actor.
	operatorCreated := "operator-created-" + core.NewTaskID()
	if response := call(nonownerPAT.Value, "/v1/workspaces", `{"id":"`+operatorCreated+`","name":"Operator Created"}`); response.Code != http.StatusCreated {
		t.Fatalf("nonowner operator creation status=%d body=%s", response.Code, response.Body.String())
	}
	if role := instanceRole(t, st, nonowner.ID, operatorCreated); role != "operator" {
		t.Fatalf("nonowner creator binding=%q", role)
	}
	if role := instanceRole(t, st, owner.ID, operatorCreated); role != "" {
		t.Fatalf("nonowner creation bound the owner as %q", role)
	}
	if err := st.pool.QueryRow(ctx, `SELECT actor_id FROM events WHERE workspace_id=$1 AND kind='workspace.created'`, operatorCreated).Scan(&actorID); err != nil || actorID != store.UserActorID(nonowner.ID) {
		t.Fatalf("nonowner creation actor=%q err=%v", actorID, err)
	}

	// The owner and the nonowner creator receive the same opaque conflict for
	// an ID collision, a normalized-name collision, and a collision with a
	// workspace hidden from them, and a collision leaves no partial rows
	// (AC-1.5; DEC-75(7)).
	conflict := "{\"error\":\"workspace_conflict\",\"message\":\"workspace could not be created\"}\n"
	workspaces := countRows(t, st, `SELECT count(*) FROM workspaces`)
	bindings := countRows(t, st, `SELECT count(*) FROM workspace_role_bindings`)
	createdEvents := countRows(t, st, `SELECT count(*) FROM events WHERE kind='workspace.created'`)
	for caller, token := range map[string]string{"owner": ownerPAT.Value, "nonowner operator": nonownerPAT.Value} {
		for _, body := range []string{
			`{"id":"` + created + `","name":"Other"}`,
			`{"id":"name-collision-ws","name":"  CREATED WORKSPACE "}`,
			`{"id":"` + workspace + `","name":"Hidden"}`,
			`{"id":"` + operatorCreated + `","name":"Hidden From Owner"}`,
		} {
			if response := call(token, "/v1/workspaces", body); response.Code != http.StatusConflict || response.Body.String() != conflict {
				t.Fatalf("%s collision %s status=%d body=%q", caller, body, response.Code, response.Body.String())
			}
		}
	}
	if countRows(t, st, `SELECT count(*) FROM workspaces`) != workspaces || countRows(t, st, `SELECT count(*) FROM workspace_role_bindings`) != bindings || countRows(t, st, `SELECT count(*) FROM events WHERE kind='workspace.created'`) != createdEvents {
		t.Fatal("a collision wrote a workspace, binding, or creation event")
	}
	if countRows(t, st, `SELECT count(*) FROM workspaces WHERE id='name-collision-ws'`) != 0 {
		t.Fatal("a normalized-name collision persisted its workspace")
	}
}

// reopenIdentityStore opens a new pool on the same schema, as a restarted
// daemon would.
func reopenIdentityStore(t *testing.T, st *Store) *Store {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(context.Background(), st.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return newStore(pool)
}

func TestBootstrapMembershipPersistenceIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx := instanceSystemContext(t.Context())
	if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "persist-one"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "persist-one")
	if err != nil {
		t.Fatal(err)
	}
	first := "persist-first-" + core.NewTaskID()
	if seeded, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, first), isolationConfig(first)); err != nil || !seeded {
		t.Fatalf("first workspace seeded=%t err=%v", seeded, err)
	}
	second, err := st.ProvisionIdentityUser(ctx, "persist-second@example.test", "Second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, owner.ID), second.Email, first, core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, second.ID), owner.Email, first, core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	excluded := "persist-excluded-" + core.NewTaskID()
	if _, err := st.CreateWorkspace(instanceSystemContext(store.WithWorkspace(ctx, excluded)), excluded, excluded, isolationConfig(excluded)); err != nil {
		t.Fatal(err)
	}
	revoked := "persist-revoked-" + core.NewTaskID()
	if _, err := st.CreateWorkspace(instanceUserContext(store.WithWorkspace(ctx, revoked), owner.ID), revoked, revoked, isolationConfig(revoked)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, owner.ID), second.Email, revoked, core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeWorkspaceRole(instanceUserContext(store.WithWorkspace(ctx, revoked), second.ID), owner.ID, revoked); err != nil {
		t.Fatal(err)
	}
	check := func(step string, current *Store) {
		t.Helper()
		if role := instanceRole(t, current, owner.ID, first); role != "viewer" {
			t.Fatalf("%s: demoted owner role=%q", step, role)
		}
		for _, workspace := range []string{excluded, revoked} {
			if role := instanceRole(t, current, owner.ID, workspace); role != "" {
				t.Fatalf("%s: owner restored as %s in %s", step, role, workspace)
			}
		}
		if healed := countRows(t, current, `SELECT count(*) FROM deployment_events WHERE kind='identity.legacy_bindings_healed'`); healed != 0 {
			t.Fatalf("%s: healing events=%d", step, healed)
		}
	}
	check("before restart", st)
	reopened := reopenIdentityStore(t, st)
	if changed, err := reopened.BootstrapIdentity(ctx, instanceOwnerIdentity, "persist-one"); err != nil || changed {
		t.Fatalf("unchanged restart changed=%t err=%v", changed, err)
	}
	if _, err := reopened.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, first), isolationConfig(first)); err != nil {
		t.Fatal(err)
	}
	check("unchanged restart", reopened)
	rotatedStore := reopenIdentityStore(t, reopened)
	if changed, err := rotatedStore.BootstrapIdentity(ctx, instanceOwnerIdentity, "persist-two"); err != nil || !changed {
		t.Fatalf("rotated restart changed=%t err=%v", changed, err)
	}
	check("rotated restart", rotatedStore)
	if current, err := rotatedStore.VerifyPersonalAccessToken(ctx, "persist-two"); err != nil || current.ID != owner.ID {
		t.Fatalf("rotation owner=%+v err=%v", current, err)
	}
	// Workspace events keep their scope and credential-derived or system
	// actors: the demotion by the second operator, the system creation.
	var demotionActor, creationActor string
	if err := rotatedStore.pool.QueryRow(ctx, `SELECT actor_id FROM events WHERE workspace_id=$1 AND kind='workspace.membership_granted' AND payload_json->>'role'='viewer'`, first).Scan(&demotionActor); err != nil || demotionActor != store.UserActorID(second.ID) {
		t.Fatalf("demotion actor=%q err=%v", demotionActor, err)
	}
	if err := rotatedStore.pool.QueryRow(ctx, `SELECT actor_id FROM events WHERE workspace_id=$1 AND kind='workspace.created'`, excluded).Scan(&creationActor); err != nil || creationActor != "system" {
		t.Fatalf("system creation actor=%q err=%v", creationActor, err)
	}
	if rotations := countRows(t, rotatedStore, `SELECT count(*) FROM deployment_events WHERE kind='identity.legacy_token_rotated' AND actor_id='system' AND actor_role='system'`); rotations != 1 {
		t.Fatalf("rotation audit rows=%d", rotations)
	}
}

func TestBootstrapMembershipSerializationIntegration(t *testing.T) {
	t.Run("ChangeCommitsWhileBootstrapHolds", func(t *testing.T) {
		st := newIdentityIntegrationStore(t, 0)
		ctx := instanceSystemContext(t.Context())
		if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "serial-zero"); err != nil {
			t.Fatal(err)
		}
		owner, err := st.VerifyPersonalAccessToken(ctx, "serial-zero")
		if err != nil {
			t.Fatal(err)
		}
		workspace := "serial-" + core.NewTaskID()
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, workspace), isolationConfig(workspace)); err != nil {
			t.Fatal(err)
		}
		second, err := st.ProvisionIdentityUser(ctx, "serial-second@example.test", "Second")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, owner.ID), second.Email, workspace, core.WorkspaceRoleOperator); err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			stage, token, want string
			change             func() error
		}{
			{store.IdentityHookBootstrapLocked, "serial-one", "viewer", func() error {
				_, err := st.GrantWorkspaceRole(instanceUserContext(ctx, second.ID), owner.Email, workspace, core.WorkspaceRoleViewer)
				return err
			}},
			{store.IdentityHookBootstrapBeforeCommit, "serial-two", "", func() error {
				return st.RevokeWorkspaceRole(instanceUserContext(store.WithWorkspace(ctx, workspace), second.ID), owner.ID, workspace)
			}},
		} {
			// Membership writes do not take the bootstrap lock, so the hook
			// waits until the change has committed before bootstrap resumes.
			hooked := store.WithIdentityTestHook(ctx, func(stage string) error {
				if stage == test.stage {
					return test.change()
				}
				return nil
			})
			if changed, err := st.BootstrapIdentity(hooked, instanceOwnerIdentity, test.token); err != nil || !changed {
				t.Fatalf("%s: bootstrap changed=%t err=%v", test.stage, changed, err)
			}
			if role := instanceRole(t, st, owner.ID, workspace); role != test.want {
				t.Fatalf("%s: owner role=%q want %q", test.stage, role, test.want)
			}
			if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, test.token); err != nil {
				t.Fatal(err)
			}
			if role := instanceRole(t, st, owner.ID, workspace); role != test.want {
				t.Fatalf("%s: later restart role=%q want %q", test.stage, role, test.want)
			}
		}
	})
	t.Run("ConcurrentFirstStarts", func(t *testing.T) {
		st := newIdentityIntegrationStore(t, 0)
		start := make(chan struct{})
		var wait sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				<-start
				_, err := st.BootstrapIdentity(instanceSystemContext(t.Context()), instanceOwnerIdentity, "concurrent-first")
				errs <- err
			}()
		}
		close(start)
		wait.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if users, markers := countRows(t, st, `SELECT count(*) FROM users`), countRows(t, st, `SELECT count(*) FROM user_tokens WHERE deployment_credential`); users != 1 || markers != 1 {
			t.Fatalf("concurrent first starts users=%d markers=%d", users, markers)
		}
	})
	t.Run("InjectedFailureRollsBackRotation", func(t *testing.T) {
		st := newIdentityIntegrationStore(t, 0)
		ctx := instanceSystemContext(t.Context())
		if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "rollback-one"); err != nil {
			t.Fatal(err)
		}
		before := countRows(t, st, `SELECT count(*) FROM deployment_events`)
		injected := errors.New("injected before commit")
		failing := store.WithIdentityTestHook(ctx, func(stage string) error {
			if stage == store.IdentityHookBootstrapBeforeCommit {
				return injected
			}
			return nil
		})
		if _, err := st.BootstrapIdentity(failing, instanceOwnerIdentity, "rollback-two"); !errors.Is(err, injected) {
			t.Fatalf("injected err=%v", err)
		}
		var hash []byte
		if err := st.pool.QueryRow(ctx, `SELECT token_hash FROM user_tokens WHERE deployment_credential`).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		want := sha256.Sum256([]byte("rollback-one"))
		if string(hash) != string(want[:]) {
			t.Fatal("rolled-back rotation changed the credential hash")
		}
		if after := countRows(t, st, `SELECT count(*) FROM deployment_events`); after != before {
			t.Fatalf("rolled-back rotation wrote events before=%d after=%d", before, after)
		}
	})
}

func TestFreshDeploymentBootstrapIntegration(t *testing.T) {
	storetest.RunFreshDeploymentBootstrap(t, storetest.FreshDeployment{
		Open: func(t *testing.T) store.Backend { return newIdentityIntegrationStore(t, 0) },
		Deactivate: func(t *testing.T, backend store.Backend, userID string) {
			if _, err := backend.(*Store).pool.Exec(t.Context(), `UPDATE users SET status='deactivated' WHERE id=$1`, userID); err != nil {
				t.Fatal(err)
			}
		},
		DeploymentEvents: func(t *testing.T, backend store.Backend, kind string) int {
			return countRows(t, backend.(*Store), `SELECT count(*) FROM deployment_events WHERE kind=$1`, kind)
		},
	})
}

func accountOwnerFixture(t *testing.T, st *Store, token string) (context.Context, core.IdentityUser) {
	t.Helper()
	ctx := instanceSystemContext(t.Context())
	if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, token); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, owner
}

// TestAccountHostRecoveryIntegration proves that the host command brings back
// a deactivated instance administrator, also when the deployment token itself
// is revoked, and that the administrator is protected again afterwards.
// case: AC-1.6
func TestAccountHostRecoveryIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx, owner := accountOwnerFixture(t, st, "account-recovery")
	pat, err := st.IssuePersonalAccessToken(ctx, owner.ID, "separate")
	if err != nil {
		t.Fatal(err)
	}
	if tag, err := st.pool.Exec(ctx, `UPDATE user_tokens SET revoked_at=now() WHERE deployment_credential`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("revoke the deployment token: rows=%d err=%v", tag.RowsAffected(), err)
	}
	if _, err := st.DeactivateIdentityUser(ctx, owner.ID); err != nil {
		t.Fatal(err)
	}
	ownerCtx := instanceUserContext(t.Context(), owner.ID)
	if admin, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || admin {
		t.Fatalf("the deactivated owner administers=%v err=%v", admin, err)
	}
	if _, err := st.VerifyPersonalAccessToken(ctx, pat.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("the deactivated owner's token: %v", err)
	}
	if _, err := st.ReactivateAccount(ownerCtx, owner.Email); !errors.Is(err, store.ErrInstanceAdministrationRequired) {
		t.Fatalf("the deactivated owner's own reactivation: %v", err)
	}
	if events := countRows(t, st, `SELECT count(*) FROM deployment_events WHERE kind LIKE 'identity.account_%'`); events != 0 {
		t.Fatalf("refused acts recorded %d events", events)
	}

	result, err := st.ReactivateAccount(store.WithActor(t.Context(), store.HostAccountActor()), owner.Email)
	if err != nil || result.Status != "active" || result.WorkspacesWithoutActiveOperator == nil || len(result.WorkspacesWithoutActiveOperator) != 0 || result.OtherWorkspacesWithoutActiveOperator != 0 {
		t.Fatalf("host recovery answered %+v, %v", result, err)
	}
	if events := countRows(t, st, `SELECT count(*) FROM deployment_events WHERE kind='identity.account_reactivated' AND actor_id='conveyor-cli' AND actor_role='system' AND payload_json=jsonb_build_object('user_id',$1::text,'email',$2::text)`, owner.ID, owner.Email); events != 1 {
		t.Fatalf("host recovery recorded %d matching events, want 1", events)
	}
	if admin, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || !admin {
		t.Fatalf("the recovered owner administers=%v err=%v", admin, err)
	}
	if _, err := st.VerifyPersonalAccessToken(ctx, pat.Value); err != nil {
		t.Fatalf("the recovered owner's token: %v", err)
	}
	if _, err := st.DeactivateAccount(ownerCtx, owner.Email); !errors.Is(err, store.ErrInstanceAdministratorProtected) {
		t.Fatalf("the recovered owner's own deactivation: %v", err)
	}
}

// TestAccountLedgerRebuildIntegration migrates a ledger that holds a retired
// kind, records both acts in it, and rebuilds the lineage projection. The
// ledger admits the two kinds and refuses an unknown one, no workspace ledger
// holds a copy, and the projection keeps the same links.
func TestAccountLedgerRebuildIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 124)
	system := instanceSystemContext(t.Context())
	if _, err := st.pool.Exec(system, `INSERT INTO deployment_events(kind,actor_id,actor_role,payload_json) VALUES('identity.forge_token_stored','historical','user','{}')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(system, st.pool); err != nil {
		t.Fatal(err)
	}
	system, owner := accountOwnerFixture(t, st, "account-ledger")
	workspace := "account-" + core.NewTaskID()
	ctx := store.WithWorkspace(instanceUserContext(t.Context(), owner.ID), workspace)
	if _, err := st.CreateWorkspace(store.WithWorkspace(system, workspace), workspace, "Account Workspace", isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	member, err := st.ProvisionIdentityUser(ctx, "account-ledger@example.test", "Ledger")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(ctx, member.Email, workspace, core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	links := func() []core.LineageLink {
		t.Helper()
		found, err := st.ListLineageLinks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(found, func(a, b core.LineageLink) int {
			return strings.Compare(a.Kind+a.SrcID+a.DstID, b.Kind+b.SrcID+b.DstID)
		})
		return found
	}
	first, second := core.NewTaskID(), core.NewTaskID()
	task := func(id string) core.Task {
		return core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: id, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	}
	if err := st.CreateTask(ctx, task(first)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTaskWithDependencies(ctx, task(second), []string{first}); err != nil {
		t.Fatal(err)
	}
	projected := links()
	if len(projected) == 0 {
		t.Fatal("the projector made no link from a task dependency")
	}
	workspaceEvents := countRows(t, st, `SELECT count(*) FROM events`)
	for _, act := range []struct {
		run  func(context.Context, string) (store.AccountStatusResult, error)
		kind string
	}{{st.DeactivateAccount, "identity.account_deactivated"}, {st.ReactivateAccount, "identity.account_reactivated"}} {
		if _, err := act.run(ctx, member.Email); err != nil {
			t.Fatal(err)
		}
		if events := countRows(t, st, `SELECT count(*) FROM deployment_events WHERE kind=$1 AND actor_id=$2`, act.kind, "user:"+owner.ID); events != 1 {
			t.Fatalf("%s: %d events, want 1", act.kind, events)
		}
		if after := links(); !reflect.DeepEqual(after, projected) {
			t.Fatalf("%s changed the links from %d to %d", act.kind, len(projected), len(after))
		}
	}
	if after := countRows(t, st, `SELECT count(*) FROM events`); after != workspaceEvents {
		t.Fatalf("the acts changed the workspace ledger from %d to %d events", workspaceEvents, after)
	}
	result, err := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "account status", RequestID: core.NewTaskID()})
	if err != nil || result.Projected == 0 {
		t.Fatalf("rebuild=%+v err=%v", result, err)
	}
	if after := links(); !reflect.DeepEqual(after, projected) {
		t.Fatalf("the rebuild changed the links from %d to %d", len(projected), len(after))
	}
	var refused *pgconn.PgError
	if _, err := st.pool.Exec(ctx, `INSERT INTO deployment_events(kind,actor_id,actor_role,payload_json) VALUES('identity.account_removed','system','system','{}')`); !errors.As(err, &refused) || refused.Code != "23514" {
		t.Fatalf("an unknown kind: %v, want a check violation", err)
	}
	if kept := countRows(t, st, `SELECT count(*) FROM deployment_events WHERE kind='identity.forge_token_stored'`); kept != 1 {
		t.Fatalf("%d historical rows are left, want 1", kept)
	}
}

// accountSession is a store on one connection, so its backend PID names the
// one session that a call runs on.
func accountSession(t *testing.T, st *Store) (*Store, int32) {
	t.Helper()
	cfg := st.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var pid int32
	if err := pool.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return newStore(pool), pid
}

// awaitAccountBlocked returns the statement in which waiting waits for
// exactly the session blocker, and fails when done closes first.
func awaitAccountBlocked(t *testing.T, ctx context.Context, st *Store, waiting, blocker int32, done <-chan struct{}) string {
	t.Helper()
	for {
		select {
		case <-done:
			t.Fatal("the call finished without waiting")
		case <-ctx.Done():
			t.Fatalf("the call never waited: %v", ctx.Err())
		default:
		}
		var statement string
		var blockers []int32
		err := st.pool.QueryRow(ctx, `SELECT a.query,pg_blocking_pids(a.pid) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.pid=$1 AND NOT l.granted`, waiting).Scan(&statement, &blockers)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && len(blockers) == 0 {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(blockers, []int32{blocker}) {
			t.Fatalf("session %d waits for %v in %q, want session %d", waiting, blockers, statement, blocker)
		}
		return statement
	}
}

// TestAccountStatusWaitIntegration names the session and the statement of the
// waits that keep two status acts, and an act and a workspace writer, apart.
func TestAccountStatusWaitIntegration(t *testing.T) {
	type fixture struct {
		st             *Store
		ctx            context.Context
		workspace      string
		member, second core.IdentityUser
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		st := newIdentityIntegrationStore(t, 0)
		system, owner := accountOwnerFixture(t, st, "account-wait")
		ctx, cancel := context.WithTimeout(instanceUserContext(t.Context(), owner.ID), 60*time.Second)
		t.Cleanup(cancel)
		f := fixture{st: st, ctx: ctx, workspace: "account-" + core.NewTaskID()}
		if _, err := st.CreateWorkspace(store.WithWorkspace(system, f.workspace), f.workspace, "Wait", isolationConfig(f.workspace)); err != nil {
			t.Fatal(err)
		}
		grant := func(email string, role core.WorkspaceRole) core.IdentityUser {
			user, err := st.ProvisionIdentityUser(ctx, email, "Wait")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.GrantWorkspaceRole(ctx, email, f.workspace, role); err != nil {
				t.Fatal(err)
			}
			return user
		}
		grant(owner.Email, core.WorkspaceRoleViewer)
		f.member, f.second = grant("account-wait-a@example.test", core.WorkspaceRoleOperator), grant("account-wait-b@example.test", core.WorkspaceRoleOperator)
		return f
	}

	t.Run("two operators", func(t *testing.T) {
		f := setup(t)
		first, blocker := accountSession(t, f.st)
		other, waiting := accountSession(t, f.st)
		locked, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		defer releaseOnce()
		held := store.WithIdentityTestHook(f.ctx, func(stage string) error {
			if stage == store.IdentityHookAccountStatusLocked {
				close(locked)
				<-release
			}
			return nil
		})
		type outcome struct {
			result store.AccountStatusResult
			err    error
		}
		firstDone := make(chan outcome, 1)
		go func() {
			result, err := first.DeactivateAccount(held, f.member.Email)
			firstDone <- outcome{result, err}
		}()
		select {
		case <-locked:
		case got := <-firstDone:
			t.Fatalf("the first act finished without its locks: %+v", got)
		}
		done := make(chan struct{})
		var last outcome
		go func() {
			defer close(done)
			last.result, last.err = other.DeactivateAccount(f.ctx, f.second.Email)
		}()
		if statement := awaitAccountBlocked(t, f.ctx, f.st, waiting, blocker, done); statement != "SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-bootstrap'))" {
			t.Fatalf("the second act waits in %q", statement)
		}
		releaseOnce()
		if got := <-firstDone; got.err != nil || len(got.result.WorkspacesWithoutActiveOperator) != 0 {
			t.Fatalf("the first act answered %+v, %v", got.result, got.err)
		}
		<-done
		if last.err != nil || !slices.Equal(last.result.WorkspacesWithoutActiveOperator, []string{f.workspace}) {
			t.Fatalf("the last operator's act answered %+v, %v", last.result, last.err)
		}
	})

	// A writer that holds the workspace and then refers to the person, such as
	// an assignment or an invitation by that person, must not meet the act the
	// other way around. So the act waits for the workspace before it locks the
	// person, and the writer goes on.
	t.Run("a workspace writer", func(t *testing.T) {
		f := setup(t)
		acting, waiting := accountSession(t, f.st)
		tx, err := f.st.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background()) //nolint:errcheck
		var blocker int32
		if err := tx.QueryRow(f.ctx, `SELECT pg_backend_pid() FROM workspaces WHERE id=$1 FOR KEY SHARE`, f.workspace).Scan(&blocker); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var actErr error
		go func() {
			defer close(done)
			_, actErr = acting.DeactivateAccount(f.ctx, f.member.Email)
		}()
		if statement := awaitAccountBlocked(t, f.ctx, f.st, waiting, blocker, done); !strings.HasPrefix(statement, "SELECT w.id FROM workspaces w") {
			t.Fatalf("the act waits in %q", statement)
		}
		for _, user := range []core.IdentityUser{f.member, f.second} {
			if _, err := tx.Exec(f.ctx, `SELECT 1 FROM users WHERE id=$1 FOR KEY SHARE NOWAIT`, user.ID); err != nil {
				t.Fatalf("the writer cannot refer to %s: %v", user.Email, err)
			}
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		<-done
		if actErr != nil {
			t.Fatal(actErr)
		}
		if status := countRows(t, f.st, `SELECT count(*) FROM users WHERE id=$1 AND status='deactivated'`, f.member.ID); status != 1 {
			t.Fatal("the act did not finish after the writer")
		}
	})
}
