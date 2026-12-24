package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type membershipFixture struct {
	workspaces      []core.Workspace
	roles           map[string]map[string]core.WorkspaceRole
	capabilityCalls []core.Capability
	grantErr        error
	revokeErr       error
	invitationErr   error
	revokedEmails   []string
	authorizeErrs   map[core.Capability]error
	invitations     []core.WorkspaceInvitation
	invitationList  []string
	invitationsErr  error
	// instanceAdmins names the deployment marker owners; instanceAdminErr
	// fails the instance-administration authority (DEC-75).
	instanceAdmins   map[string]bool
	instanceAdminErr error
	instanceCalls    int
	// members and membersErr answer ListWorkspaceMembers.
	members    []core.WorkspaceMembership
	membersErr error
}

type identityProvisioningFixture struct {
	store.Store
	calls        int
	provisionErr error
}

type recordingInvitationSessionFixture struct {
	invitationSessionFixture
	issueEmails []string
}

func (f *recordingInvitationSessionFixture) IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose store.SignInLinkPurpose) (core.IssuedSignInLink, error) {
	f.issueEmails = append(f.issueEmails, email)
	return f.invitationSessionFixture.IssueInvitationSignInLink(ctx, workspaceID, email, purpose)
}

func (f *identityProvisioningFixture) ProvisionIdentityUser(_ context.Context, email, displayName string) (core.IdentityUser, error) {
	f.calls++
	if f.provisionErr != nil {
		return core.IdentityUser{}, f.provisionErr
	}
	return core.IdentityUser{ID: "usr_provisioned", Email: email, DisplayName: displayName, Status: "active"}, nil
}

func (f *identityProvisioningFixture) DeactivateAccount(context.Context, string) (store.AccountStatusResult, error) {
	f.calls++
	return store.NewAccountStatusResult(store.AccountDeactivated, nil), f.provisionErr
}

func (f *identityProvisioningFixture) ReactivateAccount(context.Context, string) (store.AccountStatusResult, error) {
	f.calls++
	return store.NewAccountStatusResult(store.AccountActive, nil), f.provisionErr
}

func (f *membershipFixture) ListWorkspaces(context.Context) ([]core.Workspace, error) {
	return f.workspaces, nil
}
func (f *membershipFixture) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	for _, item := range f.workspaces {
		if item.ID == id {
			return item, nil
		}
	}
	return core.Workspace{}, store.ErrNotFound
}
func (f *membershipFixture) CreateWorkspace(context.Context, string, string, *config.Config) (core.Workspace, error) {
	return core.Workspace{}, errors.New("not implemented")
}
func (f *membershipFixture) AuthorizeWorkspace(_ context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	f.capabilityCalls = append(f.capabilityCalls, capability)
	if err := f.authorizeErrs[capability]; err != nil {
		return false, err
	}
	return core.RoleAllows(f.roles[userID][workspaceID], capability), nil
}
func (f *membershipFixture) AuthorizeWorkspaceUsers(ctx context.Context, userIDs []string, workspaceID string, capability core.Capability) (map[string]bool, error) {
	out := make(map[string]bool, len(userIDs))
	for _, userID := range userIDs {
		allowed, err := f.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
		if err != nil {
			return nil, err
		}
		out[userID] = allowed
	}
	return out, nil
}
func (f *membershipFixture) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	out := make(map[core.Capability]bool, len(capabilities))
	for _, capability := range capabilities {
		allowed, err := f.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
		if err != nil {
			return nil, err
		}
		out[capability] = allowed
	}
	return out, nil
}
func (f *membershipFixture) AuthorizeDeployment(_ context.Context, userID string, capability core.Capability) (bool, error) {
	f.capabilityCalls = append(f.capabilityCalls, capability)
	if err := f.authorizeErrs[capability]; err != nil {
		return false, err
	}
	for _, role := range f.roles[userID] {
		if role == core.WorkspaceRoleOperator {
			return true, nil
		}
	}
	return false, nil
}
func (f *membershipFixture) AuthorizeInstanceAdministration(_ context.Context, userID string) (bool, error) {
	f.instanceCalls++
	if f.instanceAdminErr != nil {
		return false, f.instanceAdminErr
	}
	return f.instanceAdmins[userID], nil
}
func (f *membershipFixture) ListWorkspacesForUser(_ context.Context, userID string) ([]core.Workspace, error) {
	var result []core.Workspace
	for _, item := range f.workspaces {
		if _, ok := f.roles[userID][item.ID]; ok {
			result = append(result, item)
		}
	}
	return result, nil
}
func (f *membershipFixture) ListWorkspaceMembers(context.Context, string, string) ([]core.WorkspaceMembership, error) {
	return f.members, f.membersErr
}
func (f *membershipFixture) ListWorkspaceInvitations(_ context.Context, workspaceID string) ([]core.WorkspaceInvitation, error) {
	f.invitationList = append(f.invitationList, workspaceID)
	return f.invitations, f.invitationsErr
}
func (f *membershipFixture) GrantWorkspaceRole(context.Context, string, string, core.WorkspaceRole) (core.MembershipGrant, error) {
	return core.MembershipGrant{}, f.grantErr
}
func (f *membershipFixture) RevokeWorkspaceInvitation(_ context.Context, email, _ string) error {
	f.revokedEmails = append(f.revokedEmails, email)
	return f.invitationErr
}
func (f *membershipFixture) RevokeWorkspaceRole(context.Context, string, string) error {
	return f.revokeErr
}

