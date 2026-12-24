package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Instance administration and workspace creation
// (req-accounts-and-membership AC-1.3, AC-1.4, AC-1.5, AC-4.3; DEC-75;
// component-http-api, component-identity-membership). These cases mount the
// real router over store.NewVolatileBackend. Account provisioning admits only
// the deployment marker owner; workspace creation admits that owner or a
// workspace creator, an active account with an operator binding anywhere.

const instanceOwnerToken = "instance-owner-deployment-token"

type countingWorkspaceControl struct {
	store.WorkspaceControlStore
	creates int
	actors  []store.Actor
}

func (c *countingWorkspaceControl) CreateWorkspace(ctx context.Context, id, name string, cfg *config.Config) (core.Workspace, error) {
	c.creates++
	c.actors = append(c.actors, store.ActorFromContext(ctx))
	return c.WorkspaceControlStore.CreateWorkspace(ctx, id, name, cfg)
}

type countingProvisioner struct {
	store.IdentityProvisioner
	calls int
	err   error
	// statusCalls counts the account status acts that reached the store, and
	// statusErr fails them.
	statusCalls int
	statusErr   error
}

func (c *countingProvisioner) DeactivateAccount(ctx context.Context, email string) (store.AccountStatusResult, error) {
	c.statusCalls++
	if c.statusErr != nil {
		return store.AccountStatusResult{}, c.statusErr
	}
	return c.IdentityProvisioner.DeactivateAccount(ctx, email)
}

func (c *countingProvisioner) ReactivateAccount(ctx context.Context, email string) (store.AccountStatusResult, error) {
	c.statusCalls++
	if c.statusErr != nil {
		return store.AccountStatusResult{}, c.statusErr
	}
	return c.IdentityProvisioner.ReactivateAccount(ctx, email)
}

func (c *countingProvisioner) ProvisionIdentityUser(ctx context.Context, email, displayName string) (core.IdentityUser, error) {
	c.calls++
	if c.err != nil {
		return core.IdentityUser{}, c.err
	}
	return c.IdentityProvisioner.ProvisionIdentityUser(ctx, email, displayName)
}

// countingCreationAuthority wraps the real membership store, counts the two
// checks the workspace-creation predicate composes, and can fail either one.
type countingCreationAuthority struct {
	store.MembershipStore
	instanceErr, deploymentErr     error
	instanceCalls, deploymentCalls int
}

func (c *countingCreationAuthority) AuthorizeInstanceAdministration(ctx context.Context, userID string) (bool, error) {
	c.instanceCalls++
	if c.instanceErr != nil {
		return false, c.instanceErr
	}
	return c.MembershipStore.AuthorizeInstanceAdministration(ctx, userID)
}

func (c *countingCreationAuthority) AuthorizeDeployment(ctx context.Context, userID string, capability core.Capability) (bool, error) {
	c.deploymentCalls++
	if c.deploymentErr != nil {
		return false, c.deploymentErr
	}
	return c.MembershipStore.AuthorizeDeployment(ctx, userID, capability)
}

// deactivatingVerifier authenticates a live credential through the real store
// and then, synchronously and before returning it, deactivates the
// credential's owner. The request therefore passes authentication and reaches
// admission as an account that is no longer active, without weakening
// credential validation for an account that was already deactivated.
type deactivatingVerifier struct {
	CredentialVerifier
	deactivate func(userID string)
}

func (d deactivatingVerifier) VerifyCredential(ctx context.Context, value string) (core.AuthenticatedCredential, error) {
	credential, err := d.CredentialVerifier.VerifyCredential(ctx, value)
	if err == nil {
		d.deactivate(credential.OwnerUserID)
	}
	return credential, err
}

type instanceAdminHarness struct {
	t           *testing.T
	st          store.Backend
	server      *Server
	control     *countingWorkspaceControl
	provisioner *countingProvisioner
	queued      int
	owner       core.IdentityUser
	ownerPAT    string
	session     string
	// nonowners maps every nonowner account to its personal access token,
	// users to its account, and sessions to a dashboard session value.
	nonowners map[string]string
	users     map[string]core.IdentityUser
	sessions  map[string]string
	agent     string
	worker    string
	// operatorAgent and operatorWorker belong to alpha-operator, a workspace
	// creator, rather than to the deployment owner.
	operatorAgent  string
	operatorWorker string
}

// creatorNames are the nonowner accounts holding an operator binding: each is
// a workspace creator. lowerRoleNames hold only a lower binding anywhere.
var (
	creatorNames   = []string{"alpha-operator", "beta-operator"}
	lowerRoleNames = []string{"alpha-viewer", "alpha-executor", "alpha-contributor", "alpha-maintainer"}
)

// newInstanceAdminHarness builds a deployment whose owner holds no binding:
// both workspaces are created by the system actor without a credential.
func newInstanceAdminHarness(t *testing.T) *instanceAdminHarness {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	// Fixture setup writes events, so it binds the explicit system actor
	// (component-persistence, Actor context).
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Instance", Email: "owner@example.test", DisplayName: "Owner"}, instanceOwnerToken); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, instanceOwnerToken)
	if err != nil {
		t.Fatal(err)
	}
	system := store.WithActor(ctx, store.Actor{ID: "system", Role: core.ActorSystem})
	for _, workspace := range []string{"alpha", "beta"} {
		if _, err := st.CreateWorkspace(store.WithWorkspace(system, workspace), workspace, strings.ToUpper(workspace[:1])+workspace[1:], &config.Config{Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
	}
	if listed, err := st.ListWorkspacesForUser(ctx, owner.ID); err != nil || len(listed) != 0 {
		t.Fatalf("owner must start without bindings: %+v err=%v", listed, err)
	}
	granter := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "fixture", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	h := &instanceAdminHarness{t: t, st: st, owner: owner, nonowners: map[string]string{}, users: map[string]core.IdentityUser{}, sessions: map[string]string{}}
	member := func(name, workspace string, role core.WorkspaceRole) {
		user, err := st.ProvisionIdentityUser(granter, name+"@example.test", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = st.GrantWorkspaceRole(granter, user.Email, workspace, role); err != nil {
			t.Fatal(err)
		}
		issued, err := st.IssueOwnPersonalAccessToken(ctx, user.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		link, err := st.IssueSignInLink(ctx, user.Email)
		if err != nil {
			t.Fatal(err)
		}
		session, _, err := st.RedeemSignInLink(ctx, link.Value)
		if err != nil {
			t.Fatal(err)
		}
		h.nonowners[name] = issued.Value
		h.users[name] = user
		h.sessions[name] = session.Value
	}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		member("alpha-"+string(role), "alpha", role)
	}
	member("beta-operator", "beta", core.WorkspaceRoleOperator)
	pat, err := st.IssueOwnPersonalAccessToken(ctx, owner.ID, "owner user-scope token")
	if err != nil {
		t.Fatal(err)
	}
	h.ownerPAT = pat.Value
	link, err := st.IssueSignInLink(ctx, owner.Email)
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := st.RedeemSignInLink(ctx, link.Value)
	if err != nil {
		t.Fatal(err)
	}
	h.session = session.Value
	// Former agent and worker secrets match no credential the store verifies
	// (DEC-116(1), (3); DEC-97(1)).
	h.agent, h.operatorAgent = "cv_agent_instance_admin_fixture", "cv_agent_instance_admin_operator"
	h.worker, h.operatorWorker = "cv_wkr_instance_admin_fixture", "cv_wkr_instance_admin_operator"
	h.control = &countingWorkspaceControl{WorkspaceControlStore: st}
	h.provisioner = &countingProvisioner{IdentityProvisioner: st}
	server := NewServer(st)
	server.Workspaces = h.control
	server.IdentityProvisioner = h.provisioner
	server.Deployment = &config.Config{}
	server.EnsureWorkspaceQueues = func(string, *config.Config) error { h.queued++; return nil }
	h.server = server
	return h
}

type instanceRequest struct {
	method, path, body string
	bearer, session    string
	headers            map[string]string
}

// sessionProof is the CSRF and origin proof a dashboard-session mutation
// must carry.
func sessionProof() map[string]string {
	return map[string]string{"X-Conveyor-CSRF": "1", "Origin": "http://example.com"}
}

// asCredential sends request under the named account's PAT or dashboard
// session; "owner" names the deployment owner.
func (h *instanceAdminHarness) asCredential(name, method string, request instanceRequest) instanceRequest {
	h.t.Helper()
	pat, session := h.nonowners[name], h.sessions[name]
	if name == "owner" {
		pat, session = h.ownerPAT, h.session
	}
	if pat == "" || session == "" {
		h.t.Fatalf("unknown fixture account %q", name)
	}
	if method == "pat" {
		request.bearer = pat
		return request
	}
	request.session = session
	headers := sessionProof()
	for key, value := range request.headers {
		headers[key] = value
	}
	request.headers = headers
	return request
}

func (h *instanceAdminHarness) do(request instanceRequest) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(request.method, request.path, strings.NewReader(request.body))
	r.Header.Set("Content-Type", "application/json")
	if request.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+request.bearer)
	}
	if request.session != "" {
		r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: request.session})
	}
	for key, value := range request.headers {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(w, r)
	return w
}

