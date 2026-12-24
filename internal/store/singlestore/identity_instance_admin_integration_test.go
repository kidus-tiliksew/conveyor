package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// Instance administration and membership preservation on SingleStore
// (req-accounts-and-membership AC-1.3, AC-1.4, AC-1.5, AC-4.3; DEC-75;
// component-identity-membership, Verification). integrationStore empties the
// shared database for every case.

var instanceOwnerIdentity = config.FirstOperatorIdentity{OrganizationName: "Instance Org", Email: "instance-owner@example.test", DisplayName: "Instance Owner"}

func instanceUserContext(base context.Context, userID string) context.Context {
	ctx := store.WithCredential(base, core.AuthenticatedCredential{ID: "fixture-" + userID, OwnerUserID: userID, Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser})
}

func instanceSystemContext(base context.Context) context.Context {
	return store.WithActor(base, store.Actor{ID: "system", Role: core.ActorSystem})
}

func instanceConfig(workspace string) *config.Config {
	return &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/repo", Base: "main"}}}
}

func instanceRole(t *testing.T, st *Store, userID, workspaceID string) string {
	t.Helper()
	var role string
	err := st.db.QueryRowContext(t.Context(), `SELECT role FROM workspace_role_bindings WHERE user_id=? AND workspace_id=?`, userID, workspaceID).Scan(&role)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return role
}