// DEC-75(2), DEC-75(5), DEC-75(6): only the deployment owner's own user
// credential provisions; a nonowner human gets the uniform 404 and execution
// credentials keep the 401 credential-class refusal.
func TestProvisionIdentityUserRequiresHumanDeploymentOperator(t *testing.T) {
	fixture := &identityProvisioningFixture{Store: store.NewMemory()}
	server := NewServer(fixture)
	server.Memberships = &membershipFixture{instanceAdmins: map[string]bool{"operator": true}}
	server.Credentials = staticCredentialVerifier{
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
		"agent-token":    {ID: "agt_operator", OwnerUserID: "operator", Kind: retiredAgentKind, Scope: core.CredentialScopeUser},
		"user-token":     {ID: "pat_user", OwnerUserID: "user", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	call := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/v1/users", strings.NewReader(`{"email":"invited@example.test","display_name":"Invited User"}`))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	for _, token := range []string{"", "agent-token"} {
		if response := call(token); response.Code != http.StatusUnauthorized {
			t.Fatalf("token %q status=%d body=%s", token, response.Code, response.Body.String())
		}
	}
	if response := call("user-token"); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"workspace_not_found"`) || fixture.calls != 0 {
		t.Fatalf("nonowner status=%d body=%s calls=%d", response.Code, response.Body.String(), fixture.calls)
	}
	response := call("operator-token")
	if response.Code != http.StatusOK || response.Body.String() != "{\"accepted\":true}\n" || fixture.calls != 1 {
		t.Fatalf("operator status=%d body=%s calls=%d", response.Code, response.Body.String(), fixture.calls)
	}
}

func TestAgentCredentialCannotReachRepresentativeOperatorRESTRoutes(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Workspace = "demo"
	server.Credentials = staticCredentialVerifier{
		"run-agent": {ID: "agt_run", OwnerUserID: "operator", Kind: retiredAgentKind, Scope: core.CredentialScopeUser},
	}
	handler := server.Handler()
	for _, route := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/requirements/req/versions/1/confirm?workspace_id=demo", ""},
		{http.MethodPost, "/v1/workspaces/demo/members", `{"email":"member@example.test","role":"viewer"}`},
		{http.MethodPost, "/v1/tokens", `{"label":"smuggled"}`},
	} {
		request := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
		request.Header.Set("Authorization", "Bearer run-agent")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status=%d body=%s", route.method, route.path, response.Code, response.Body.String())
		}
	}
}

func TestProvisionIdentityUserClassifiesValidationAndStoreFailures(t *testing.T) {
	fixture := &identityProvisioningFixture{Store: store.NewMemory()}
	server := NewServer(fixture)
	server.Memberships = &membershipFixture{instanceAdmins: map[string]bool{"operator": true}}
	server.Credentials = staticCredentialVerifier{
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	call := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/v1/users", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer operator-token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	for _, test := range []struct {
		body  string
		field string
	}{
		{body: `{`, field: "user"},
		{body: `{"email":"not-an-email","display_name":"User"}`, field: "email"},
		{body: `{"email":"user@example.test","display_name":" "}`, field: "display_name"},
	} {
		response := call(test.body)
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), `"field":"`+test.field+`"`) {
			t.Fatalf("body=%q status=%d response=%q", test.body, response.Code, response.Body.String())
		}
	}
	if fixture.calls != 0 {
		t.Fatalf("invalid requests reached provisioner calls=%d", fixture.calls)
	}

	fixture.provisionErr = errors.New(provisionedAccountDeactivatedError)
	response := call(`{"email":"user@example.test","display_name":"User"}`)
	// A deactivated account is an acknowledged no-op (DEC-75(6)).
	if response.Code != http.StatusOK || response.Body.String() != "{\"accepted\":true}\n" {
		t.Fatalf("deactivated status=%d body=%q", response.Code, response.Body.String())
	}

	rawError := "database connection failed with secret detail"
	fixture.provisionErr = errors.New(rawError)
	response = call(`{"email":"user@example.test","display_name":"User"}`)
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), rawError) || response.Body.String() != "internal server error\n" {
		t.Fatalf("infrastructure status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestRevokeWorkspaceInvitationClassifiesNotFoundAndStoreFailures(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	call := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodDelete, "/v1/workspaces/alpha/invitations/missing@example.test", nil)
		request.Header.Set("Authorization", "Bearer operator-token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	fixture.invitationErr = store.ErrNotFound
	response := call()
	if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
		t.Fatalf("not-found status=%d body=%q", response.Code, response.Body.String())
	}

	rawError := "delete failed with secret detail"
	fixture.invitationErr = errors.New(rawError)
	response = call()
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), rawError) || response.Body.String() != "internal server error\n" {
		t.Fatalf("infrastructure status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestInvitationEmailRoutesDecodeEncodedAndPreserveUnencodedAddresses(t *testing.T) {
	for _, encoded := range []bool{true, false} {
		name := "unencoded"
		emailSegment := "user@example.com"
		if encoded {
			name = "encoded"
			emailSegment = "user%40example.com"
		}
		t.Run(name, func(t *testing.T) {
			memberships := &membershipFixture{
				workspaces:  []core.Workspace{{ID: "alpha"}},
				roles:       map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}},
				invitations: []core.WorkspaceInvitation{{WorkspaceID: "alpha", Email: "user@example.com"}},
			}
			sessions := &recordingInvitationSessionFixture{}
			server := NewServer(store.NewMemory())
			server.Workspaces, server.Memberships = memberships, memberships
			server.InvitationSessions = sessions
			server.Credentials = staticCredentialVerifier{
				"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
			}
			call := func(method, suffix string) *httptest.ResponseRecorder {
				t.Helper()
				request := httptest.NewRequest(method, "/v1/workspaces/alpha/invitations/"+emailSegment+suffix, nil)
				if encoded && request.URL.RawPath == "" {
					t.Fatal("encoded request did not populate URL.RawPath")
				}
				request.Header.Set("Authorization", "Bearer operator-token")
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, request)
				return response
			}

			if response := call(http.MethodPost, "/resend"); response.Code != http.StatusOK {
				t.Fatalf("resend status=%d body=%q", response.Code, response.Body.String())
			}
			if got := sessions.issueEmails; len(got) != 1 || got[0] != "user@example.com" {
				t.Fatalf("resend emails=%v", got)
			}

			if response := call(http.MethodDelete, ""); response.Code != http.StatusNoContent {
				t.Fatalf("revoke status=%d body=%q", response.Code, response.Body.String())
			}
			if got := memberships.revokedEmails; len(got) != 1 || got[0] != "user@example.com" {
				t.Fatalf("revoke emails=%v", got)
			}
		})
	}
}

func TestChiURLParamEmailFallsBackWhenUnescapingFails(t *testing.T) {
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("email", "invalid%escape@example.com")
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeContext))
	if got := chiURLParamEmail(request); got != "invalid%escape@example.com" {
		t.Fatalf("chiURLParamEmail()=%q", got)
	}
}

func TestAuthorizationStoreFailuresDoNotLeakErrorText(t *testing.T) {
	rawError := "authorize failed with secret detail"
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	call := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer operator-token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	assertGeneric := func(site string, response *httptest.ResponseRecorder) {
		t.Helper()
		if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), rawError) || response.Body.String() != "internal server error\n" {
			t.Fatalf("%s status=%d body=%q", site, response.Code, response.Body.String())
		}
	}

	// Instance administration: requireInstanceAdministration's authority.
	fixture.instanceAdminErr = errors.New(rawError)
	for _, path := range []string{"/v1/users", "/v1/users/deactivate", "/v1/users/reactivate"} {
		assertGeneric("instance administration "+path, call(http.MethodPost, path))
	}
	fixture.instanceAdminErr = nil

	// Workspace-scoped mutation authority failures.
	fixture.authorizeErrs = map[core.Capability]error{core.CapabilityManageWorkspace: errors.New(rawError)}

	// Workspace-scoped mutation: requireMutationCapability's AuthorizeWorkspace branch.
	assertGeneric("workspace mutation", call(http.MethodPost, "/v1/lineage/rebuild"))

	// Workspace read gate: requireWorkspaceCapability.
	fixture.authorizeErrs = map[core.Capability]error{core.CapabilityViewWorkspace: errors.New(rawError)}
	assertGeneric("workspace capability", call(http.MethodGet, "/v1/activity"))
}

func TestMembershipScopesWorkspaceListAndNotFoundSurfaces(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha", Name: "Alpha"}, {ID: "beta", Name: "Beta"}},
		roles:      map[string]map[string]core.WorkspaceRole{"usr_1": {"alpha": core.WorkspaceRoleContributor}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"member-token": {ID: "pat_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	handler := server.Handler()

	call := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer member-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	listed := call("/v1/workspaces")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"id":"alpha"`) || strings.Contains(listed.Body.String(), `"id":"beta"`) {
		t.Fatalf("workspace list status=%d body=%s", listed.Code, listed.Body.String())
	}

	for _, route := range []string{"/v1/tasks", "/v1/activity", "/v1/attention/tasks", "/v1/work-orders", "/v1/monitor", "/v1/pending-proposals", "/v1/tasks/task-id/events/stream"} {
		unbound := call(route + "?workspace_id=beta")
		missing := call(route + "?workspace_id=does-not-exist")
		if unbound.Code != http.StatusNotFound || missing.Code != http.StatusNotFound || unbound.Body.String() != missing.Body.String() {
			t.Fatalf("%s unbound=%d/%q missing=%d/%q", route, unbound.Code, unbound.Body.String(), missing.Code, missing.Body.String())
		}
	}
}

// TestMembershipPathHeaderRefusals proves that a workspace the caller holds no
// role in answers exactly like a missing one when the path or the
// X-Workspace-ID header names it (req-accounts-and-membership REQ-4; DEC-258).
// TestMembershipScopesWorkspaceListAndNotFoundSurfaces covers the query.
func TestMembershipPathHeaderRefusals(t *testing.T) {
	credentials := store.NewVolatileBackend()
	t.Cleanup(credentials.Close)
	// issue provisions one person and returns the user ID and a live personal
	// access token of that person.
	issue := func(email string) (string, string) {
		t.Helper()
		user, err := credentials.ProvisionIdentityUser(store.WithActor(t.Context(), store.SystemActor()), email, email)
		if err != nil {
			t.Fatal(err)
		}
		token, err := credentials.IssueOwnPersonalAccessToken(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "path and header refusals")
		if err != nil {
			t.Fatal(err)
		}
		return user.ID, token.Value
	}
	alphaUser, alphaToken := issue("alpha-reader@example.test")
	betaUser, betaToken := issue("beta-reader@example.test")
	if alphaUser == betaUser {
		t.Fatalf("both readers have user ID %q, want two people", alphaUser)
	}
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha", Name: "Alpha"}, {ID: "beta", Name: "Beta"}},
		roles: map[string]map[string]core.WorkspaceRole{
			alphaUser: {"alpha": core.WorkspaceRoleViewer},
			betaUser:  {"beta": core.WorkspaceRoleViewer},
		},
		members: []core.WorkspaceMembership{{UserID: alphaUser, WorkspaceID: "alpha", Role: core.WorkspaceRoleViewer}},
	}
	document := contextualWorkspaceDocument()
	document.Workspace = "alpha"
	server := NewServer(workspaceAwareStore{Store: store.NewMemory(), tasks: map[string][]core.Task{
		"alpha": {{ID: "alpha-task", Workspace: "alpha"}},
		"beta":  {{ID: "beta-task", Workspace: "beta"}},
	}})
	server.Workspaces, server.Memberships, server.Credentials = fixture, fixture, credentials
	server.ConfigStore = &fakeWorkspaceConfigStore{record: config.VersionedDocument{Document: document, Version: 1}}
	handler := server.Handler()

	get := func(token, path, headerWorkspace string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		if headerWorkspace != "" {
			request.Header.Set("X-Workspace-ID", headerWorkspace)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	// read requires 200 and decodes the answer into out.
	read := func(phase, token, path, headerWorkspace string, out any) {
		t.Helper()
		response := get(token, path, headerWorkspace)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status=%d want 200, body=%q", phase, response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: decode body=%q: %v", phase, response.Body.String(), err)
		}
	}
	workspaceIDs := func(items []core.Workspace) []string {
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ID)
		}
		return ids
	}

	// beta exists: its own reader lists it. does-not-exist is in no registry.
	var listed []core.Workspace
	read("setup/list-beta", betaToken, "/v1/workspaces", "", &listed)
	if got := workspaceIDs(listed); !slices.Equal(got, []string{"beta"}) {
		t.Fatalf("setup/list-beta: beta reader: want [beta], got %v", got)
	}
	listed = nil
	read("setup/list-alpha", alphaToken, "/v1/workspaces", "", &listed)
	if got := workspaceIDs(listed); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("setup/list-alpha: alpha reader: want [alpha], got %v", got)
	}
	registry, err := fixture.ListWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := workspaceIDs(registry); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("setup/registry: want [alpha beta], got %v", got)
	}

	// The token works: it reads alpha's own data through both selectors, so no
	// refusal below can come from the credential.
	var record core.Workspace
	read("setup/alpha", alphaToken, "/v1/workspaces/alpha", "", &record)
	if record.ID != "alpha" || record.Name != "Alpha" {
		t.Fatalf("setup/alpha: want alpha/Alpha, got %s/%s", record.ID, record.Name)
	}
	var tasks []core.Task
	read("setup/tasks", alphaToken, "/v1/tasks", "alpha", &tasks)
	if len(tasks) == 0 {
		t.Fatal("setup/tasks: want alpha task, got none")
	}
	if len(tasks) != 1 || tasks[0].ID != "alpha-task" || tasks[0].Workspace != "alpha" {
		t.Fatalf("setup/tasks: want only alpha-task of alpha, got %+v", tasks)
	}

	// Each row names the workspace in the path or in the header, never both.
	rows := []struct {
		name string
		// selector returns the path and the X-Workspace-ID value that name id.
		selector func(id string) (string, string)
	}{
		{"path/record", func(id string) (string, string) { return "/v1/workspaces/" + id, "" }},
		{"path/config", func(id string) (string, string) { return "/v1/workspaces/" + id + "/config", "" }},
		{"path/members", func(id string) (string, string) { return "/v1/workspaces/" + id + "/members", "" }},
		{"header/tasks", func(id string) (string, string) { return "/v1/tasks", id }},
		{"header/activity", func(id string) (string, string) { return "/v1/activity", id }},
		{"header/work-orders", func(id string) (string, string) { return "/v1/work-orders", id }},
	}
	// Every other route serves alpha in the same position, so no refusal below
	// can come from the route. The setup reads cover path/record and
	// header/tasks.
	for _, row := range rows {
		if row.name == "path/record" || row.name == "header/tasks" {
			continue
		}
		path, header := row.selector("alpha")
		if response := get(alphaToken, path, header); response.Code != http.StatusOK {
			t.Fatalf("setup/%s: path=%q X-Workspace-ID=%q: alpha status=%d want 200, body=%q", row.name, path, header, response.Code, response.Body.String())
		}
	}

	const hidden, missing = "beta", "does-not-exist"
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			// refuse requires the canonical refusal for id and returns the
			// answer with its headers, less the ID that differs per request.
			refuse := func(id string) (*httptest.ResponseRecorder, http.Header) {
				t.Helper()
				path, header := row.selector(id)
				response := get(alphaToken, path, header)
				at := "path=" + path + " X-Workspace-ID=" + header + ": " + id
				if response.Code != http.StatusNotFound {
					t.Fatalf("%s status=%d want 404, body=%q", at, response.Code, response.Body.String())
				}
				headers := response.Result().Header.Clone()
				codes := headers.Values("X-Conveyor-Error-Code")
				if len(codes) == 0 {
					t.Fatalf("%s error code absent, want workspace_not_found", at)
				}
				if !slices.Equal(codes, []string{"workspace_not_found"}) {
					t.Fatalf("%s error code=%q, want exactly one workspace_not_found", at, codes)
				}
				if got, want := response.Body.String(), canonicalWorkspaceNotFoundBody(); got != want {
					t.Fatalf("%s body differs from canonical 404: got %q want %q", at, got, want)
				}
				headers.Del("X-Request-Id")
				return response, headers
			}
			hiddenAnswer, hiddenHeaders := refuse(hidden)
			missingAnswer, missingHeaders := refuse(missing)
			if hiddenAnswer.Code != missingAnswer.Code {
				t.Fatalf("status differs: %s=%d %s=%d", hidden, hiddenAnswer.Code, missing, missingAnswer.Code)
			}
			if got, want := hiddenAnswer.Body.String(), missingAnswer.Body.String(); got != want {
				t.Fatalf("body differs: %s=%q %s=%q", hidden, got, missing, want)
			}
			for name, values := range missingHeaders {
				if _, ok := hiddenHeaders[name]; !ok {
					t.Fatalf("headers differ: %s only on missing: %s=%v %s=%v", name, hidden, hiddenHeaders, missing, missingHeaders)
				}
				if !slices.Equal(hiddenHeaders[name], values) {
					t.Fatalf("headers differ: %s: %s=%q %s=%q", name, hidden, hiddenHeaders[name], missing, values)
				}
			}
			for name := range hiddenHeaders {
				if _, ok := missingHeaders[name]; !ok {
					t.Fatalf("headers differ: %s only on hidden: %s=%v %s=%v", name, hidden, hiddenHeaders, missing, missingHeaders)
				}
			}
		})
	}
}