func (h *instanceAdminHarness) sideEffects() int {
	return h.control.creates + h.provisioner.calls + h.provisioner.statusCalls + h.queued
}

// role reads the account's binding in workspace, or "" without one.
func (h *instanceAdminHarness) role(userID, workspace string) core.WorkspaceRole {
	h.t.Helper()
	caller, err := h.st.GetCallerIdentity(h.t.Context(), userID, workspace)
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return caller.Role
}

// deactivate closes an account through the volatile backend's native seam.
func (h *instanceAdminHarness) deactivate(userID string) {
	h.t.Helper()
	deactivator, ok := h.st.(interface {
		DeactivateIdentityUser(context.Context, string) (core.IdentityUser, error)
	})
	if !ok {
		h.t.Fatal("volatile backend lacks account deactivation")
	}
	if _, err := deactivator.DeactivateIdentityUser(store.WithActor(context.Background(), store.SystemActor()), userID); err != nil {
		h.t.Fatal(err)
	}
}

const uniformNotFound = "{\"error\":\"workspace_not_found\",\"message\":\"Conveyor cannot open this workspace.\",\"unchanged\":\"This request changed nothing.\",\"next_step\":{\"actor\":\"operator\",\"text\":\"Choose a workspace from your workspace list.\"}}\n"

const workspaceConflict = "{\"error\":\"workspace_conflict\",\"message\":\"workspace could not be created\"}\n"

// refusedVariants are request shapes an authenticated refused caller sends:
// workspace context, a spoofed actor, malformed and colliding bodies, and an
// unused ID. None may change the uniform 404 or reach a handler.
func refusedVariants(ownerID string) []instanceRequest {
	return []instanceRequest{
		{},
		{path: "?workspace_id=alpha"},
		{headers: map[string]string{"X-Workspace-ID": "alpha"}},
		{headers: map[string]string{"X-Conveyor-Actor": "user:" + ownerID}},
		{body: "{"},
		{body: `{"email":"owner@example.test","display_name":"Owner"}`},
		{body: `{"id":"alpha","name":"Alpha"}`},
		{body: `{"id":"missing-` + core.NewTaskID()[:6] + `","name":"Missing"}`},
	}
}

func TestInstanceAdministrationRouteAdmission(t *testing.T) {
	routes := []struct{ path, body string }{
		{"/v1/users", `{"email":"new-person@example.test","display_name":"New Person"}`},
		{"/v1/workspaces", `{"id":"gamma","name":"Gamma"}`},
		{"/v1/users/deactivate", `{"email":"alpha-viewer@example.test"}`},
		{"/v1/users/reactivate", `{"email":"alpha-viewer@example.test"}`},
	}
	t.Run("OwnerCredentialsWithoutBindingsOrOperatorScope", func(t *testing.T) {
		for index, credential := range []string{"pat", "session"} {
			h := newInstanceAdminHarness(t)
			for _, route := range routes {
				request := h.asCredential("owner", credential, instanceRequest{method: http.MethodPost, path: route.path, body: strings.ReplaceAll(route.body, "gamma", "gamma"+string(rune('a'+index)))})
				response := h.do(request)
				want := http.StatusOK
				if route.path == "/v1/workspaces" {
					want = http.StatusCreated
				}
				if response.Code != want {
					t.Fatalf("%s %s status=%d body=%s", credential, route.path, response.Code, response.Body.String())
				}
			}
		}
	})
	t.Run("WorkspaceCreatorsCreateButCannotProvision", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		for _, name := range creatorNames {
			for _, credential := range []string{"pat", "session"} {
				// Neither the query nor the header names a workspace the caller
				// is bound in: creation reads no workspace context.
				id := "created-" + name + "-" + credential
				request := h.asCredential(name, credential, instanceRequest{method: http.MethodPost, path: "/v1/workspaces?workspace_id=gamma", body: `{"id":"` + id + `","name":"Created ` + name + " " + credential + `"}`,
					headers: map[string]string{"X-Workspace-ID": "gamma"}})
				response := h.do(request)
				if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), `"id":"`+id+`"`) {
					t.Fatalf("%s %s creation status=%d body=%s", name, credential, response.Code, response.Body.String())
				}
				if role := h.role(h.users[name].ID, id); role != core.WorkspaceRoleOperator {
					t.Fatalf("%s %s creator binding=%q", name, credential, role)
				}
				if role := h.role(h.owner.ID, id); role != "" {
					t.Fatalf("creation by %s bound the owner as %q", name, role)
				}
			}
		}
		creates, queued := h.control.creates, h.queued
		for _, name := range creatorNames {
			for _, credential := range []string{"pat", "session"} {
				for _, route := range routes {
					if route.path == "/v1/workspaces" {
						continue
					}
					for _, variant := range refusedVariants(h.owner.ID) {
						body := route.body
						if variant.body != "" {
							body = variant.body
						}
						request := h.asCredential(name, credential, instanceRequest{method: http.MethodPost, path: route.path + variant.path, body: body, headers: variant.headers})
						if response := h.do(request); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
							t.Fatalf("%s %s %s%s body=%q status=%d response=%q", name, credential, route.path, variant.path, body, response.Code, response.Body.String())
						}
					}
				}
			}
		}
		if h.provisioner.calls != 0 || h.provisioner.statusCalls != 0 || h.control.creates != creates || h.queued != queued {
			t.Fatalf("refused provisioning reached the store: provisions=%d creates=%d queued=%d", h.provisioner.calls, h.control.creates-creates, h.queued-queued)
		}
	})
	t.Run("LowerRolesReceiveUniformNotFoundBeforeAnyEffect", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		for _, name := range lowerRoleNames {
			for _, credential := range []string{"pat", "session"} {
				for _, route := range routes {
					for _, variant := range refusedVariants(h.owner.ID) {
						body := route.body
						if variant.body != "" {
							body = variant.body
						}
						request := h.asCredential(name, credential, instanceRequest{method: http.MethodPost, path: route.path + variant.path, body: body, headers: variant.headers})
						if response := h.do(request); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
							t.Fatalf("%s %s %s%s body=%q status=%d response=%q", name, credential, route.path, variant.path, body, response.Code, response.Body.String())
						}
					}
				}
			}
		}
		if effects := h.sideEffects(); effects != 0 {
			t.Fatalf("refused lower roles caused %d store or queue calls", effects)
		}
	})
	t.Run("CredentialClassRefusals", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		for name, request := range map[string]instanceRequest{
			"missing":         {},
			"invalid":         {bearer: "not-a-credential"},
			"owner agent":     {bearer: h.agent},
			"owner worker":    {bearer: h.worker},
			"operator agent":  {bearer: h.operatorAgent},
			"operator worker": {bearer: h.operatorWorker},
		} {
			for _, route := range routes {
				for _, body := range []string{route.body, "{"} {
					request.method, request.path, request.body = http.MethodPost, route.path, body
					if response := h.do(request); response.Code != http.StatusUnauthorized {
						t.Fatalf("%s %s body=%q status=%d body=%s", name, route.path, body, response.Code, response.Body.String())
					}
				}
			}
		}
		for _, name := range []string{"owner", "alpha-operator"} {
			for proof, headers := range map[string]map[string]string{
				"missing CSRF":   {"Origin": "http://example.com"},
				"foreign origin": {"X-Conveyor-CSRF": "1", "Origin": "http://attacker.test"},
			} {
				session := h.session
				if name != "owner" {
					session = h.sessions[name]
				}
				for _, route := range routes {
					if response := h.do(instanceRequest{method: http.MethodPost, path: route.path, body: route.body, session: session, headers: headers}); response.Code != http.StatusForbidden {
						t.Fatalf("%s session %s %s status=%d body=%s", name, proof, route.path, response.Code, response.Body.String())
					}
				}
			}
		}
		if effects := h.sideEffects(); effects != 0 {
			t.Fatalf("credential refusals caused %d store or queue calls", effects)
		}
	})
	t.Run("DeactivatedOperatorReceivesNotFound", func(t *testing.T) {
		// A credential of an account that is already deactivated fails
		// authentication with 401; the admission 404 does not replace it.
		h := newInstanceAdminHarness(t)
		h.deactivate(h.users["beta-operator"].ID)
		for _, route := range routes {
			if response := h.do(instanceRequest{method: http.MethodPost, path: route.path, body: route.body, bearer: h.nonowners["beta-operator"]}); response.Code != http.StatusUnauthorized {
				t.Fatalf("already deactivated %s status=%d body=%s", route.path, response.Code, response.Body.String())
			}
		}
		// An operator deactivated after its credential authenticated reaches
		// admission as an inactive account whose remaining binding admits
		// nothing. Each route gets a fresh deployment, because the account
		// stays deactivated after its first request.
		for _, route := range routes {
			h := newInstanceAdminHarness(t)
			target := h.users["alpha-operator"].ID
			h.server.Credentials = deactivatingVerifier{CredentialVerifier: h.st, deactivate: func(userID string) {
				if userID == target {
					h.deactivate(userID)
				}
			}}
			if response := h.do(instanceRequest{method: http.MethodPost, path: route.path, body: route.body, bearer: h.nonowners["alpha-operator"]}); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
				t.Fatalf("deactivated former operator %s status=%d body=%q", route.path, response.Code, response.Body.String())
			}
			if effects := h.sideEffects(); effects != 0 {
				t.Fatalf("deactivated operator caused %d store or queue calls", effects)
			}
		}
	})
	t.Run("AuthorityFailsClosed", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		h.server.Memberships = nil
		for _, token := range []string{h.ownerPAT, h.nonowners["alpha-operator"]} {
			for _, route := range routes {
				if response := h.do(instanceRequest{method: http.MethodPost, path: route.path, body: route.body, bearer: token}); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
					t.Fatalf("missing authority %s status=%d body=%s", route.path, response.Code, response.Body.String())
				}
			}
		}
		// An owner-check error answers the generic 500 on both routes and
		// never falls through to the workspace-creator check.
		ownerFailure := &countingCreationAuthority{MembershipStore: h.st, instanceErr: errors.New("authority secret detail")}
		h.server.Memberships = ownerFailure
		for _, token := range []string{h.ownerPAT, h.nonowners["alpha-operator"]} {
			for _, route := range routes {
				response := h.do(instanceRequest{method: http.MethodPost, path: route.path, body: route.body, bearer: token})
				if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
					t.Fatalf("erroring owner check %s status=%d body=%q", route.path, response.Code, response.Body.String())
				}
			}
		}
		if want := 2 * len(routes); ownerFailure.instanceCalls != want || ownerFailure.deploymentCalls != 0 {
			t.Fatalf("owner-check error consulted instance=%d deployment=%d, want %d and 0", ownerFailure.instanceCalls, ownerFailure.deploymentCalls, want)
		}
		// A workspace-creator-check error answers the generic 500 for a
		// nonowner; the owner short-circuits before that check.
		creatorFailure := &countingCreationAuthority{MembershipStore: h.st, deploymentErr: errors.New("authority secret detail")}
		h.server.Memberships = creatorFailure
		response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: routes[1].body, bearer: h.nonowners["alpha-operator"]})
		if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
			t.Fatalf("erroring creator check status=%d body=%q", response.Code, response.Body.String())
		}
		if effects := h.sideEffects(); effects != 0 {
			t.Fatalf("failed authority caused %d store or queue calls", effects)
		}
		if response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: `{"id":"owner-short-circuit","name":"Owner Short Circuit"}`, bearer: h.ownerPAT}); response.Code != http.StatusCreated {
			t.Fatalf("owner with failing creator check status=%d body=%s", response.Code, response.Body.String())
		}
		if creatorFailure.instanceCalls != 2 || creatorFailure.deploymentCalls != 1 {
			t.Fatalf("checks consulted instance=%d deployment=%d, want 2 and 1", creatorFailure.instanceCalls, creatorFailure.deploymentCalls)
		}
	})
	t.Run("CredentialDerivedActorDespiteSpoofedHeader", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		creator := h.users["beta-operator"]
		for index, caller := range []struct{ token, userID string }{{h.ownerPAT, h.owner.ID}, {h.nonowners["beta-operator"], creator.ID}} {
			id := "spoofed-" + string(rune('a'+index))
			response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: `{"id":"` + id + `","name":"Spoofed ` + id + `"}`, bearer: caller.token,
				headers: map[string]string{"X-Conveyor-Actor": "user:someone-else"}})
			if response.Code != http.StatusCreated {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if len(h.control.actors) != index+1 || h.control.actors[index].ID != store.UserActorID(caller.userID) || h.control.actors[index].Role != core.ActorUser {
				t.Fatalf("creation actor=%+v want %s", h.control.actors, store.UserActorID(caller.userID))
			}
			if role := h.role(caller.userID, id); role != core.WorkspaceRoleOperator {
				t.Fatalf("creator binding=%q", role)
			}
		}
	})
}