func countRows(t *testing.T, st *Store, query string, args ...any) int {
	t.Helper()
	var count int
	if err := st.db.QueryRowContext(t.Context(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// reopenSharedStore opens a new pool on the shared database without
// resetting it, as a restarted daemon would.
func reopenSharedStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.Context(), sharedDatabase.cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

func TestInstanceAdministrationHTTPIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := instanceSystemContext(t.Context())
	if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "instance-owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "instance-owner-token")
	if err != nil {
		t.Fatal(err)
	}
	workspace := "instance-ws"
	if _, err := st.CreateWorkspace(instanceSystemContext(store.WithWorkspace(ctx, workspace)), workspace, "Instance Workspace", instanceConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, `SELECT COUNT(*) FROM workspace_role_bindings WHERE user_id=?`, owner.ID) != 0 {
		t.Fatal("owner must start without bindings")
	}
	nonowner, err := st.ProvisionIdentityUser(ctx, "instance-operator@example.test", "Instance Operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(instanceUserContext(ctx, owner.ID), nonowner.Email, workspace, core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	nonownerPAT, err := st.IssueOwnPersonalAccessToken(ctx, nonowner.ID, "nonowner")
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
	contributorPAT, err := st.IssueOwnPersonalAccessToken(ctx, contributor.ID, "contributor")
	if err != nil {
		t.Fatal(err)
	}
	ownerPAT, err := st.IssueOwnPersonalAccessToken(ctx, owner.ID, "owner")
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
	if countRows(t, st, `SELECT COUNT(*) FROM users WHERE email='refused@example.test'`) != 0 || countRows(t, st, `SELECT COUNT(*) FROM workspaces WHERE id='refused-workspace'`) != 0 {
		t.Fatal("refused requests wrote rows")
	}

	inactive, err := st.ProvisionIdentityUser(ctx, "inactive-instance@example.test", "Inactive")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE users SET status='deactivated' WHERE id=?`, inactive.ID); err != nil {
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
	if err := st.db.QueryRowContext(ctx, `SELECT display_name,status FROM users WHERE id=?`, nonowner.ID).Scan(&name, &status); err != nil || name != "Instance Operator" || status != "active" {
		t.Fatalf("existing account changed name=%q status=%q err=%v", name, status, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT status FROM users WHERE id=?`, inactive.ID).Scan(&status); err != nil || status != "deactivated" {
		t.Fatalf("deactivated account status=%q err=%v", status, err)
	}

	created := "created-ws"
	if response := call(ownerPAT.Value, "/v1/workspaces", `{"id":"`+created+`","name":"Created Workspace"}`); response.Code != http.StatusCreated {
		t.Fatalf("owner creation status=%d body=%s", response.Code, response.Body.String())
	}
	if role := instanceRole(t, st, owner.ID, created); role != "operator" {
		t.Fatalf("creator binding=%q", role)
	}
	var actorID string
	if err := st.db.QueryRowContext(ctx, `SELECT actor_id FROM events_columnstore WHERE workspace_id=? AND kind='workspace.created'`, created).Scan(&actorID); err != nil || actorID != store.UserActorID(owner.ID) {
		t.Fatalf("creation actor=%q err=%v", actorID, err)
	}
	// A nonowner operator is a workspace creator: it becomes operator of
	// the workspace it creates, and the event names it as the actor.
	operatorCreated := "operator-created-ws"
	if response := call(nonownerPAT.Value, "/v1/workspaces", `{"id":"`+operatorCreated+`","name":"Operator Created"}`); response.Code != http.StatusCreated {
		t.Fatalf("nonowner operator creation status=%d body=%s", response.Code, response.Body.String())
	}
	if role := instanceRole(t, st, nonowner.ID, operatorCreated); role != "operator" {
		t.Fatalf("nonowner creator binding=%q", role)
	}
	if role := instanceRole(t, st, owner.ID, operatorCreated); role != "" {
		t.Fatalf("nonowner creation bound the owner as %q", role)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT actor_id FROM events_columnstore WHERE workspace_id=? AND kind='workspace.created'`, operatorCreated).Scan(&actorID); err != nil || actorID != store.UserActorID(nonowner.ID) {
		t.Fatalf("nonowner creation actor=%q err=%v", actorID, err)
	}

	// The owner and the nonowner creator receive the same opaque conflict for
	// an ID collision, a normalized-name collision, and a collision with a
	// workspace hidden from them, and a collision leaves no partial rows
	// (AC-1.5; DEC-75(7)).
	conflict := "{\"error\":\"workspace_conflict\",\"message\":\"workspace could not be created\"}\n"
	workspaces := countRows(t, st, `SELECT COUNT(*) FROM workspaces`)
	bindings := countRows(t, st, `SELECT COUNT(*) FROM workspace_role_bindings`)
	createdEvents := countRows(t, st, `SELECT COUNT(*) FROM events_columnstore WHERE kind='workspace.created'`)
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
	if countRows(t, st, `SELECT COUNT(*) FROM workspaces`) != workspaces || countRows(t, st, `SELECT COUNT(*) FROM workspace_role_bindings`) != bindings || countRows(t, st, `SELECT COUNT(*) FROM events_columnstore WHERE kind='workspace.created'`) != createdEvents {
		t.Fatal("a collision wrote a workspace, binding, or creation event")
	}
	if countRows(t, st, `SELECT COUNT(*) FROM workspaces WHERE id='name-collision-ws'`) != 0 {
		t.Fatal("a normalized-name collision persisted its workspace")
	}
}

func TestBootstrapMembershipPersistenceIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := instanceSystemContext(t.Context())
	if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "persist-one"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "persist-one")
	if err != nil {
		t.Fatal(err)
	}
	first := "persist-first"
	if seeded, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, first), instanceConfig(first)); err != nil || !seeded {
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
	excluded := "persist-excluded"
	if _, err := st.CreateWorkspace(instanceSystemContext(store.WithWorkspace(ctx, excluded)), excluded, excluded, instanceConfig(excluded)); err != nil {
		t.Fatal(err)
	}
	revoked := "persist-revoked"
	if _, err := st.CreateWorkspace(instanceUserContext(store.WithWorkspace(ctx, revoked), owner.ID), revoked, revoked, instanceConfig(revoked)); err != nil {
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
		if healed := countRows(t, current, `SELECT COUNT(*) FROM deployment_events WHERE kind='identity.legacy_bindings_healed'`); healed != 0 {
			t.Fatalf("%s: healing events=%d", step, healed)
		}
	}
	check("before restart", st)
	reopened := reopenSharedStore(t)
	if changed, err := reopened.BootstrapIdentity(ctx, instanceOwnerIdentity, "persist-one"); err != nil || changed {
		t.Fatalf("unchanged restart changed=%t err=%v", changed, err)
	}
	if _, err := reopened.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, first), instanceConfig(first)); err != nil {
		t.Fatal(err)
	}
	check("unchanged restart", reopened)
	rotatedStore := reopenSharedStore(t)
	if changed, err := rotatedStore.BootstrapIdentity(ctx, instanceOwnerIdentity, "persist-two"); err != nil || !changed {
		t.Fatalf("rotated restart changed=%t err=%v", changed, err)
	}
	check("rotated restart", rotatedStore)
	if current, err := rotatedStore.VerifyPersonalAccessToken(ctx, "persist-two"); err != nil || current.ID != owner.ID {
		t.Fatalf("rotation owner=%+v err=%v", current, err)
	}
	var demotionActor, creationActor string
	if err := rotatedStore.db.QueryRowContext(ctx, `SELECT actor_id FROM events_columnstore WHERE workspace_id=? AND kind='workspace.membership_granted' AND JSON_EXTRACT_STRING(payload_json,'role')='viewer'`, first).Scan(&demotionActor); err != nil || demotionActor != store.UserActorID(second.ID) {
		t.Fatalf("demotion actor=%q err=%v", demotionActor, err)
	}
	if err := rotatedStore.db.QueryRowContext(ctx, `SELECT actor_id FROM events_columnstore WHERE workspace_id=? AND kind='workspace.created'`, excluded).Scan(&creationActor); err != nil || creationActor != "system" {
		t.Fatalf("system creation actor=%q err=%v", creationActor, err)
	}
	if rotations := countRows(t, rotatedStore, `SELECT COUNT(*) FROM deployment_events WHERE kind='identity.legacy_token_rotated' AND actor_id='system' AND actor_role='system'`); rotations != 1 {
		t.Fatalf("rotation audit rows=%d", rotations)
	}
}

func TestBootstrapMembershipSerializationIntegration(t *testing.T) {
	t.Run("ChangeIssuedWhileBootstrapHolds", func(t *testing.T) {
		st := integrationStore(t)
		ctx := instanceSystemContext(t.Context())
		if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "serial-zero"); err != nil {
			t.Fatal(err)
		}
		owner, err := st.VerifyPersonalAccessToken(ctx, "serial-zero")
		if err != nil {
			t.Fatal(err)
		}
		workspace := "serial-ws"
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, workspace), instanceConfig(workspace)); err != nil {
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
			// SingleStore membership writes take the same registry lock rows,
			// so the change is issued while bootstrap holds them and queues
			// behind its commit; the outcome must keep the change.
			reached, release := make(chan struct{}), make(chan struct{})
			hooked := store.WithIdentityTestHook(ctx, func(stage string) error {
				if stage == test.stage {
					close(reached)
					<-release
				}
				return nil
			})
			bootstrapDone := make(chan error, 1)
			go func() {
				_, err := st.BootstrapIdentity(hooked, instanceOwnerIdentity, test.token)
				bootstrapDone <- err
			}()
			<-reached
			changeDone := make(chan error, 1)
			go func() { changeDone <- test.change() }()
			close(release)
			if err := <-bootstrapDone; err != nil {
				t.Fatalf("%s: bootstrap err=%v", test.stage, err)
			}
			if err := <-changeDone; err != nil {
				t.Fatalf("%s: change err=%v", test.stage, err)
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
		st := integrationStore(t)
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
		if users, markers := countRows(t, st, `SELECT COUNT(*) FROM users`), countRows(t, st, `SELECT COUNT(*) FROM user_tokens WHERE deployment_credential=TRUE`); users != 1 || markers != 1 {
			t.Fatalf("concurrent first starts users=%d markers=%d", users, markers)
		}
	})
	t.Run("InjectedFailureRollsBackRotation", func(t *testing.T) {
		st := integrationStore(t)
		ctx := instanceSystemContext(t.Context())
		if _, err := st.BootstrapIdentity(ctx, instanceOwnerIdentity, "rollback-one"); err != nil {
			t.Fatal(err)
		}
		before := countRows(t, st, `SELECT COUNT(*) FROM deployment_events`)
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
		if err := st.db.QueryRowContext(ctx, `SELECT token_hash FROM user_tokens WHERE deployment_credential=TRUE`).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		want := sha256.Sum256([]byte("rollback-one"))
		if string(hash) != string(want[:]) {
			t.Fatal("rolled-back rotation changed the credential hash")
		}
		if after := countRows(t, st, `SELECT COUNT(*) FROM deployment_events`); after != before {
			t.Fatalf("rolled-back rotation wrote events before=%d after=%d", before, after)
		}
	})
}

func TestFreshDeploymentBootstrapIntegration(t *testing.T) {
	storetest.RunFreshDeploymentBootstrap(t, storetest.FreshDeployment{
		Open: func(t *testing.T) store.Backend { return integrationStore(t) },
		Deactivate: func(t *testing.T, backend store.Backend, userID string) {
			if _, err := backend.(*Store).db.ExecContext(t.Context(), `UPDATE users SET status='deactivated' WHERE id=?`, userID); err != nil {
				t.Fatal(err)
			}
		},
		DeploymentEvents: func(t *testing.T, backend store.Backend, kind string) int {
			return countRows(t, backend.(*Store), `SELECT COUNT(*) FROM deployment_events WHERE kind=?`, kind)
		},
	})
}

// TestAccountHostRecoveryIntegration proves that the host command brings back
// a deactivated instance administrator, also when the deployment token itself
// is revoked, and that the administrator is protected again afterwards.
// case: AC-1.6
func TestAccountHostRecoveryIntegration(t *testing.T) {
	st, ctx, owner := ownedIdentityFixture(t)
	pat, err := st.IssueOwnPersonalAccessToken(ctx, owner.ID, "separate")
	if err != nil {
		t.Fatal(err)
	}
	for _, write := range []string{
		`UPDATE user_tokens SET revoked_at=CURRENT_TIMESTAMP(6) WHERE deployment_credential=TRUE`,
		`UPDATE users SET status='deactivated' WHERE email='owner@example.test'`,
	} {
		result, err := st.db.ExecContext(ctx, write)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("%s: rows=%d err=%v", write, n, err)
		}
	}
	if admin, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || admin {
		t.Fatalf("the deactivated owner administers=%v err=%v", admin, err)
	}
	if _, err := st.VerifyPersonalAccessToken(ctx, pat.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("the deactivated owner's token: %v", err)
	}
	if _, err := st.ReactivateAccount(ctx, owner.Email); !errors.Is(err, store.ErrInstanceAdministrationRequired) {
		t.Fatalf("the deactivated owner's own reactivation: %v", err)
	}
	if events := countRows(t, st, `SELECT COUNT(*) FROM deployment_events WHERE kind LIKE 'identity.account_%'`); events != 0 {
		t.Fatalf("refused acts recorded %d events", events)
	}

	result, err := st.ReactivateAccount(store.WithActor(t.Context(), store.HostAccountActor()), owner.Email)
	if err != nil || result.Status != "active" || result.WorkspacesWithoutActiveOperator == nil || len(result.WorkspacesWithoutActiveOperator) != 0 || result.OtherWorkspacesWithoutActiveOperator != 0 {
		t.Fatalf("host recovery answered %+v, %v", result, err)
	}
	var payload []byte
	if err := st.db.QueryRowContext(ctx, `SELECT payload_json FROM deployment_events WHERE kind='identity.account_reactivated' AND actor_id='conveyor-cli' AND actor_role='system'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var fields map[string]string
	if err := json.Unmarshal(payload, &fields); err != nil || !maps.Equal(fields, map[string]string{"user_id": owner.ID, "email": owner.Email}) {
		t.Fatalf("host recovery recorded %d fields or other values, err=%v", len(fields), err)
	}
	if admin, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || !admin {
		t.Fatalf("the recovered owner administers=%v err=%v", admin, err)
	}
	if _, err := st.VerifyPersonalAccessToken(ctx, pat.Value); err != nil {
		t.Fatalf("the recovered owner's token: %v", err)
	}
	if _, err := st.DeactivateAccount(ctx, owner.Email); !errors.Is(err, store.ErrInstanceAdministratorProtected) {
		t.Fatalf("the recovered owner's own deactivation: %v", err)
	}
}

// TestAccountLedgerRebuildIntegration records both acts beside a row of a
// retired kind and rebuilds the lineage projection. No workspace ledger holds
// a copy of an act, and the projection keeps the same links.
func TestAccountLedgerRebuildIntegration(t *testing.T) {
	st, ctx, owner := ownedIdentityFixture(t)
	const workspace = "identity-fixture"
	if _, err := st.db.ExecContext(ctx, `INSERT INTO deployment_events(kind,actor_id,actor_role,payload_json) VALUES('identity.forge_token_stored','historical','user','{}')`); err != nil {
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
	workspaceEvents := countRows(t, st, `SELECT COUNT(*) FROM events_columnstore`)
	for _, act := range []struct {
		run  func(context.Context, string) (store.AccountStatusResult, error)
		kind string
	}{{st.DeactivateAccount, "identity.account_deactivated"}, {st.ReactivateAccount, "identity.account_reactivated"}} {
		if _, err := act.run(ctx, member.Email); err != nil {
			t.Fatal(err)
		}
		if events := countRows(t, st, `SELECT COUNT(*) FROM deployment_events WHERE kind=? AND actor_id=?`, act.kind, "user:"+owner.ID); events != 1 {
			t.Fatalf("%s: %d events, want 1", act.kind, events)
		}
		if after := links(); !reflect.DeepEqual(after, projected) {
			t.Fatalf("%s changed the links from %d to %d", act.kind, len(projected), len(after))
		}
	}
	if after := countRows(t, st, `SELECT COUNT(*) FROM events_columnstore`); after != workspaceEvents {
		t.Fatalf("the acts changed the workspace ledger from %d to %d events", workspaceEvents, after)
	}
	result, err := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "account status", RequestID: core.NewTaskID()})
	if err != nil || result.Projected == 0 {
		t.Fatalf("rebuild=%+v err=%v", result, err)
	}
	if after := links(); !reflect.DeepEqual(after, projected) {
		t.Fatalf("the rebuild changed the links from %d to %d", len(projected), len(after))
	}
	if kept := countRows(t, st, `SELECT COUNT(*) FROM deployment_events WHERE kind='identity.forge_token_stored'`); kept != 1 {
		t.Fatalf("%d historical rows are left, want 1", kept)
	}
}

// TestAccountStatusWaitIntegration proves that a status act waits for the
// status and the deployment marker that earlier claims name, and that it
// writes nothing when they stay out of sight.
func TestAccountStatusWaitIntegration(t *testing.T) {
	const workspace = "identity-fixture"
	exec := func(t *testing.T, st *Store, statement string, args ...any) {
		t.Helper()
		result, err := st.db.ExecContext(t.Context(), statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("rows=%d err=%v, want one", n, err)
		}
	}
	member := func(t *testing.T, st *Store, ctx context.Context, email string) core.IdentityUser {
		t.Helper()
		user, err := st.ProvisionIdentityUser(ctx, email, "Wait")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.GrantWorkspaceRole(ctx, email, workspace, core.WorkspaceRoleOperator); err != nil {
			t.Fatal(err)
		}
		return user
	}
	limit := func(t *testing.T, wait time.Duration) {
		t.Helper()
		previous := claimedRecordWaitLimit
		claimedRecordWaitLimit = wait
		t.Cleanup(func() { claimedRecordWaitLimit = previous })
	}
	// lagging runs act while a claimed row is hidden, proves by the act's own report
	// that it waits, makes the row visible and returns the act's answer.
	lagging := func(t *testing.T, ctx context.Context, act func(context.Context) (store.AccountStatusResult, error), show func()) (store.AccountStatusResult, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		waitCtx, observer := observeClaimedRecordWait(ctx)
		done := make(chan struct{})
		var result store.AccountStatusResult
		var err error
		go func() {
			defer close(done)
			result, err = act(waitCtx)
		}()
		select {
		case <-observer.waits:
		case <-done:
			t.Fatalf("the act did not wait: %+v, %v", result, err)
		case <-ctx.Done():
			t.Fatal("the act never reached its wait")
		}
		show()
		<-done
		return result, err
	}
	unseen := func(t *testing.T, st *Store, ctx context.Context, act func(context.Context) (store.AccountStatusResult, error)) {
		t.Helper()
		limit(t, 20*time.Millisecond)
		events := countRows(t, st, `SELECT COUNT(*) FROM deployment_events`)
		if result, err := act(ctx); !errors.Is(err, store.ErrRetryable) || !reflect.DeepEqual(result, store.AccountStatusResult{}) {
			t.Fatalf("an act that cannot see a claimed row answered %+v, %v", result, err)
		} else if strings.Contains(err.Error(), workspace) {
			t.Fatal("the error of an act names a workspace that the administrator may not see")
		}
		if after := countRows(t, st, `SELECT COUNT(*) FROM deployment_events`); after != events {
			t.Fatalf("an act that cannot see a claimed row recorded %d events", after-events)
		}
	}

	t.Run("target", func(t *testing.T) {
		st, ctx, _ := ownedIdentityFixture(t)
		user := member(t, st, ctx, "account-lag@example.test")
		if _, err := st.IssueSignInLink(ctx, user.Email); err != nil {
			t.Fatal(err)
		}
		link := claimHolder(t, st, signInLinkClaimKey(user.Email))
		reactivate := func(ctx context.Context) (store.AccountStatusResult, error) {
			return st.ReactivateAccount(ctx, user.Email)
		}
		if _, err := st.DeactivateAccount(ctx, user.Email); err != nil {
			t.Fatal(err)
		}
		if holder := claimHolder(t, st, accountStatusClaimKey(user.ID)); holder != "deactivated" {
			t.Fatalf("status claim=%q", holder)
		}
		// The row still reads active, as it does before the deactivation
		// arrives. A reactivation that trusted it would be a silent repeat.
		exec(t, st, `UPDATE users SET status='active' WHERE id=?`, user.ID)
		unseen(t, st, ctx, reactivate)
		if holder := claimHolder(t, st, accountStatusClaimKey(user.ID)); holder != "deactivated" {
			t.Fatalf("the refused act moved the status claim to %q", holder)
		}
		limit(t, 60*time.Second)
		result, err := lagging(t, ctx, reactivate, func() { exec(t, st, `UPDATE users SET status='deactivated' WHERE id=?`, user.ID) })
		if err != nil || result.Status != "active" {
			t.Fatalf("the waiting reactivation answered %+v, %v", result, err)
		}
		if events := countRows(t, st, `SELECT COUNT(*) FROM deployment_events WHERE kind='identity.account_reactivated'`); events != 1 {
			t.Fatalf("%d reactivation events, want 1", events)
		}
		if holder := claimHolder(t, st, accountStatusClaimKey(user.ID)); holder != "active" || countRows(t, st, `SELECT COUNT(*) FROM users WHERE id=? AND status='active'`, user.ID) != 1 {
			t.Fatalf("status claim=%q after the reactivation, or the account is off", holder)
		}
		if after := claimHolder(t, st, signInLinkClaimKey(user.Email)); after != link || link == "" {
			t.Fatalf("the acts moved the link claim from %q to %q", link, after)
		}
		// A visible claim makes no act wait.
		waitCtx, observer := observeClaimedRecordWait(ctx)
		if _, err := st.DeactivateAccount(waitCtx, user.Email); err != nil {
			t.Fatal(err)
		}
		select {
		case <-observer.waits:
			t.Fatal("an act waited for a visible status")
		default:
		}
	})

	t.Run("other operator", func(t *testing.T) {
		st, ctx, owner := ownedIdentityFixture(t)
		user, peer := member(t, st, ctx, "account-lag-a@example.test"), member(t, st, ctx, "account-lag-b@example.test")
		if _, err := st.GrantWorkspaceRole(ctx, owner.Email, workspace, core.WorkspaceRoleViewer); err != nil {
			t.Fatal(err)
		}
		if result, err := st.DeactivateAccount(ctx, peer.Email); err != nil || len(result.WorkspacesWithoutActiveOperator) != 0 {
			t.Fatalf("the first operator's act answered %+v, %v", result, err)
		}
		exec(t, st, `UPDATE users SET status='active' WHERE id=?`, peer.ID)
		limit(t, 60*time.Second)
		result, err := lagging(t, ctx, func(ctx context.Context) (store.AccountStatusResult, error) {
			return st.DeactivateAccount(ctx, user.Email)
		},
			func() { exec(t, st, `UPDATE users SET status='deactivated' WHERE id=?`, peer.ID) })
		if err != nil || !slices.Equal(result.WorkspacesWithoutActiveOperator, []string{workspace}) {
			t.Fatalf("the last operator's act answered %+v, %v", result, err)
		}
	})

	t.Run("archived workspace", func(t *testing.T) {
		st, ctx, owner := ownedIdentityFixture(t)
		user := member(t, st, ctx, "account-lag-archive@example.test")
		if _, err := st.GrantWorkspaceRole(ctx, owner.Email, workspace, core.WorkspaceRoleViewer); err != nil {
			t.Fatal(err)
		}
		if state, err := st.ArchiveWorkspace(instanceUserContext(ctx, user.ID), workspace, workspace); err != nil || !state.Changed {
			t.Fatalf("archive=%+v err=%v", state, err)
		}
		access := claimHolder(t, st, workspaceAccessClaimKey(workspace))
		// The row still reads live, as it does before the archive arrives. A
		// deactivation that trusted it would name an archived workspace.
		exec(t, st, `UPDATE workspaces SET archived=FALSE WHERE id=?`, workspace)
		deactivate := func(ctx context.Context) (store.AccountStatusResult, error) {
			return st.DeactivateAccount(ctx, user.Email)
		}
		unseen(t, st, ctx, deactivate)
		limit(t, 60*time.Second)
		result, err := lagging(t, ctx, deactivate, func() { exec(t, st, `UPDATE workspaces SET archived=TRUE WHERE id=?`, workspace) })
		if err != nil || !reflect.DeepEqual(result, store.NewAccountStatusResult(store.AccountDeactivated, nil)) {
			t.Fatalf("the waiting deactivation answered %+v, %v", result, err)
		}
		if after := claimHolder(t, st, workspaceAccessClaimKey(workspace)); after != access || access == "" {
			t.Fatalf("the act moved the access claim from %q to %q", access, after)
		}
	})

	t.Run("deployment marker", func(t *testing.T) {
		st, ctx, owner := ownedIdentityFixture(t)
		user := member(t, st, ctx, "account-marker@example.test")
		deactivate := func(ctx context.Context) (store.AccountStatusResult, error) {
			return st.DeactivateAccount(ctx, user.Email)
		}
		marker := claimHolder(t, st, "one-deployment-credential")
		if marker == "" {
			t.Fatal("the bootstrap named no deployment credential")
		}
		exec(t, st, `UPDATE user_tokens SET deployment_credential=FALSE WHERE id=?`, marker)
		unseen(t, st, ctx, deactivate)
		limit(t, 60*time.Second)
		if result, err := lagging(t, ctx, deactivate, func() { exec(t, st, `UPDATE user_tokens SET deployment_credential=TRUE WHERE id=?`, marker) }); err != nil || result.Status != "deactivated" {
			t.Fatalf("the waiting deactivation answered %+v, %v", result, err)
		}
		// A marker from before the claims has no holder, and its row decides.
		exec(t, st, "UPDATE conveyor_locks SET holder='' WHERE `key`=?", lockRowKey("one-deployment-credential"))
		if _, err := st.DeactivateAccount(ctx, owner.Email); !errors.Is(err, store.ErrInstanceAdministratorProtected) {
			t.Fatalf("own deactivation with an unclaimed marker: %v", err)
		}
		if result, err := st.ReactivateAccount(ctx, user.Email); err != nil || result.Status != "active" {
			t.Fatalf("reactivation with an unclaimed marker answered %+v, %v", result, err)
		}
	})
}