func TestMemoryWorkspaceReadsRequireHumanCredential(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Workspace = "demo"
	server.BearerToken = "operator-token"
	server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
		ID: "session-operator", OwnerUserID: "local-operator", Kind: core.CredentialUser,
		Scope: core.CredentialScopeOperator, Method: core.CredentialMethodSession,
	}}
	handler := server.Handler()

	for _, path := range []string{"/v1/workspaces", "/v1/tasks?workspace_id=demo"} {
		t.Run(path, func(t *testing.T) {
			unauthenticated := httptest.NewRecorder()
			handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, path, nil))
			if unauthenticated.Code != http.StatusUnauthorized || unauthenticated.Header().Get("WWW-Authenticate") != "Bearer" || unauthenticated.Body.String() != "unauthorized\n" {
				t.Fatalf("unauthenticated status=%d headers=%v body=%q", unauthenticated.Code, unauthenticated.Header(), unauthenticated.Body.String())
			}

			bearerRequest := httptest.NewRequest(http.MethodGet, path, nil)
			bearerRequest.Header.Set("Authorization", "Bearer operator-token")
			bearer := httptest.NewRecorder()
			handler.ServeHTTP(bearer, bearerRequest)
			if bearer.Code != http.StatusOK {
				t.Fatalf("bearer status=%d body=%q", bearer.Code, bearer.Body.String())
			}

			sessionRequest := httptest.NewRequest(http.MethodGet, path, nil)
			sessionRequest.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
			session := httptest.NewRecorder()
			handler.ServeHTTP(session, sessionRequest)
			if session.Code != http.StatusOK {
				t.Fatalf("session status=%d body=%q", session.Code, session.Body.String())
			}
		})
	}

	mutation := httptest.NewRequest(http.MethodPost, "/v1/lineage/rebuild?workspace_id=demo", nil)
	mutation.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, mutation)
	if response.Code != http.StatusForbidden || response.Body.String() != "CSRF proof required\n" {
		t.Fatalf("session mutation without CSRF status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestMCPUnboundWorkspaceMatchesMissingWorkspace(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}, {ID: "beta"}},
		roles:      map[string]map[string]core.WorkspaceRole{"usr_1": {"alpha": core.WorkspaceRoleContributor}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request = request.WithContext(withCredentialActor(request.Context(), core.AuthenticatedCredential{ID: "agt_1", OwnerUserID: "usr_1", Kind: retiredAgentKind, Scope: core.CredentialScopeUser}))
	_, unbound := server.callMCPTool(request, "list_work_orders", map[string]any{"workspace_id": "beta"})
	_, missing := server.callMCPTool(request, "list_work_orders", map[string]any{"workspace_id": "does-not-exist"})
	if unbound == nil || missing == nil || unbound.Error() != missing.Error() {
		t.Fatalf("unbound=%v missing=%v", unbound, missing)
	}
}

func TestMutationRoutesNameCapabilitiesExplicitly(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"operator": {"alpha": core.WorkspaceRoleOperator},
		},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}

	request := httptest.NewRequest(http.MethodPut, "/v1/tasks/missing/assignee?workspace_id=alpha", strings.NewReader(`{"assignee_user_id":""}`))
	request.Header.Set("Authorization", "Bearer operator-token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if len(fixture.capabilityCalls) < 2 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilitySetAssignee {
		t.Fatalf("assignee capability calls=%v", fixture.capabilityCalls)
	}
	if got := mcpCapability("set_assignee"); got != core.CapabilitySetAssignee {
		t.Fatalf("MCP assignee capability=%q", got)
	}
	if got := mcpCapability("attach_task_branch"); got != core.CapabilityOperateGates {
		t.Fatalf("MCP attach capability=%q", got)
	}
	if got := mcpCapability("create_task"); got != core.CapabilityCreateTasks {
		t.Fatalf("MCP create_task capability=%q", got)
	}

	fixture.capabilityCalls = nil
	request = httptest.NewRequest(http.MethodPost, "/v1/tasks?workspace_id=alpha", strings.NewReader(`{"body":"capability probe"}`))
	request.Header.Set("Authorization", "Bearer operator-token")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if len(fixture.capabilityCalls) < 2 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityCreateTasks {
		t.Fatalf("task intake capability calls=%v", fixture.capabilityCalls)
	}

	fixture.capabilityCalls = nil
	request = httptest.NewRequest(http.MethodPost, "/v1/tasks/missing/branch?workspace_id=alpha", strings.NewReader(`{"branch":"feature/demo"}`))
	request.Header.Set("Authorization", "Bearer operator-token")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if len(fixture.capabilityCalls) < 2 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityOperateGates {
		t.Fatalf("attach capability calls=%v", fixture.capabilityCalls)
	}

	fixture.capabilityCalls = nil
	request = httptest.NewRequest(http.MethodPost, "/v1/reference-documents/missing/versions?workspace_id=alpha", strings.NewReader("invalid multipart"))
	request.Header.Set("Authorization", "Bearer operator-token")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if len(fixture.capabilityCalls) < 2 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityManageReferenceDocuments {
		t.Fatalf("reference supersession capability calls=%v", fixture.capabilityCalls)
	}
}