// adminRuleKindVerifier authenticates through the real store, records the owner
// of each credential it verified, and reports that credential under kind.
// Nothing else about the credential changes.
type adminRuleKindVerifier struct {
	CredentialVerifier
	kind     core.CredentialKind
	verified []string
}

func (v *adminRuleKindVerifier) VerifyCredential(ctx context.Context, value string) (core.AuthenticatedCredential, error) {
	credential, err := v.CredentialVerifier.VerifyCredential(ctx, value)
	if err == nil {
		v.verified = append(v.verified, credential.OwnerUserID)
		credential.Kind = v.kind
	}
	return credential, err
}

// adminRuleAccountCount counts the accounts the volatile backend stores. No
// public read lists every account, so it reads the backend's own map, only
// while no request runs.
func adminRuleAccountCount(t *testing.T, st store.Backend) int {
	t.Helper()
	users := reflect.ValueOf(st).Elem().FieldByName("users")
	if !users.IsValid() || users.Kind() != reflect.Map || users.Type().Key().Kind() != reflect.String {
		t.Fatal("volatile backend no longer keeps its accounts in a users map keyed by ID")
	}
	return users.Len()
}

func adminRuleWorkspaceCount(t *testing.T, st store.Backend) int {
	t.Helper()
	workspaces, err := st.ListWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(workspaces)
}

// TestAdminRuleVerifiedOwnerKind proves that a verified credential of a kind
// other than user admits nothing, even when the instance administrator owns
// it: both administration routes answer 401 with the bearer challenge and
// write nothing. The same request under kind user then succeeds and writes one
// row, so only the kind causes the refusal (DEC-275; component-http-api,
// component-identity-membership).
func TestAdminRuleVerifiedOwnerKind(t *testing.T) {
	for _, route := range []struct {
		name, path, body              string
		status, accounts, workspaces  int
		provisions, creations, queued int
		statusActs                    int
	}{
		{name: "users", path: "/v1/users", body: `{"email":"new-person@example.test","display_name":"New Person"}`,
			status: http.StatusOK, accounts: 1, provisions: 1},
		{name: "workspaces", path: "/v1/workspaces", body: `{"id":"gamma","name":"Gamma"}`,
			status: http.StatusCreated, workspaces: 1, creations: 1, queued: 1},
		{name: "deactivate", path: "/v1/users/deactivate", body: `{"email":"alpha-viewer@example.test"}`, status: http.StatusOK, statusActs: 1},
		{name: "reactivate", path: "/v1/users/reactivate", body: `{"email":"alpha-viewer@example.test"}`, status: http.StatusOK, statusActs: 1},
	} {
		t.Run(route.name, func(t *testing.T) {
			h := newInstanceAdminHarness(t)
			verifier := &adminRuleKindVerifier{CredentialVerifier: h.server.Credentials, kind: "agent"}
			h.server.Credentials = verifier
			accounts, workspaces := adminRuleAccountCount(t, h.st), adminRuleWorkspaceCount(t, h.st)
			request := instanceRequest{method: http.MethodPost, path: route.path, body: route.body, bearer: h.ownerPAT}

			response := h.do(request)
			if len(verifier.verified) != 1 || verifier.verified[0] != h.owner.ID {
				t.Fatalf("%s: verified owners=%v, want only %s", route.name, verifier.verified, h.owner.ID)
			}
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("%s: verified agent admitted: status=%d body=%q, want 401", route.name, response.Code, response.Body.String())
			}
			if challenge := response.Header().Values("WWW-Authenticate"); len(challenge) != 1 || challenge[0] != "Bearer" {
				t.Fatalf("%s: missing Bearer challenge: WWW-Authenticate=%q", route.name, challenge)
			}
			if after := adminRuleAccountCount(t, h.st); after != accounts {
				t.Fatalf("%s: refusal changed account count from %d to %d", route.name, accounts, after)
			}
			if after := adminRuleWorkspaceCount(t, h.st); after != workspaces {
				t.Fatalf("%s: refusal changed workspace count from %d to %d", route.name, workspaces, after)
			}
			if effects := h.sideEffects(); effects != 0 {
				t.Fatalf("%s: refusal caused %d store or queue calls", route.name, effects)
			}

			verifier.kind = core.CredentialUser
			response = h.do(request)
			if len(verifier.verified) != 2 || verifier.verified[1] != h.owner.ID {
				t.Fatalf("%s: verified owners=%v, want %s twice", route.name, verifier.verified, h.owner.ID)
			}
			if response.Code != route.status {
				t.Fatalf("%s: owner user refused: status=%d body=%q, want %d", route.name, response.Code, response.Body.String(), route.status)
			}
			if added := adminRuleAccountCount(t, h.st) - accounts; added != route.accounts {
				t.Fatalf("%s: owner user added %d accounts, want %d", route.name, added, route.accounts)
			}
			if added := adminRuleWorkspaceCount(t, h.st) - workspaces; added != route.workspaces {
				t.Fatalf("%s: owner user added %d workspaces, want %d", route.name, added, route.workspaces)
			}
			if h.provisioner.statusCalls != route.statusActs {
				t.Fatalf("%s: owner user caused %d account status acts, want %d", route.name, h.provisioner.statusCalls, route.statusActs)
			}
			if h.provisioner.calls != route.provisions || h.control.creates != route.creations || h.queued != route.queued {
				t.Fatalf("%s: owner user calls provisions=%d creations=%d queued=%d, want %d, %d and %d", route.name,
					h.provisioner.calls, h.control.creates, h.queued, route.provisions, route.creations, route.queued)
			}
		})
	}
}

func TestInstanceAdministrationProvisioningAcknowledgement(t *testing.T) {
	h := newInstanceAdminHarness(t)
	// Fixture setup writes events, so it binds the explicit system actor
	// (component-persistence, Actor context).
	ctx := store.WithActor(t.Context(), store.SystemActor())
	existing, err := h.st.ProvisionIdentityUser(ctx, "existing@example.test", "Existing Name")
	if err != nil {
		t.Fatal(err)
	}
	deactivated, err := h.st.ProvisionIdentityUser(ctx, "inactive@example.test", "Inactive")
	if err != nil {
		t.Fatal(err)
	}
	deactivator, ok := h.st.(interface {
		DeactivateIdentityUser(context.Context, string) (core.IdentityUser, error)
	})
	if !ok {
		t.Fatal("volatile backend lacks account deactivation")
	}
	system := store.WithActor(ctx, store.Actor{ID: "system", Role: core.ActorSystem})
	if _, err = deactivator.DeactivateIdentityUser(system, deactivated.ID); err != nil {
		t.Fatal(err)
	}
	granter := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "fixture", OwnerUserID: h.owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(h.owner.ID), Role: core.ActorUser})
	// The deactivated account has a pending invitation the no-op must not redeem.
	if grant, err := h.st.GrantWorkspaceRole(granter, deactivated.Email, "alpha", core.WorkspaceRoleViewer); err != nil || !grant.Invitation {
		t.Fatalf("pending invitation grant=%+v err=%v", grant, err)
	}
	bodies := map[string]string{}
	for name, body := range map[string]string{
		"new":         `{"email":"  Fresh@Example.TEST ","display_name":"Fresh"}`,
		"active":      `{"email":"EXISTING@example.test","display_name":"Changed Name"}`,
		"deactivated": `{"email":"inactive@example.test","display_name":"Reactivate Me"}`,
	} {
		response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/users", body: body, bearer: h.ownerPAT})
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", name, response.Code, response.Body.String())
		}
		bodies[name] = response.Body.String()
	}
	for name, body := range bodies {
		if body != "{\"accepted\":true}\n" {
			t.Fatalf("%s acknowledgement=%q", name, body)
		}
		for _, leaked := range []string{existing.ID, deactivated.ID, "email", "display_name", "status", "created_at", "id"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("%s acknowledgement leaks %q: %s", name, leaked, body)
			}
		}
	}
	if caller, err := h.st.GetCallerIdentity(ctx, existing.ID, ""); err != nil || caller.DisplayName != "Existing Name" {
		t.Fatalf("existing account changed: %+v err=%v", caller, err)
	}
	if _, err := h.st.GetCallerIdentity(ctx, deactivated.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deactivated account was reactivated: err=%v", err)
	}
	if role, err := h.st.GetCallerIdentity(ctx, deactivated.ID, "alpha"); err == nil {
		t.Fatalf("deactivated provisioning redeemed an invitation: %+v", role)
	}
	invitations, err := h.st.ListWorkspaceInvitations(ctx, "alpha")
	if err != nil || len(invitations) != 1 || invitations[0].Email != deactivated.Email {
		t.Fatalf("pending invitation after no-op=%+v err=%v", invitations, err)
	}
	// The three accepted requests above reached the provisioner, so an
	// unchanged count below shows that no refusal did. Each refusal names its
	// field and message in fixed bytes (DEC-275; component-http-api).
	calls := h.provisioner.calls
	if calls != 3 {
		t.Fatalf("accepted requests reached the provisioner %d times, want 3", calls)
	}
	for _, refusal := range []struct{ name, field, body, want string }{
		{"malformed body", "user", `{`, `{"error":"validation_failed","fields":[{"field":"user","message":"must be valid JSON with only email and display_name fields"}]}` + "\n"},
		{"bad email", "email", `{"email":"not-an-email","display_name":"X"}`, `{"error":"validation_failed","fields":[{"field":"email","message":"must be a valid email address"}]}` + "\n"},
		{"blank name", "display_name", `{"email":"x@example.test","display_name":" "}`, `{"error":"validation_failed","fields":[{"field":"display_name","message":"is required"}]}` + "\n"},
		{"unknown field", "user", `{"email":"x@example.test","display_name":"X","role":"operator"}`, `{"error":"validation_failed","fields":[{"field":"user","message":"must be valid JSON with only email and display_name fields"}]}` + "\n"},
	} {
		response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/users", body: refusal.body, bearer: h.ownerPAT})
		if response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s validation (%s) body=%q status=%d", refusal.field, refusal.name, refusal.body, response.Code)
		}
		if want := (http.Header{"Content-Type": {"application/json"}, "Vary": {"Accept-Encoding"}}); !reflect.DeepEqual(response.Header(), want) {
			t.Fatalf("%s validation headers differ (%s): got %v, want %v", refusal.field, refusal.name, response.Header(), want)
		}
		if response.Body.String() != refusal.want {
			t.Fatalf("%s validation bytes differ (%s): got %q, want %q", refusal.field, refusal.name, response.Body.String(), refusal.want)
		}
	}
	if h.provisioner.calls != calls {
		t.Fatal("validation refusals reached the store")
	}
	h.provisioner.err = errors.New("database secret detail")
	if response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/users", body: `{"email":"x@example.test","display_name":"X"}`, bearer: h.ownerPAT}); response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
		t.Fatalf("infrastructure failure status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestInstanceAdministrationWorkspaceCollisionResponse(t *testing.T) {
	h := newInstanceAdminHarness(t)
	if response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: `{"id":"taken","name":"Taken Name"}`, bearer: h.ownerPAT}); response.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", response.Code, response.Body.String())
	}
	// The owner and a nonowner workspace creator get the same opaque answer
	// for an ID collision, a normalized-name collision, and a collision with
	// a workspace hidden from them (AC-1.5; DEC-75(7)). beta-operator is bound
	// only in beta, so taken and alpha are hidden from it.
	for caller, token := range map[string]string{"owner": h.ownerPAT, "beta-operator": h.nonowners["beta-operator"]} {
		creates, queued := h.control.creates, h.queued
		workspaces, err := h.st.ListWorkspaces(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"id":                     `{"id":"taken","name":"Another Name"}`,
			"normalized name":        `{"id":"another","name":"  TAKEN NAME "}`,
			"hidden id":              `{"id":"alpha","name":"Not Alpha"}`,
			"hidden normalized name": `{"id":"not-alpha","name":" ALPHA"}`,
		} {
			response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: body, bearer: token})
			if response.Code != http.StatusConflict || response.Body.String() != workspaceConflict {
				t.Fatalf("%s %s collision status=%d body=%q", caller, name, response.Code, response.Body.String())
			}
		}
		after, err := h.st.ListWorkspaces(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(workspaces) {
			t.Fatalf("%s collisions added workspaces: before=%d after=%d", caller, len(workspaces), len(after))
		}
		// Each colliding request reached the store once and registered its
		// queue candidate, and none left a workspace, binding, or row behind.
		if h.control.creates-creates != 4 || h.queued-queued != 4 {
			t.Fatalf("%s collisions creates=%d queued=%d", caller, h.control.creates-creates, h.queued-queued)
		}
	}
	for _, userID := range []string{h.users["beta-operator"].ID, h.owner.ID} {
		for _, workspace := range []string{"another", "not-alpha"} {
			if role := h.role(userID, workspace); role != "" {
				t.Fatalf("collision left a %q binding in %s", role, workspace)
			}
		}
	}
	if role := h.role(h.users["beta-operator"].ID, "taken"); role != "" {
		t.Fatalf("collision granted the creator a %q binding in the hidden workspace", role)
	}
	// Lower roles are refused before the collision lookup and queue
	// registration, whether or not the ID exists.
	creates, queued := h.control.creates, h.queued
	for _, body := range []string{`{"id":"taken","name":"Hit"}`, `{"id":"never-created","name":"Miss"}`} {
		response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: body, bearer: h.nonowners["alpha-maintainer"]})
		if response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
			t.Fatalf("lower role body=%s status=%d response=%q", body, response.Code, response.Body.String())
		}
	}
	if h.control.creates != creates || h.queued != queued {
		t.Fatal("a lower role reached the collision lookup or queue registration")
	}
	if role := h.role(h.owner.ID, "taken"); role != core.WorkspaceRoleOperator {
		t.Fatalf("creator binding=%q", role)
	}
}