func TestWorktreeCleanupRoutesRequireClaimWork(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"user": {"alpha": core.WorkspaceRoleContributor}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"user-token": {ID: "pat_user", OwnerUserID: "user", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	handler := server.Handler()
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/tasks/task/worktree-cleanup"},
		{http.MethodPost, "/v1/tasks/task/worktree-cleanup"},
	} {
		fixture.capabilityCalls = nil
		request := httptest.NewRequest(route.method, route.path+"?workspace_id=alpha", strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer user-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if len(fixture.capabilityCalls) < 2 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityClaimWork {
			t.Fatalf("%s %s capability calls=%v", route.method, route.path, fixture.capabilityCalls)
		}
	}
}

func TestWorktreeCleanupRoutesRejectDashboardSessionsAndAcceptBearerPATs(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"user": {"alpha": core.WorkspaceRoleExecutor}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"user-token": {ID: "pat_user", OwnerUserID: "user", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
		ID: "session_user", OwnerUserID: "user", Kind: core.CredentialUser,
		Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession,
	}}
	handler := server.Handler()
	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/tasks/task/worktree-cleanup"},
		{http.MethodPost, "/v1/tasks/task/worktree-cleanup"},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			sessionRequest := httptest.NewRequest(route.method, route.path+"?workspace_id=alpha", strings.NewReader(`{}`))
			sessionRequest.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
			sessionRequest.Header.Set("X-Conveyor-CSRF", "1")
			sessionRequest.Header.Set("Origin", "http://example.com")
			sessionResponse := httptest.NewRecorder()
			handler.ServeHTTP(sessionResponse, sessionRequest)
			if sessionResponse.Code != http.StatusUnauthorized || sessionResponse.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("session status=%d headers=%v body=%q", sessionResponse.Code, sessionResponse.Header(), sessionResponse.Body.String())
			}

			patRequest := httptest.NewRequest(route.method, route.path+"?workspace_id=alpha", strings.NewReader(`{}`))
			patRequest.Header.Set("Authorization", "Bearer user-token")
			patResponse := httptest.NewRecorder()
			handler.ServeHTTP(patResponse, patRequest)
			if patResponse.Code == http.StatusUnauthorized {
				t.Fatalf("PAT was rejected by %s %s: body=%q", route.method, route.path, patResponse.Body.String())
			}
		})
	}
}