func TestInstanceAdministrationWorkspaceValidation(t *testing.T) {
	h := newInstanceAdminHarness(t)
	accepted := []string{
		`{"id":"a","name":"One Character Slug"}`,
		`{"id":"` + strings.Repeat("b", 63) + `","name":"Longest Slug"}`,
		`{"id":"long-name","name":"` + strings.Repeat("n", 200) + `"}`,
	}
	for _, body := range accepted {
		if response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: body, bearer: h.ownerPAT}); response.Code != http.StatusCreated {
			t.Fatalf("accepted body status=%d response=%s", response.Code, response.Body.String())
		}
	}
	creates, queued := h.control.creates, h.queued
	for _, body := range []string{
		`{"id":"` + strings.Repeat("c", 64) + `","name":"Too Long Slug"}`,
		`{"id":"too-long-name","name":"` + strings.Repeat("n", 201) + `"}`,
		`{"id":"malformed"`,
		`{"id":"routing","name":"Routing","routing":{}}`,
		`{"id":"nested","name":"Nested","document":{"repos":[{"name":"r","model":null}]}}`,
		`{"id":"empty","name":"Empty","document":{"execution":{"setups":""}}}`,
	} {
		if response := h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: body, bearer: h.ownerPAT}); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("refused body=%s status=%d response=%s", body, response.Code, response.Body.String())
		}
	}
	if h.control.creates != creates || h.queued != queued {
		t.Fatalf("validation refusals persisted or registered queues: creates=%d queued=%d", h.control.creates-creates, h.queued-queued)
	}
}

// TestWorkspaceCreationProjectionMatchesAdmission proves that GET /v1/me
// can_create_workspaces and POST /v1/workspaces admission come from the same
// predicate: flipping one fixture authority between requests changes both
// together. While refused, malformed and colliding bodies get the uniform 404
// with no store or queue call; once admitted, a valid unique request creates
// the workspace. Account provisioning stays on AuthorizeInstanceAdministration
// (component-http-api, component-identity-membership).
func TestWorkspaceCreationProjectionMatchesAdmission(t *testing.T) {
	h := newInstanceAdminHarness(t)
	token := h.nonowners["alpha-operator"]
	caller, err := h.st.VerifyPersonalAccessToken(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	authority := &membershipFixture{instanceAdmins: map[string]bool{}}
	h.server.Memberships = authority
	creationRight := func() bool {
		t.Helper()
		return decodeCallerIdentityProjection(t, h.do(instanceRequest{method: http.MethodGet, path: "/v1/me", bearer: token})).creationRight(t)
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		return h.do(instanceRequest{method: http.MethodPost, path: path, body: body, bearer: token})
	}

	if creationRight() {
		t.Fatal("refused caller read can_create_workspaces=true")
	}
	for _, body := range []string{"{", `{"id":"alpha","name":"Delta"}`, `{"id":"delta","name":"Alpha"}`, `{"id":"delta","name":"Delta"}`} {
		if response := post("/v1/workspaces", body); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
			t.Fatalf("refused create body=%q status=%d response=%q", body, response.Code, response.Body.String())
		}
	}
	if response := post("/v1/users", `{"email":"new-person@example.test","display_name":"New Person"}`); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
		t.Fatalf("refused provisioning status=%d response=%q", response.Code, response.Body.String())
	}
	if effects := h.sideEffects(); effects != 0 {
		t.Fatalf("refused caller caused %d store or queue calls", effects)
	}

	authority.instanceAdmins[caller.ID] = true
	if !creationRight() {
		t.Fatal("admitted caller read can_create_workspaces=false")
	}
	if response := post("/v1/workspaces", `{"id":"delta","name":"Delta"}`); response.Code != http.StatusCreated || h.control.creates != 1 {
		t.Fatalf("admitted create status=%d response=%s creates=%d", response.Code, response.Body.String(), h.control.creates)
	}
	if response := post("/v1/users", `{"email":"new-person@example.test","display_name":"New Person"}`); response.Code != http.StatusOK || h.provisioner.calls != 1 {
		t.Fatalf("provisioning status=%d response=%s calls=%d", response.Code, response.Body.String(), h.provisioner.calls)
	}

	authority.instanceAdmins[caller.ID] = false
	before := h.sideEffects()
	if creationRight() {
		t.Fatal("revoked caller read can_create_workspaces=true")
	}
	if response := post("/v1/workspaces", `{"id":"epsilon","name":"Epsilon"}`); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound || h.sideEffects() != before {
		t.Fatalf("revoked create status=%d response=%q effects=%d", response.Code, response.Body.String(), h.sideEffects()-before)
	}
	// Each request consulted the one authority exactly once: three projection
	// reads, four refused and one admitted creation, one refused and one
	// admitted provisioning, and the final refused creation.
	if authority.instanceCalls != 11 {
		t.Fatalf("instance authority calls=%d, want 11", authority.instanceCalls)
	}
}

// TestWorkspaceCreationFollowsOperatorBinding proves the creation right
// follows a real operator binding in any workspace, not the selected one.
// mixed is contributor in alpha and the second operator of beta: GET /v1/me
// serves true unscoped and scoped to alpha, and POST /v1/workspaces admits it
// (a malformed body reaches the 422 validation, so nothing is created and no
// new binding keeps the right alive). Revoking its beta binding turns the
// field false and the route's answer into the uniform 404, with no change to
// the persisted credential (DEC-75(2); component-http-api,
// component-identity-membership).
func TestWorkspaceCreationFollowsOperatorBinding(t *testing.T) {
	h := newInstanceAdminHarness(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	granter := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "fixture", OwnerUserID: h.users["beta-operator"].ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(h.users["beta-operator"].ID), Role: core.ActorUser})
	mixed, err := h.st.ProvisionIdentityUser(granter, "mixed@example.test", "Mixed")
	if err != nil {
		t.Fatal(err)
	}
	for workspace, role := range map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleContributor, "beta": core.WorkspaceRoleOperator} {
		if _, err := h.st.GrantWorkspaceRole(granter, mixed.Email, workspace, role); err != nil {
			t.Fatal(err)
		}
	}
	issued, err := h.st.IssueOwnPersonalAccessToken(ctx, mixed.ID, "mixed")
	if err != nil {
		t.Fatal(err)
	}
	credentialBefore, err := h.st.VerifyCredential(ctx, issued.Value)
	if err != nil {
		t.Fatal(err)
	}
	creationRight := func(target string) bool {
		t.Helper()
		return decodeCallerIdentityProjection(t, h.do(instanceRequest{method: http.MethodGet, path: target, bearer: issued.Value})).creationRight(t)
	}
	malformed := func() *httptest.ResponseRecorder {
		return h.do(instanceRequest{method: http.MethodPost, path: "/v1/workspaces", body: `{"id":"malformed"`, bearer: issued.Value})
	}

	for _, target := range []string{"/v1/me", "/v1/me?workspace_id=alpha"} {
		if !creationRight(target) {
			t.Fatalf("%s: operator elsewhere read can_create_workspaces=false", target)
		}
	}
	if response := malformed(); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("admitted malformed create status=%d body=%s", response.Code, response.Body.String())
	}

	if err := h.st.RevokeWorkspaceRole(granter, mixed.ID, "beta"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/v1/me", "/v1/me?workspace_id=alpha"} {
		if creationRight(target) {
			t.Fatalf("%s: contributor-only account read can_create_workspaces=true", target)
		}
	}
	if response := malformed(); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
		t.Fatalf("revoked create status=%d body=%q", response.Code, response.Body.String())
	}
	credentialAfter, err := h.st.VerifyCredential(ctx, issued.Value)
	if err != nil {
		t.Fatal(err)
	}
	if credentialAfter.Kind != credentialBefore.Kind || credentialAfter.Scope != credentialBefore.Scope || credentialAfter.ID != credentialBefore.ID {
		t.Fatalf("credential changed: before=%+v after=%+v", credentialBefore, credentialAfter)
	}
	if effects := h.sideEffects(); effects != 0 {
		t.Fatalf("binding transition caused %d store or queue calls", effects)
	}
}

// accountActs are the two account status routes with the status and the event
// each one leaves.
var accountActs = []struct{ name, path, status, kind string }{
	{"deactivate", "/v1/users/deactivate", "deactivated", "identity.account_deactivated"},
	{"reactivate", "/v1/users/reactivate", "active", "identity.account_reactivated"},
}

const (
	accountNotFoundBody  = "{\"error\":\"account_not_found\",\"message\":\"No account has this email address.\",\"unchanged\":\"This request changed no account.\",\"next_step\":{\"actor\":\"operator\",\"text\":\"Check the email address and try again.\"}}\n"
	accountProtectedBody = "{\"error\":\"instance_administrator_protected\",\"message\":\"This account is the instance administrator, and Conveyor cannot deactivate it.\",\"unchanged\":\"This request changed no account.\",\"next_step\":{\"actor\":\"operator\",\"text\":\"Choose another account.\"}}\n"
)

// accountAnswer is the whole answer of a successful act.
func accountAnswer(status string, others int, named ...string) string {
	quoted := make([]string, 0, len(named))
	for _, id := range named {
		quoted = append(quoted, strconv.Quote(id))
	}
	return `{"status":"` + status + `","workspaces_without_active_operator":[` + strings.Join(quoted, ",") + `],"other_workspaces_without_active_operator":` + strconv.Itoa(others) + "}\n"
}

// accountState is every taskless event of the store and whether each account
// is active, so a refused request can be shown to change neither.
type accountState struct {
	events []core.Event
	active map[string]bool
}

func (h *instanceAdminHarness) accountState() accountState {
	h.t.Helper()
	ctx := store.WithWorkspace(h.t.Context(), "alpha")
	events, err := h.st.ListEvents(ctx, "")
	if err != nil {
		h.t.Fatal(err)
	}
	state := accountState{events: events, active: map[string]bool{}}
	for name, user := range h.users {
		state.active[name] = h.accountActive(user.ID)
	}
	state.active["owner"] = h.accountActive(h.owner.ID)
	return state
}

func (h *instanceAdminHarness) accountActive(userID string) bool {
	h.t.Helper()
	_, err := h.st.GetCallerIdentity(h.t.Context(), userID, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.t.Fatal(err)
	}
	return err == nil
}

// requireAccountsUnchanged compares the ledger first and the accounts second.
func (h *instanceAdminHarness) requireAccountsUnchanged(what string, before accountState) {
	h.t.Helper()
	after := h.accountState()
	if !reflect.DeepEqual(after.events, before.events) {
		h.t.Fatalf("%s: the ledger went from %d to %d events", what, len(before.events), len(after.events))
	}
	if !reflect.DeepEqual(after.active, before.active) {
		h.t.Fatalf("%s: active accounts went from %v to %v", what, before.active, after.active)
	}
}

// requireAccountEvent requires exactly one new event, by the owner, that names
// the account and holds no other key.
func (h *instanceAdminHarness) requireAccountEvent(what, kind string, target core.IdentityUser, before accountState) {
	h.t.Helper()
	after := h.accountState()
	if len(after.events) != len(before.events)+1 || !reflect.DeepEqual(after.events[:len(before.events)], before.events) {
		h.t.Fatalf("%s: the ledger went from %d to %d events, want one more", what, len(before.events), len(after.events))
	}
	event := after.events[len(before.events)]
	if event.Kind != kind || event.ActorID != "user:"+h.owner.ID || event.ActorRole != core.ActorUser {
		h.t.Fatalf("%s: event kind=%s actor=%s role=%s", what, event.Kind, event.ActorID, event.ActorRole)
	}
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		h.t.Fatal(err)
	}
	if want := (map[string]any{"user_id": target.ID, "email": target.Email}); !reflect.DeepEqual(payload, want) {
		h.t.Fatalf("%s: the payload has %d keys or other values than the account's ID and email", what, len(payload))
	}
}

// countedBody counts the bytes that a handler reads.
type countedBody struct {
	*strings.Reader
	read int
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}

// doCounted sends request and reports how much of its body was read.
func (h *instanceAdminHarness) doCounted(request instanceRequest) (*httptest.ResponseRecorder, int) {
	h.t.Helper()
	body := &countedBody{Reader: strings.NewReader(request.body)}
	r := httptest.NewRequest(http.MethodPost, request.path, body)
	if request.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+request.bearer)
	}
	if request.session != "" {
		r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: request.session})
	}
	for key, value := range request.headers {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(w, r)
	return w, body.read
}

func accountRequest(path, email string) instanceRequest {
	body, _ := json.Marshal(map[string]string{"email": email})
	return instanceRequest{method: http.MethodPost, path: path, body: string(body)}
}

// failingCredentials cannot read any credential.
type failingCredentials struct{ err error }

func (f failingCredentials) VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error) {
	return core.AuthenticatedCredential{}, f.err
}