func TestViewerReadsWorkspaceAndAllMutationsUseCapabilityRefusal(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"viewer": {"alpha": core.WorkspaceRoleViewer}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"viewer-token": {ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	handler := server.Handler()
	call := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		fixture.capabilityCalls = nil
		request := httptest.NewRequest(method, path+"?workspace_id=alpha", strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer viewer-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	for _, path := range []string{"/v1/activity", "/v1/attention/tasks", "/v1/tasks", "/v1/work-orders", "/v1/monitor", "/v1/pending-proposals", "/v1/workspace/config", "/v1/artifacts", "/v1/workspaces/alpha/members"} {
		response := call(http.MethodGet, path)
		if response.Code == http.StatusNotFound && response.Body.String() == canonicalWorkspaceNotFoundBody() {
			t.Fatalf("viewer read %s was capability-refused", path)
		}
		// Admission asks only for view_workspace; the next-action projection
		// may then look up the choice capabilities to mark choices allowed.
		for _, capability := range fixture.capabilityCalls {
			if capability != core.CapabilityViewWorkspace && !slices.Contains(nextActionCapabilities, capability) {
				t.Fatalf("viewer read %s requested capability %q (calls=%v)", path, capability, fixture.capabilityCalls)
			}
		}
	}

	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/v1/tasks"},
		{http.MethodPost, "/v1/tasks/task/dependencies"},
		{http.MethodPost, "/v1/tasks/task/branch"},
		{http.MethodPut, "/v1/tasks/task/assignee"},
		{http.MethodPost, "/v1/tasks/task/request-changes"},
		{http.MethodPost, "/v1/requirements"},
		{http.MethodPost, "/v1/system-designs"},
		{http.MethodPost, "/v1/decisions"},
		{http.MethodPost, "/v1/work-orders/order/recover"},
	} {
		response := call(route.method, route.path)
		if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("viewer mutation %s %s status=%d body=%q", route.method, route.path, response.Code, response.Body.String())
		}
	}
}

func TestViewerMCPToolsRefuseNamedCapabilities(t *testing.T) {
	st := store.NewMemory()
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"viewer": {"alpha": core.WorkspaceRoleViewer}},
	}
	server := NewServer(st)
	server.Workspaces, server.Memberships = fixture, fixture
	server.WorkOrders = &workorder.Service{Store: st}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request = request.WithContext(withCredentialActor(request.Context(), core.AuthenticatedCredential{ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}))
	fixture.capabilityCalls = nil
	if _, err := server.callMCPTool(request, "list_work_orders", map[string]any{"workspace_id": "alpha"}); err != nil {
		t.Fatalf("viewer list_work_orders: %v", err)
	}
	if len(fixture.capabilityCalls) == 0 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityViewWorkspace {
		t.Fatalf("viewer list_work_orders calls=%v", fixture.capabilityCalls)
	}
	for _, tool := range []string{"claim_work_order", "set_assignee", "attach_task_branch", "create_task"} {
		fixture.capabilityCalls = nil
		_, err := server.callMCPTool(request, tool, map[string]any{"workspace_id": "alpha"})
		if err == nil {
			t.Fatalf("viewer MCP tool %s was allowed", tool)
		}
		want := mcpCapability(tool)
		if len(fixture.capabilityCalls) == 0 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != want {
			t.Fatalf("viewer MCP tool %s calls=%v want %q", tool, fixture.capabilityCalls, want)
		}
	}
	// The governance tool needs claim_work, so a viewer is refused by the
	// capability check before any claim lookup (req-accounts-and-membership
	// AC-2.2). Live-claim demotion is covered in
	// mcp_governance_authorization_test.go.
	for _, tool := range []string{"request_plan_revision"} {
		fixture.capabilityCalls = nil
		_, err := server.callMCPTool(request, tool, map[string]any{"workspace_id": "alpha", "work_order_id": "missing", "session_id": "missing"})
		if !errors.Is(err, errWorkspaceNotVisible) {
			t.Fatalf("viewer MCP governance tool %s error=%v, want workspace_not_found", tool, err)
		}
		if len(fixture.capabilityCalls) == 0 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityClaimWork {
			t.Fatalf("viewer MCP governance tool %s calls=%v", tool, fixture.capabilityCalls)
		}
	}
}