// TestAccountStatusHTTP covers POST /v1/users/deactivate and
// POST /v1/users/reactivate over the volatile backend.
// case: AC-1.6
func TestAccountStatusHTTP(t *testing.T) {
	t.Run("Acts", func(t *testing.T) {
		for _, credential := range []string{"pat", "session"} {
			h := newInstanceAdminHarness(t)
			target := h.users["alpha-viewer"]
			// Each act runs twice: the first changes the account, and the repeat
			// answers the same bytes and changes nothing. The client-named actor
			// never reaches the event.
			for _, act := range accountActs {
				for repeat := range 2 {
					what := credential + " " + act.name + " " + strconv.Itoa(repeat)
					before := h.accountState()
					request := accountRequest(act.path, "  ALPHA-Viewer@example.test ")
					request.headers = map[string]string{"X-Conveyor-Actor": "user:someone-else"}
					response := h.do(h.asCredential("owner", credential, request))
					if response.Code != http.StatusOK || response.Body.String() != accountAnswer(act.status, 0) {
						t.Fatalf("%s: status=%d body=%q", what, response.Code, response.Body.String())
					}
					if repeat == 0 {
						h.requireAccountEvent(what, act.kind, target, before)
					} else {
						h.requireAccountsUnchanged(what, before)
					}
					if active := h.accountActive(target.ID); active != (act.status == "active") {
						t.Fatalf("%s: account active=%v", what, active)
					}
					// The person's own token follows the account at once.
					want := http.StatusUnauthorized
					if act.status == "active" {
						want = http.StatusOK
					}
					if got := h.do(instanceRequest{method: http.MethodGet, path: "/v1/me", bearer: h.nonowners["alpha-viewer"]}); got.Code != want {
						t.Fatalf("%s: the account's token answers %d, want %d", what, got.Code, want)
					}
				}
			}
			if h.provisioner.statusCalls != 4 {
				t.Fatalf("%s: %d acts reached the store, want 4", credential, h.provisioner.statusCalls)
			}
		}
	})

	t.Run("Credential", func(t *testing.T) {
		for _, act := range accountActs {
			h := newInstanceAdminHarness(t)
			h.deactivate(h.users["beta-operator"].ID)
			before := h.accountState()
			for name, request := range map[string]instanceRequest{
				"no credential":    {},
				"bad token":        {bearer: "not-a-credential"},
				"bad session":      {session: "not-a-session", headers: sessionProof()},
				"inactive token":   {bearer: h.nonowners["beta-operator"]},
				"inactive session": {session: h.sessions["beta-operator"], headers: sessionProof()},
			} {
				request.path, request.body = act.path, `{"email":"alpha-viewer@example.test"}`
				response, read := h.doCounted(request)
				if response.Code != http.StatusUnauthorized || response.Body.String() != "unauthorized\n" || response.Header().Get("WWW-Authenticate") != "Bearer" {
					t.Fatalf("%s %s: status=%d body=%q", act.name, name, response.Code, response.Body.String())
				}
				if read != 0 {
					t.Fatalf("%s %s: read %d bytes of the body before the refusal", act.name, name, read)
				}
			}
			h.requireAccountsUnchanged(act.name, before)
			if h.provisioner.statusCalls != 0 {
				t.Fatalf("%s: refused credentials reached the store %d times", act.name, h.provisioner.statusCalls)
			}
			request := accountRequest(act.path, "alpha-viewer@example.test")
			request.bearer = h.ownerPAT
			if response, read := h.doCounted(request); response.Code != http.StatusOK || read != len(request.body) || h.provisioner.statusCalls != 1 {
				t.Fatalf("%s by the owner: status=%d read=%d of %d calls=%d", act.name, response.Code, read, len(request.body), h.provisioner.statusCalls)
			}
		}
	})

	t.Run("Proof", func(t *testing.T) {
		for _, act := range accountActs {
			h := newInstanceAdminHarness(t)
			authority := &countingCreationAuthority{MembershipStore: h.st}
			h.server.Memberships = authority
			before := h.accountState()
			for _, name := range []string{"alpha-viewer", "alpha-operator", "owner"} {
				for proof, want := range map[string]struct {
					headers map[string]string
					body    string
				}{
					"no proof":       {map[string]string{"Origin": "http://example.com"}, "CSRF proof required\n"},
					"foreign origin": {map[string]string{"X-Conveyor-CSRF": "1", "Origin": "http://attacker.test"}, "invalid request origin\n"},
				} {
					request := h.asCredential(name, "session", accountRequest(act.path, "alpha-executor@example.test"))
					request.headers = want.headers
					response, read := h.doCounted(request)
					if response.Code != http.StatusForbidden || response.Body.String() != want.body {
						t.Fatalf("%s %s %s: status=%d body=%q", act.name, name, proof, response.Code, response.Body.String())
					}
					if read != 0 || authority.instanceCalls != 0 {
						t.Fatalf("%s %s %s: read %d bytes and asked the authority %d times", act.name, name, proof, read, authority.instanceCalls)
					}
				}
			}
			h.requireAccountsUnchanged(act.name, before)
			// The same sessions with the proof reach the authority check, which
			// hides the route from the viewer and admits the owner.
			if response := h.do(h.asCredential("alpha-viewer", "session", accountRequest(act.path, "alpha-executor@example.test"))); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound || authority.instanceCalls != 1 {
				t.Fatalf("%s proved viewer: status=%d body=%q authority calls=%d", act.name, response.Code, response.Body.String(), authority.instanceCalls)
			}
			if response := h.do(h.asCredential("owner", "session", accountRequest(act.path, "alpha-executor@example.test"))); response.Code != http.StatusOK || authority.instanceCalls != 2 {
				t.Fatalf("%s proved owner: status=%d authority calls=%d", act.name, response.Code, authority.instanceCalls)
			}
		}
	})

	t.Run("Hidden", func(t *testing.T) {
		for _, act := range accountActs {
			h := newInstanceAdminHarness(t)
			h.deactivate(h.users["alpha-executor"].ID)
			before := h.accountState()
			for name := range h.nonowners {
				if name == "alpha-executor" {
					continue
				}
				for _, credential := range []string{"pat", "session"} {
					// The caller's own account, the owner, an active account, a
					// deactivated account and an address with no account.
					for _, email := range []string{name + "@example.test", "owner@example.test", "beta-operator@example.test", "alpha-executor@example.test", "nobody@example.test"} {
						response, read := h.doCounted(h.asCredential(name, credential, accountRequest(act.path, email)))
						if response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
							t.Fatalf("%s by %s %s for %s: status=%d body=%q", act.name, name, credential, email, response.Code, response.Body.String())
						}
						if read != 0 {
							t.Fatalf("%s by %s %s for %s: read %d bytes before the refusal", act.name, name, credential, email, read)
						}
					}
				}
			}
			if h.provisioner.statusCalls != 0 {
				t.Fatalf("%s: hidden requests reached the store %d times", act.name, h.provisioner.statusCalls)
			}
			// A caller that loses the authority after admission is refused by the
			// store, with the same answer for a known and an unknown address.
			h.server.Memberships = &membershipFixture{instanceAdmins: map[string]bool{h.users["alpha-operator"].ID: true}}
			for _, email := range []string{"alpha-viewer@example.test", "alpha-executor@example.test", "nobody@example.test"} {
				if response := h.do(h.asCredential("alpha-operator", "pat", accountRequest(act.path, email))); response.Code != http.StatusNotFound || response.Body.String() != uniformNotFound {
					t.Fatalf("%s without the authority for %s: status=%d body=%q", act.name, email, response.Code, response.Body.String())
				}
			}
			if h.provisioner.statusCalls != 3 {
				t.Fatalf("%s: %d requests reached the store's own check, want 3", act.name, h.provisioner.statusCalls)
			}
			h.requireAccountsUnchanged(act.name, before)
			h.server.Memberships = h.st
			if response := h.do(h.asCredential("owner", "pat", accountRequest(act.path, "nobody@example.test"))); response.Code != http.StatusNotFound || response.Body.String() != accountNotFoundBody {
				t.Fatalf("%s by the owner for no account: status=%d body=%q", act.name, response.Code, response.Body.String())
			}
			if response := h.do(h.asCredential("owner", "pat", accountRequest(act.path, "alpha-viewer@example.test"))); response.Code != http.StatusOK {
				t.Fatalf("%s by the owner: status=%d body=%q", act.name, response.Code, response.Body.String())
			}
		}
	})

	t.Run("Failure", func(t *testing.T) {
		const secret = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
		failure := errors.New("store-detail-marker " + secret)
		for _, act := range accountActs {
			for step, fail := range map[string]func(*instanceAdminHarness){
				"verification": func(h *instanceAdminHarness) { h.server.Credentials = failingCredentials{failure} },
				"authority": func(h *instanceAdminHarness) {
					h.server.Memberships = &countingCreationAuthority{MembershipStore: h.st, instanceErr: failure}
				},
				"act": func(h *instanceAdminHarness) { h.provisioner.statusErr = failure },
			} {
				h := newInstanceAdminHarness(t)
				credentials := h.server.Credentials
				before := h.accountState()
				fail(h)
				var logged bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logged)
				response := h.do(h.asCredential("owner", "pat", accountRequest(act.path, "alpha-viewer@example.test")))
				log.SetOutput(previous)
				if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
					t.Fatalf("%s %s: status=%d, or a body that is not the generic one", act.name, step, response.Code)
				}
				var lines []string
				for _, line := range strings.Split(logged.String(), "\n") {
					if strings.Contains(line, "store failure") {
						lines = append(lines, line)
					}
				}
				if len(lines) != 1 || !strings.Contains(lines[0], "store-detail-marker") || !strings.Contains(lines[0], act.path) || strings.Contains(lines[0], `request_id=""`) || !strings.Contains(lines[0], "request_id=") {
					t.Fatalf("%s %s: %d failure lines, want one with the cause, the path and the request ID", act.name, step, len(lines))
				}
				if strings.Contains(logged.String(), secret) {
					t.Fatalf("%s %s: the log holds the credential", act.name, step)
				}
				h.requireAccountsUnchanged(act.name+" "+step, before)
				h.server.Credentials, h.server.Memberships, h.provisioner.statusErr = credentials, h.st, nil
				if response := h.do(h.asCredential("owner", "pat", accountRequest(act.path, "alpha-viewer@example.test"))); response.Code != http.StatusOK {
					t.Fatalf("%s after the %s failure: status=%d", act.name, step, response.Code)
				}
			}
		}
	})

	t.Run("Unknown", func(t *testing.T) {
		for _, act := range accountActs {
			h := newInstanceAdminHarness(t)
			before := h.accountState()
			response := h.do(h.asCredential("owner", "pat", accountRequest(act.path, "nobody@example.test")))
			if response.Code != http.StatusNotFound || response.Body.String() != accountNotFoundBody || response.Header().Get("X-Conveyor-Error-Code") != "account_not_found" {
				t.Fatalf("%s: status=%d body=%q", act.name, response.Code, response.Body.String())
			}
			h.requireAccountsUnchanged(act.name, before)
			if h.provisioner.statusCalls != 1 {
				t.Fatalf("%s: the act reached the store %d times, want 1", act.name, h.provisioner.statusCalls)
			}
			if response := h.do(h.asCredential("owner", "pat", accountRequest(act.path, "alpha-viewer@example.test"))); response.Code != http.StatusOK {
				t.Fatalf("%s of a known account: status=%d", act.name, response.Code)
			}
		}
	})

	t.Run("Invalid", func(t *testing.T) {
		for _, act := range accountActs {
			h := newInstanceAdminHarness(t)
			before := h.accountState()
			for name, invalid := range map[string]struct{ body, field, message string }{
				"no address":    {`{}`, "email", "must be a valid email address"},
				"bad address":   {`{"email":"not-an-address"}`, "email", "must be a valid email address"},
				"named address": {`{"email":"Viewer <alpha-viewer@example.test>"}`, "email", "must be a valid email address"},
				"extra field":   {`{"email":"alpha-viewer@example.test","user_id":"x"}`, "account", "must be valid JSON with only an email field"},
				"second value":  {`{"email":"alpha-viewer@example.test"}{}`, "account", "must be valid JSON with only an email field"},
				"a list":        {`["alpha-viewer@example.test"]`, "account", "must be valid JSON with only an email field"},
			} {
				request := accountRequest(act.path, "")
				request.body = invalid.body
				want := `{"error":"validation_failed","fields":[{"field":"` + invalid.field + `","message":"` + invalid.message + `"}]}` + "\n"
				if response := h.do(h.asCredential("owner", "pat", request)); response.Code != http.StatusUnprocessableEntity || response.Body.String() != want {
					t.Fatalf("%s %s: status=%d body=%q", act.name, name, response.Code, response.Body.String())
				}
			}
			large := accountRequest(act.path, "alpha-viewer@example.test")
			large.body += strings.Repeat(" ", accountRouteBodyLimit+1-len(large.body))
			if response := h.do(h.asCredential("owner", "pat", large)); response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("%s of %d bytes: status=%d", act.name, len(large.body), response.Code)
			}
			h.requireAccountsUnchanged(act.name, before)
			if h.provisioner.statusCalls != 0 {
				t.Fatalf("%s: invalid requests reached the store %d times", act.name, h.provisioner.statusCalls)
			}
			// The reader matches the field name in any case and keeps the last
			// value of a repeated field.
			for _, body := range []string{`{"EMAIL":"alpha-viewer@example.test"}`, `{"email":"nobody@example.test","email":"alpha-viewer@example.test"}`, large.body[:accountRouteBodyLimit]} {
				request := accountRequest(act.path, "")
				request.body = body
				if response := h.do(h.asCredential("owner", "pat", request)); response.Code != http.StatusOK {
					t.Fatalf("%s of an accepted shape: status=%d body=%q", act.name, response.Code, response.Body.String())
				}
			}
		}
	})

	t.Run("Protected", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		for _, marker := range []string{"live", "revoked"} {
			if marker == "revoked" {
				// The administrator stays the administrator after the deployment
				// token itself is revoked.
				ctx := store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(h.owner.ID), Role: core.ActorUser})
				tokens, err := h.st.ListOwnPersonalAccessTokens(ctx, h.owner.ID)
				if err != nil {
					t.Fatal(err)
				}
				revoked := 0
				for _, token := range tokens {
					if token.DeploymentCredential {
						if _, err := h.st.RevokeOwnPersonalAccessToken(ctx, h.owner.ID, token.ID); err != nil {
							t.Fatal(err)
						}
						revoked++
					}
				}
				if revoked != 1 {
					t.Fatalf("revoked %d deployment tokens, want 1", revoked)
				}
			}
			before := h.accountState()
			response := h.do(h.asCredential("owner", "pat", accountRequest(accountActs[0].path, " Owner@Example.test")))
			if response.Code != http.StatusConflict || response.Body.String() != accountProtectedBody || response.Header().Get("X-Conveyor-Error-Code") != "instance_administrator_protected" {
				t.Fatalf("%s marker: status=%d body=%q", marker, response.Code, response.Body.String())
			}
			h.requireAccountsUnchanged(marker+" marker", before)
			// Reactivating the active administrator is an ordinary repeat.
			if response := h.do(h.asCredential("owner", "pat", accountRequest(accountActs[1].path, "owner@example.test"))); response.Code != http.StatusOK || response.Body.String() != accountAnswer("active", 0) {
				t.Fatalf("%s marker, own reactivation: status=%d body=%q", marker, response.Code, response.Body.String())
			}
			h.requireAccountsUnchanged(marker+" marker, own reactivation", before)
			if response := h.do(h.asCredential("owner", "pat", accountRequest(accountActs[0].path, "alpha-viewer@example.test"))); response.Code != http.StatusOK {
				t.Fatalf("%s marker, another account: status=%d", marker, response.Code)
			}
		}
	})

	t.Run("Operators", func(t *testing.T) {
		h := newInstanceAdminHarness(t)
		target := h.users["alpha-operator"]
		granter := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "fixture", OwnerUserID: h.owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
			store.Actor{ID: store.UserActorID(h.owner.ID), Role: core.ActorUser})
		grant := func(email, workspace string, role core.WorkspaceRole) {
			t.Helper()
			if _, err := h.st.GrantWorkspaceRole(granter, email, workspace, role); err != nil {
				t.Fatal(err)
			}
		}
		// The owner has a role in alpha and none in beta. The target operates
		// both, and beta-operator still operates beta.
		grant(h.owner.Email, "alpha", core.WorkspaceRoleViewer)
		grant(target.Email, "beta", core.WorkspaceRoleOperator)
		act := func(path, email, want string) {
			t.Helper()
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			response := h.do(h.asCredential("owner", "pat", accountRequest(path, email)))
			log.Print("the log is watched")
			log.SetOutput(previous)
			if response.Code != http.StatusOK || response.Body.String() != want {
				t.Fatalf("%s %s: status=%d body=%q, want %q", path, email, response.Code, response.Body.String(), want)
			}
			if !strings.Contains(logged.String(), "the log is watched") || strings.Contains(logged.String(), "beta") {
				t.Fatalf("%s %s: the log is not watched or names the hidden workspace", path, email)
			}
		}
		act("/v1/users/deactivate", target.Email, accountAnswer("deactivated", 0, "alpha"))
		act("/v1/users/reactivate", target.Email, accountAnswer("active", 0))
		act("/v1/users/deactivate", "beta-operator@example.test", accountAnswer("deactivated", 0))
		// Both of the target's workspaces now lose their last active operator.
		// The answer names the one the owner is in and only counts the other.
		for range 2 {
			act("/v1/users/deactivate", target.Email, accountAnswer("deactivated", 1, "alpha"))
		}
		act("/v1/users/reactivate", target.Email, accountAnswer("active", 0))
		// An archived workspace is neither named nor counted.
		archiver := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "fixture", OwnerUserID: target.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeUser}),
			store.Actor{ID: store.UserActorID(target.ID), Role: core.ActorUser})
		for _, workspace := range []struct {
			id, name string
			named    []string
		}{{"beta", "Beta", []string{"alpha"}}, {"alpha", "Alpha", nil}} {
			if state, err := h.st.ArchiveWorkspace(archiver, workspace.id, workspace.name); err != nil || !state.Changed {
				t.Fatalf("archive of %s: %+v, %v", workspace.id, state, err)
			}
			act("/v1/users/deactivate", target.Email, accountAnswer("deactivated", 0, workspace.named...))
			act("/v1/users/reactivate", target.Email, accountAnswer("active", 0))
		}
	})
}