func TestMCPGovernanceToolsRemainClaimGatedForEveryRole(t *testing.T) {
	roles := []core.WorkspaceRole{
		core.WorkspaceRoleViewer,
		core.WorkspaceRoleExecutor,
		core.WorkspaceRoleContributor,
		core.WorkspaceRoleMaintainer,
		core.WorkspaceRoleOperator,
	}
	for _, role := range roles {
		t.Run(string(role), func(t *testing.T) {
			st := store.NewMemory()
			fixture := &membershipFixture{
				workspaces: []core.Workspace{{ID: "alpha"}},
				roles:      map[string]map[string]core.WorkspaceRole{"user": {"alpha": role}},
			}
			server := NewServer(st)
			server.Workspaces, server.Memberships = fixture, fixture
			server.WorkOrders = &workorder.Service{Store: st}
			request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			request = request.WithContext(withCredentialActor(request.Context(), core.AuthenticatedCredential{ID: "pat", OwnerUserID: "user", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}))
			for _, tool := range []string{"request_plan_revision"} {
				fixture.capabilityCalls = nil
				_, err := server.callMCPTool(request, tool, map[string]any{"workspace_id": "alpha", "work_order_id": "missing", "session_id": "missing"})
				// A viewer lacks claim_work and is refused before the claim
				// lookup; every other role reaches the claim gate
				// (req-accounts-and-membership AC-2.2-AC-2.4).
				if role == core.WorkspaceRoleViewer {
					if !errors.Is(err, errWorkspaceNotVisible) {
						t.Fatalf("%s error=%v, want workspace_not_found", tool, err)
					}
				} else if !errors.Is(err, store.ErrWorkOrderClaimLost) {
					t.Fatalf("%s error=%v, want claim loss", tool, err)
				}
				// Workspace resolution checks membership first; the tool then
				// asks only for claim_work.
				if !slices.Equal(fixture.capabilityCalls, []core.Capability{core.CapabilityViewWorkspace, core.CapabilityClaimWork}) {
					t.Fatalf("%s capability calls=%v", tool, fixture.capabilityCalls)
				}
			}
		})
	}
}

func TestExecutorAndMaintainerRouteBoundaries(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"executor":   {"alpha": core.WorkspaceRoleExecutor},
			"maintainer": {"alpha": core.WorkspaceRoleMaintainer},
			"operator":   {"alpha": core.WorkspaceRoleOperator},
		},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{
		"executor-token":   {ID: "pat_executor", OwnerUserID: "executor", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"maintainer-token": {ID: "pat_maintainer", OwnerUserID: "maintainer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"operator-token":   {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	if response := call(http.MethodPost, "/v1/requirements?workspace_id=alpha", "executor-token", `{}`); response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
		t.Fatalf("executor freestanding proposal status=%d body=%q", response.Code, response.Body.String())
	}
	for _, route := range []struct {
		method, path, body string
		capability         core.Capability
	}{
		// Every confirm_documents route stays operator-only
		// (req-accounts-and-membership AC-2.6).
		{http.MethodPost, "/v1/requirements/req/versions/1/confirm?workspace_id=alpha", "", core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/requirements/req/versions/1/dismiss?workspace_id=alpha", "", core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/requirements/req/archive?workspace_id=alpha", `{invalid`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/requirements/req/restore?workspace_id=alpha", `{invalid`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/system-designs/design/versions/1/confirm?workspace_id=alpha", "", core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/system-designs/design/versions/1/dismiss?workspace_id=alpha", "", core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/system-designs/design/archive?workspace_id=alpha", `{invalid`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/system-designs/design/restore?workspace_id=alpha", `{invalid`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/decisions/DEC-1/confirm?workspace_id=alpha", `{}`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/decisions/DEC-1/dismiss?workspace_id=alpha", `{}`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/decisions/DEC-1/sweep/requirement/req/dismiss?workspace_id=alpha", `{}`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/planning-bundles/bundle/approve?workspace_id=alpha", `{}`, core.CapabilityConfirmDocuments},
		{http.MethodPost, "/v1/planning-bundles/bundle/reject?workspace_id=alpha", `{}`, core.CapabilityConfirmDocuments},
		{http.MethodGet, "/v1/workspaces/alpha/invitations?workspace_id=alpha", "", core.CapabilityManageMembership},
		{http.MethodPost, "/v1/lineage/rebuild?workspace_id=alpha", `{}`, core.CapabilityManageWorkspace},
		{http.MethodPost, "/v1/requirements/req/staleness/signal/acknowledge?workspace_id=alpha", `{}`, core.CapabilityManageWorkspace},
		{http.MethodPost, "/v1/requirements/req/staleness/signal/follow-up?workspace_id=alpha", `{}`, core.CapabilityManageWorkspace},
		{http.MethodPost, "/v1/monitor/observations?workspace_id=alpha", `{}`, core.CapabilityManageWorkspace},
		{http.MethodPost, "/v1/monitor/drift/drift/resolve?workspace_id=alpha", `{}`, core.CapabilityManageWorkspace},
	} {
		fixture.capabilityCalls = nil
		response := call(route.method, route.path, "maintainer-token", route.body)
		if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("maintainer forbidden route %s status=%d body=%q", route.path, response.Code, response.Body.String())
		}
		if len(fixture.capabilityCalls) == 0 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != route.capability {
			t.Fatalf("maintainer forbidden route %s calls=%v want=%q", route.path, fixture.capabilityCalls, route.capability)
		}
		fixture.capabilityCalls = nil
		_ = call(route.method, route.path, "operator-token", route.body)
		if len(fixture.capabilityCalls) == 0 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != route.capability {
			t.Fatalf("operator route %s calls=%v want=%q", route.path, fixture.capabilityCalls, route.capability)
		}
	}
	for _, route := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/tasks?workspace_id=alpha", `{}`},
		{http.MethodPut, "/v1/tasks/task/assignee?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/branch?workspace_id=alpha", `{"branch":"feature/demo"}`},
		{http.MethodPut, "/v1/tasks/task/hold?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/review?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/close?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/merge?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/merge-conflict-fix?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/redispatch?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/verification/deliveries/retry?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/tasks/task/dependencies?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/work-orders/order/recover?workspace_id=alpha", `{}`},
		{http.MethodPost, "/v1/work-orders/order/preempt?workspace_id=alpha", `{}`},
	} {
		response := call(route.method, route.path, "maintainer-token", route.body)
		if response.Code == http.StatusNotFound && response.Body.String() == canonicalWorkspaceNotFoundBody() {
			t.Fatalf("maintainer allowed route %s was capability-refused", route.path)
		}
	}
}

// Reference-document writes name manage_reference_documents: maintainers and
// operators are admitted, while contributor and lower roles receive the
// canonical capability refusal (req-accounts-and-membership AC-2.7).
func TestReferenceDocumentWritesRequireManageReferenceDocuments(t *testing.T) {
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		t.Run(string(role), func(t *testing.T) {
			harness := newReferenceDocumentRoleHarness(t)
			admitted := role == core.WorkspaceRoleMaintainer || role == core.WorkspaceRoleOperator
			token := harness.member(role)
			for _, write := range harness.writes(t) {
				harness.fixture.capabilityCalls = nil
				response := harness.serve(write.request(token))
				calls := harness.fixture.capabilityCalls
				if len(calls) == 0 || calls[len(calls)-1] != core.CapabilityManageReferenceDocuments {
					t.Fatalf("%s %s capability calls=%v", role, write.name, calls)
				}
				refused := response.Code == http.StatusNotFound && response.Body.String() == canonicalWorkspaceNotFoundBody()
				if refused == admitted {
					t.Fatalf("%s %s status=%d body=%q admitted=%v", role, write.name, response.Code, response.Body.String(), admitted)
				}
				if admitted && response.Code != write.wantStatus {
					t.Fatalf("%s %s status=%d body=%q want %d", role, write.name, response.Code, response.Body.String(), write.wantStatus)
				}
			}
			documents, err := harness.store.ListReferenceDocuments(harness.ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			versions, err := harness.store.ListReferenceDocumentVersions(harness.ctx, harness.document.ID)
			if err != nil {
				t.Fatal(err)
			}
			if admitted {
				// Created, superseded, then removed: the seeded document leaves the
				// active set and keeps both versions readable.
				if len(documents) != 1 || documents[0].Name != "Created" || len(versions) != 2 {
					t.Fatalf("%s writes documents=%+v versions=%d", role, documents, len(versions))
				}
				return
			}
			if len(documents) != 1 || documents[0].ID != harness.document.ID || documents[0].CurrentVersion != 1 || len(versions) != 1 {
				t.Fatalf("refused %s writes changed documents=%+v versions=%d", role, documents, len(versions))
			}
		})
	}
}

// Execution credentials stay at user scope and never reach reference writes,
// even when their owner is a workspace operator (req-accounts-and-membership
// AC-3.3).
func TestReferenceDocumentWritesRefuseExecutionCredentials(t *testing.T) {
	harness := newReferenceDocumentRoleHarness(t)
	harness.member(core.WorkspaceRoleOperator)
	harness.credentials["agent-token"] = core.AuthenticatedCredential{ID: "agt_operator", OwnerUserID: "operator", Kind: retiredAgentKind, Scope: core.CredentialScopeUser}
	harness.credentials["run-child-token"] = core.AuthenticatedCredential{ID: "agt_child", OwnerUserID: "operator", Kind: retiredAgentKind, Scope: core.CredentialScopeUser}
	// Worker credentials authenticate only through the worker surface, so the
	// human credential boundary does not recognize them.
	for _, token := range []string{"agent-token", "run-child-token", "worker-token"} {
		for _, write := range harness.writes(t) {
			harness.fixture.capabilityCalls = nil
			if response := harness.serve(write.request(token)); response.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s status=%d body=%q", token, write.name, response.Code, response.Body.String())
			}
			if len(harness.fixture.capabilityCalls) != 0 {
				t.Fatalf("%s %s reached capability checks: %v", token, write.name, harness.fixture.capabilityCalls)
			}
		}
	}
	versions, err := harness.store.ListReferenceDocumentVersions(harness.ctx, harness.document.ID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("execution credentials changed versions=%d err=%v", len(versions), err)
	}
}

func TestDurableWorkspaceAuthorizationWithoutMembershipsFailsClosed(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Workspaces = &fakeWorkspaceControl{items: []core.Workspace{{ID: "alpha"}, {ID: "beta"}}}
	server.BearerToken = "operator-token"
	handler := server.Handler()
	for _, path := range []string{"/v1/workspaces", "/v1/tasks?workspace_id=alpha"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer operator-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("%s status=%d body=%q", path, response.Code, response.Body.String())
		}
	}
	ctx := withCredentialActor(store.WithActor(t.Context(), store.SystemActor()), core.AuthenticatedCredential{ID: "pat", OwnerUserID: "operator", Kind: core.CredentialUser})
	if _, err := server.resolveMCPWorkspace(ctx, "alpha"); !errors.Is(err, errWorkspaceNotVisible) || err.Error() != "Conveyor cannot open this workspace." {
		t.Fatalf("MCP fail-closed error=%v", err)
	}
}

func TestSoleOperatorRevocationIsActionable(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}},
		revokeErr:  store.ErrLastWorkspaceOperator,
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	request := httptest.NewRequest(http.MethodDelete, "/v1/workspaces/alpha/members/operator", nil)
	request.Header.Set("Authorization", "Bearer operator-token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "grant another operator first") {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestSoleOperatorDemotionIsStructuredAndActionable(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}},
		grantErr:   store.ErrLastWorkspaceOperator,
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	request := httptest.NewRequest(http.MethodPost, "/v1/workspaces/alpha/members", strings.NewReader(`{"email":"operator@example.test","role":"viewer"}`))
	request.Header.Set("Authorization", "Bearer operator-token")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"error":"last_workspace_operator"`) ||
		!strings.Contains(response.Body.String(), "cannot demote the sole workspace operator; grant another operator first") {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestPendingInvitationListingIsGatedOnManageMembership(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"operator": {"alpha": core.WorkspaceRoleOperator},
			"member":   {"alpha": core.WorkspaceRoleContributor},
		},
		invitations: []core.WorkspaceInvitation{
			{WorkspaceID: "alpha", Email: "invited@example.test", Role: core.WorkspaceRoleContributor, InvitedBy: "operator", InvitedByDisplayName: "Ops"},
		},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
		"member-token":   {ID: "pat_member", OwnerUserID: "member", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	call := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/workspaces/alpha/invitations", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	fixture.capabilityCalls = nil
	operator := call("operator-token")
	if operator.Code != http.StatusOK || !strings.Contains(operator.Body.String(), "invited@example.test") {
		t.Fatalf("operator listing status=%d body=%q", operator.Code, operator.Body.String())
	}
	if last := fixture.capabilityCalls[len(fixture.capabilityCalls)-1]; last != core.CapabilityManageMembership {
		t.Fatalf("invitation listing capability calls=%v", fixture.capabilityCalls)
	}
	if len(fixture.invitationList) != 1 || fixture.invitationList[0] != "alpha" {
		t.Fatalf("invitation listing workspaces=%v", fixture.invitationList)
	}

	member := call("member-token")
	if member.Code != http.StatusNotFound || member.Body.String() != canonicalWorkspaceNotFoundBody() {
		t.Fatalf("member listing status=%d body=%q", member.Code, member.Body.String())
	}
	if len(fixture.invitationList) != 1 {
		t.Fatalf("member reached the invitation store: %v", fixture.invitationList)
	}
}

func TestPendingInvitationListingEmitsAnArrayAndHidesStoreFailures(t *testing.T) {
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}},
	}
	server := NewServer(store.NewMemory())
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	call := func() *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/workspaces/alpha/invitations", nil)
		request.Header.Set("Authorization", "Bearer operator-token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	empty := call()
	if empty.Code != http.StatusOK || empty.Body.String() != "[]\n" {
		t.Fatalf("empty listing status=%d body=%q", empty.Code, empty.Body.String())
	}

	rawError := "invitation query failed with secret detail"
	fixture.invitationsErr = errors.New(rawError)
	failed := call()
	if failed.Code != http.StatusInternalServerError || strings.Contains(failed.Body.String(), rawError) || failed.Body.String() != "internal server error\n" {
		t.Fatalf("infrastructure status=%d body=%q", failed.Code, failed.Body.String())
	}
}

func canonicalWorkspaceNotFoundBody() string {
	response := httptest.NewRecorder()
	writeWorkspaceNotFound(response)
	return response.Body.String()
}

// TestHumanTaskCreationCapabilityParity proves that moving intake to
// create_tasks leaves human task creation unchanged for every role on REST
// JSON, REST multipart, and MCP, including human gate-off and legacy-level
// inputs and the dashboard session's CSRF and origin proof (DEC-60;
// req-accounts-and-membership AC-2.5).
func TestHumanTaskCreationCapabilityParity(t *testing.T) {
	f := newSessionIntakeFixture(t)
	f.server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
		ID: "session_maintainer", OwnerUserID: intakeOwner(core.WorkspaceRoleMaintainer), Kind: core.CredentialUser,
		Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession,
	}}
	f.handler = f.server.Handler()
	rest := func(token, contentType, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks?workspace_id=alpha", strings.NewReader(body))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		request.Header.Set("Content-Type", contentType)
		if mutate != nil {
			mutate(request)
		}
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		return response
	}
	decode := func(response *httptest.ResponseRecorder) core.Task {
		t.Helper()
		var task core.Task
		if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil {
			t.Fatalf("decode %s: %v", response.Body.String(), err)
		}
		return task
	}
	for _, role := range sessionIntakeRoles {
		allowed := core.RoleAllows(role, core.CapabilityCreateTasks)
		token := humanIntakeToken(role)
		tasks := f.taskCount(t)

		jsonResponse := rest(token, "application/json", `{"body":"human json intake","repo":"api"}`, nil)
		multipart := newMultipartIntakeBody("human-multipart-"+string(role), nil, "padding", 0, "")
		multipartResponse := rest(token, "multipart/form-data; boundary="+intakeBoundary, multipart.prefix+multipart.suffix, nil)
		mcpResult := f.callMCP(t, token, "create_task", intakeArgs("human-mcp-"+string(role), nil))
		if got := f.members.lastCapability(); got != core.CapabilityCreateTasks {
			t.Fatalf("%s authorized capability=%q", role, got)
		}
		if !allowed {
			for name, response := range map[string]*httptest.ResponseRecorder{"json": jsonResponse, "multipart": multipartResponse} {
				if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "workspace_not_found") {
					t.Fatalf("%s %s status=%d body=%s", role, name, response.Code, response.Body.String())
				}
			}
			if !strings.Contains(mcpResult.errText, "workspace_not_found") || f.taskCount(t) != tasks {
				t.Fatalf("%s mcp err=%q tasks=%d", role, mcpResult.errText, f.taskCount(t))
			}
			continue
		}
		if jsonResponse.Code != http.StatusCreated || multipartResponse.Code != http.StatusCreated || mcpResult.errText != "" || f.taskCount(t) != tasks+3 {
			t.Fatalf("%s json=%d %s multipart=%d %s mcp=%q", role, jsonResponse.Code, jsonResponse.Body.String(), multipartResponse.Code, multipartResponse.Body.String(), mcpResult.errText)
		}
		for name, task := range map[string]core.Task{"json": decode(jsonResponse), "multipart": decode(multipartResponse), "mcp": mcpResult.task} {
			events := f.createdEvents(t, task.ID)
			if len(events) != 1 || events[0].ActorID != store.UserActorID(intakeOwner(role)) || events[0].ActorRole != core.ActorUser {
				t.Fatalf("%s %s events=%+v", role, name, events)
			}
			if _, ok, err := store.TaskCreatedProvenance(events[0].Payload); err != nil || ok {
				t.Fatalf("%s %s human creation gained agent provenance", role, name)
			}
		}
	}

	// Human gate-off and legacy-level inputs keep their meaning.
	maintainer := humanIntakeToken(core.WorkspaceRoleMaintainer)
	off := decode(rest(maintainer, "application/json", `{"body":"gates off","repo":"api","spec_approval":false,"merge_approval":false}`, nil))
	if off.SpecApproval || off.MergeApproval {
		t.Fatalf("human gate-off ignored: %+v", off)
	}
	legacy := decode(rest(maintainer, "application/json", `{"body":"legacy","repo":"api","level":"L0"}`, nil))
	if legacy.SpecApproval || legacy.MergeApproval || legacy.Level != core.L0 {
		t.Fatalf("human L0 changed: %+v", legacy)
	}
	if result := f.callMCP(t, maintainer, "create_task", intakeArgs("human-mcp-off", map[string]any{"spec_approval": false, "level": "L1"})); result.errText != "" || result.task.SpecApproval || !result.task.MergeApproval {
		t.Fatalf("human MCP gate-off: err=%q task=%+v", result.errText, result.task)
	}

	// A dashboard session still needs CSRF and origin proof to file a task.
	session := func(request *http.Request) {
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
	}
	if response := rest("", "application/json", `{"body":"session without proof","repo":"api"}`, session); response.Code != http.StatusForbidden {
		t.Fatalf("session without CSRF status=%d body=%s", response.Code, response.Body.String())
	}
	withProof := func(request *http.Request) {
		session(request)
		request.Header.Set("X-Conveyor-CSRF", "1")
		request.Header.Set("Origin", "http://example.com")
	}
	if response := rest("", "application/json", `{"body":"session with proof","repo":"api"}`, withProof); response.Code != http.StatusCreated || f.members.lastCapability() != core.CapabilityCreateTasks {
		t.Fatalf("session with proof status=%d body=%s", response.Code, response.Body.String())
	}
}
