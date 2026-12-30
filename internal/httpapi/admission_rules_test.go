package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// These tests hold the admission rules that only the router and its guards
// state: which credentials each route takes, which authority it asks, and what
// a refused request may not read.

// admissionClass is the credentials that a group of routes takes. admits names
// them from admissionCredentials. asks holds the authority questions about a
// person, in order, for a route that fa2ddeReached does not name.
type admissionClass struct {
	name, admits string
	asks         []fa2ddeGrant
	routes       string
}

var admissionCredentials = []string{"none", "bad token", "bad session", "token", "session", "oauth", "environment", "forum companion", "interview companion", "companion"}

const (
	admissionAnyone = "none, bad token, bad session, token, session, forum companion, interview companion, companion"
	admissionPerson = "token, session"
)

// admissionClasses names every route that fa2ddeLeftOut holds, and each route
// of fa2ddeReached that does not take exactly a person's token or session. It
// is written by hand: nothing here is read from the router.
var admissionClasses = []admissionClass{
	{name: "open", admits: admissionAnyone, routes: `
		GET /healthz
		GET /v1/version
		GET /
		GET /*
		GET /.well-known/oauth-protected-resource
		GET /.well-known/oauth-protected-resource/mcp
		GET /.well-known/oauth-authorization-server
		ANY /.well-known/*
		ANY /oauth/register
		ANY /oauth/token
		ANY /oauth/revoke
		POST /v1/sign-in/redeem
		POST /v1/sign-in/password
		POST /v1/reply/form
		POST /v1/reply/messages
		POST /v1/github/webhook/{workspace}`},
	{name: "environment key", admits: "environment", routes: `
		POST /v1/feedback/signals
		POST /v1/feedback/reports`},
	{name: "any person", admits: admissionPerson, routes: `
		GET /v1/workspaces
		GET /v1/archived-workspaces
		POST /v1/archived-workspaces/{workspace_id}/restore
		POST /v1/sign-out
		POST /v1/password
		PUT /v1/me
		GET /v1/me/stage-preferences
		PUT /v1/me/stage-preferences
		GET /v1/me/notifications
		PUT /v1/me/notifications
		GET /v1/tokens
		POST /v1/tokens
		DELETE /v1/tokens/{token_id}`},
	{name: "own identity in a named workspace", admits: admissionPerson, asks: []fa2ddeGrant{{Workspace: "alpha", Capability: core.CapabilityViewWorkspace}}, routes: `
		GET /v1/me`},
	{name: "dashboard session", admits: "session", routes: `
		GET /v1/oauth/authorize
		POST /v1/oauth/authorize
		GET /v1/oauth/grants
		DELETE /v1/oauth/grants/{grant_id}`},
	{name: "instance owner", admits: admissionPerson, asks: []fa2ddeGrant{{Workspace: admissionInstance}}, routes: `
		POST /v1/users
		POST /v1/users/deactivate
		POST /v1/users/reactivate
		POST /v1/mail/test
		POST /v1/workspaces`},
	{name: "Companion connection", admits: "forum companion, interview companion, companion", routes: `
		PUT /v1/workspaces/{workspace_id}/companions/self/roster
		GET /v1/workspaces/{workspace_id}/companions/events`},
	{name: "claim holder's token", admits: "token", routes: `
		GET /v1/work-orders/{id}/verification/{operation}
		POST /v1/work-orders/{id}/verification/{operation}
		GET /v1/work-orders/{id}/pull-request-template
		POST /v1/work-orders/{id}/submit-for-review
		POST /v1/work-orders/{id}/verdict
		POST /v1/work-orders/{id}/context-refresh
		POST /v1/work-orders/{id}/usage`},
	{name: "agent connection", admits: "token, oauth, forum companion, interview companion, companion", routes: `
		ANY /mcp`},
	{name: "member or Companion connection", admits: "token, session, forum companion, interview companion, companion", routes: `
		GET /v1/workspaces/{workspace_id}/companions/agents`},
	{name: "member or Forum Companion", admits: "token, session, forum companion", routes: `
		GET /v1/workspaces/{workspace_id}/forum/subforums
		GET /v1/workspaces/{workspace_id}/forum/threads
		GET /v1/workspaces/{workspace_id}/forum/threads/{threadID}
		POST /v1/workspaces/{workspace_id}/forum/threads
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/comments`},
	{name: "member or interview Companion", admits: "token, session, interview companion", routes: `
		POST /v1/workspaces/{workspace_id}/interviews
		GET /v1/workspaces/{workspace_id}/interviews
		GET /v1/workspaces/{workspace_id}/interviews/{id}
		PUT /v1/workspaces/{workspace_id}/interviews/{id}
		GET /v1/workspaces/{workspace_id}/interviews/{id}/documents
		GET /v1/workspaces/{workspace_id}/interviews/{id}/decisions`},
	{name: "member who builds an interview", admits: "token, session", routes: `
		GET /v1/workspaces/{workspace_id}/interviews/{id}/build
		POST /v1/workspaces/{workspace_id}/interviews/{id}/build`},
	{name: "member's token", admits: "token", routes: `
		GET /v1/tasks/{id}/worktree-cleanup
		POST /v1/tasks/{id}/worktree-cleanup`},
}

const admissionInstance = "(instance)"

// admissionMemberships also records the question about the instance owner,
// which the member under test is.
type admissionMemberships struct{ *fa2ddeMemberships }

func (m admissionMemberships) AuthorizeInstanceAdministration(_ context.Context, userID string) (bool, error) {
	allowed := len(m.grants)+1 != m.refuse
	m.grants = append(m.grants, fa2ddeGrant{Owner: userID, Workspace: admissionInstance, Allowed: allowed})
	return allowed, nil
}

// admissionHarness holds one live credential of every class and the walked
// middleware chain of every route.
type admissionHarness struct {
	*oauthHarness
	*fa2ddeRouter
	bearers    map[string]string
	companions map[string]string
}

func newAdmissionHarness(t *testing.T) *admissionHarness {
	t.Helper()
	// Every request writes an access line, which the buffer keeps out of the
	// test output.
	captureOAuthLogs(t)
	h := &admissionHarness{oauthHarness: newOAuthHarness(t), companions: map[string]string{}}
	_, pair := h.grant()
	ctx := store.WithWorkspace(h.ownerCtx, "alpha")
	environment, err := h.st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	requireOKHTTP(t, err)
	key, err := h.st.IssueEnvironmentKey(ctx, environment.ID, "release")
	requireOKHTTP(t, err)
	h.bearers = map[string]string{"bad token": "not-a-token", "token": h.memberPAT, "oauth": pair.AccessToken, "environment": key.Value}
	for name, capability := range map[string]core.Capability{"forum companion": core.CapabilityForumParticipate, "interview companion": core.CapabilityRunInterviews, "companion": core.CapabilityClaimWork} {
		connection, err := h.st.CreateCompanionConnection(ctx, "alpha", store.CompanionConnectionInput{Name: name, OwnerUserID: h.member.ID, Capabilities: []core.Capability{capability}, AllowedStages: []string{"implement"}})
		requireOKHTTP(t, err)
		h.bearers[name], h.companions[name] = connection.BearerToken, connection.ID
	}
	h.fa2ddeRouter = &fa2ddeRouter{chains: map[string]chi.Middlewares{}, memberships: &fa2ddeMemberships{membershipFixture: &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha"}}, roles: map[string]map[string]core.WorkspaceRole{h.member.ID: {"alpha": core.WorkspaceRoleOperator}}}}}
	h.server.Memberships = admissionMemberships{h.memberships}
	requireOKHTTP(t, chi.Walk(h.server.Handler().(chi.Routes), func(method, route string, _ http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		h.chains[method+" "+route] = slices.Clone(middlewares)
		return nil
	}))
	return h
}

// admissionAnswer is what one request met: its answer, how often it reached
// the endpoint, the actor and workspace it had there, and the authority
// questions.
type admissionAnswer struct {
	*httptest.ResponseRecorder
	hits      int
	actor     store.Actor
	workspace string
	asked     []fa2ddeGrant
}

// send puts one credential through the middleware chain of a route to a
// counting endpoint. Question number refuse, counted from 1, is answered no.
func (h *admissionHarness) send(key, credential string, refuse int, edit func(*http.Request)) admissionAnswer {
	method, pattern, _ := strings.Cut(key, " ")
	params := chi.NewRouteContext()
	path := fa2ddeParam.ReplaceAllStringFunc(pattern, func(param string) string {
		name, value := fa2ddeParam.FindStringSubmatch(param)[1], "x"
		if name == "workspace_id" {
			value = "alpha"
		}
		params.URLParams.Add(name, value)
		return value
	})
	request := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, params))
	request.Header.Set("X-Workspace-ID", "alpha")
	session := map[string]string{"session": h.memberSession, "bad session": "not-a-session"}[credential]
	if session != "" {
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
		request.Header.Set("X-Conveyor-CSRF", "1")
		request.Header.Set("Origin", oauthTestIssuer)
	}
	if bearer := h.bearers[credential]; bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if edit != nil {
		edit(request)
	}
	answer := admissionAnswer{ResponseRecorder: httptest.NewRecorder()}
	h.memberships.refuse, h.memberships.grants = refuse, nil
	h.chains[key].HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer.hits++
		answer.actor = store.ActorFromContext(r.Context())
		answer.workspace, _ = store.WorkspaceFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}).ServeHTTP(answer, request)
	answer.asked = h.memberships.grants
	return answer
}

// admissionRoute is the expected admission of one route.
type admissionRoute struct {
	class  *admissionClass
	admits []string
	asks   []fa2ddeGrant
}

// routes joins the classes to the workspace route table. It fails unless they
// and the walked router name the same routes.
func (h *admissionHarness) routes(t *testing.T) map[string]admissionRoute {
	t.Helper()
	// This also fails for a route that the router adds or loses.
	guards := h.fa2ddeGuards(t)
	member := &admissionClass{name: "member", admits: admissionPerson}
	routes := map[string]admissionRoute{}
	for key, sequence := range guards {
		routes[key] = admissionRoute{class: member, asks: fa2ddeGrants(h.member.ID, sequence, 0)}
	}
	for index := range admissionClasses {
		class := &admissionClasses[index]
		for _, line := range strings.FieldsFunc(class.routes, func(char rune) bool { return char == '\n' || char == '\t' }) {
			method, pattern, _ := strings.Cut(line, " ")
			methods := []string{method}
			if method == "ANY" {
				methods = strings.Fields(fa2ddeAllMethods)
			}
			for _, method := range methods {
				key := method + " " + pattern
				route, reached := routes[key]
				if reached && route.class != member || h.chains[key] == nil {
					t.Fatalf("admissionClasses names %s twice, or the router does not mount it", key)
				}
				route.class = class
				for _, ask := range class.asks {
					ask.Owner, ask.Allowed = h.member.ID, true
					route.asks = append(route.asks, ask)
				}
				routes[key] = route
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(h.chains)) {
		route, named := routes[key]
		if !named {
			t.Fatalf("%s is mounted but has no admission class: add it to admissionClasses", key)
		}
		route.admits = strings.Split(route.class.admits, ", ")
		routes[key] = route
	}
	return routes
}

func requireAdmissionHidden(t *testing.T, what string, answer admissionAnswer, asked []fa2ddeGrant) {
	t.Helper()
	if answer.hits != 0 || answer.Code != http.StatusNotFound || answer.Body.String() != canonicalWorkspaceNotFoundBody() || answer.Header().Get(refusalErrorCodeHeader) != workspaceNotFoundCode {
		t.Fatalf("%s: %d %q after %d endpoint hits, want the 404 of an unknown workspace and no hit", what, answer.Code, answer.Body, answer.hits)
	}
	if !reflect.DeepEqual(answer.asked, asked) {
		t.Fatalf("%s: asked %+v, want %+v", what, answer.asked, asked)
	}
}

// TestAdmissionRoutes sends every kind of credential to every mounted route.
// TestFa2ddeReach already refuses each question for a personal access token, so
// here each question is refused for a dashboard session.
func TestAdmissionRoutes(t *testing.T) {
	h := newAdmissionHarness(t)
	routes := h.routes(t)
	person := store.Actor{ID: store.UserActorID(h.member.ID), Role: core.ActorUser}

	t.Run("credentials", func(t *testing.T) {
		for _, key := range slices.Sorted(maps.Keys(routes)) {
			route := routes[key]
			for _, credential := range admissionCredentials {
				answer := h.send(key, credential, 0, nil)
				what := key + " (" + route.class.name + ") with credential " + credential
				var actor store.Actor
				var asked []fa2ddeGrant
				workspace := ""
				if !slices.Contains(route.admits, credential) {
					status := http.StatusUnauthorized
					switch {
					case h.companions[credential] != "" && (route.class.name == "member or Forum Companion" || route.class.name == "member or interview Companion"):
						// A live connection without the route's grant.
						status = http.StatusForbidden
					case credential == "session" && route.class.name == "member's token":
						// The route's own guard runs after the workspace guards
						// that every route of its group shares.
						asked = route.asks[:2]
					}
					if answer.hits != 0 || answer.Code != status || !reflect.DeepEqual(answer.asked, asked) {
						t.Fatalf("%s: %d after %d hits and questions %+v, want %d, no hit and questions %+v", what, answer.Code, answer.hits, answer.asked, status, asked)
					}
					continue
				}
				switch {
				case route.class.name == "open":
				case credential == "token" || credential == "session" || credential == "oauth":
					actor, asked = person, route.asks
					if len(asked) != 0 && asked[0].Workspace == "alpha" {
						workspace = "alpha"
					}
				case h.companions[credential] != "":
					actor = core.CompanionActor(h.companions[credential], h.member.ID, "")
					if route.class.name != "agent connection" {
						workspace = "alpha"
					}
				case credential == "environment":
					actor, workspace = store.SystemActor(), "alpha"
				}
				if answer.hits != 1 || answer.Code != http.StatusNoContent {
					t.Fatalf("%s: %d after %d hits, want one hit", what, answer.Code, answer.hits)
				}
				if !reflect.DeepEqual(answer.asked, asked) {
					t.Fatalf("%s: asked %+v, want %+v", what, answer.asked, asked)
				}
				if answer.actor != actor || answer.workspace != workspace {
					t.Fatalf("%s: acts as %+v in workspace %q, want %+v in %q", what, answer.actor, answer.workspace, actor, workspace)
				}
			}
		}
	})

	t.Run("refused questions", func(t *testing.T) {
		refused := 0
		for _, key := range slices.Sorted(maps.Keys(routes)) {
			route := routes[key]
			if !slices.Contains(route.admits, "session") {
				continue
			}
			for question := 1; question <= len(route.asks); question++ {
				if key == "POST /v1/workspaces" {
					// A person who is not the instance owner may still create one.
					continue
				}
				asked := slices.Clone(route.asks[:question])
				asked[question-1].Allowed = false
				requireAdmissionHidden(t, key+" with a session", h.send(key, "session", question, nil), asked)
				refused++
			}
		}
		if refused == 0 {
			t.Fatal("no question was refused")
		}
	})

	t.Run("workspace creation", func(t *testing.T) {
		const key = "POST /v1/workspaces"
		asked := []fa2ddeGrant{{Owner: h.member.ID, Workspace: admissionInstance}, {Owner: h.member.ID, Workspace: "(deployment)", Capability: core.CapabilityManageWorkspace, Allowed: true}}
		if answer := h.send(key, "session", 1, nil); answer.hits != 1 || !reflect.DeepEqual(answer.asked, asked) {
			t.Fatalf("an operator who does not own the instance: %d after %d hits and questions %+v, want one hit after %+v", answer.Code, answer.hits, answer.asked, asked)
		}
		h.memberships.roles[h.member.ID]["alpha"] = core.WorkspaceRoleMaintainer
		defer func() { h.memberships.roles[h.member.ID]["alpha"] = core.WorkspaceRoleOperator }()
		asked[1].Allowed = false
		requireAdmissionHidden(t, "a person who operates no workspace", h.send(key, "session", 1, nil), asked)
	})

	t.Run("session proof", func(t *testing.T) {
		refused := 0
		for _, key := range slices.Sorted(maps.Keys(routes)) {
			route := routes[key]
			if strings.HasPrefix(key, "GET ") || route.class.name == "open" || !slices.Contains(route.admits, "session") {
				continue
			}
			answer := h.send(key, "session", 0, func(r *http.Request) { r.Header.Del("X-Conveyor-CSRF") })
			if answer.hits != 0 || answer.Code != http.StatusForbidden || len(answer.asked) != 0 {
				t.Fatalf("%s without the session proof: %d after %d hits and questions %+v, want 403 before both", key, answer.Code, answer.hits, answer.asked)
			}
			refused++
		}
		if refused == 0 {
			t.Fatal("no session change was sent")
		}
	})

	t.Run("artifact repair names its workspace", func(t *testing.T) {
		const key = "POST /v1/artifacts/{id}/metadata-repair"
		answer := h.send(key, "token", 0, func(r *http.Request) { r.Header.Del("X-Workspace-ID") })
		if answer.hits != 0 || answer.Code != http.StatusBadRequest {
			t.Fatalf("%s without a named workspace: %d after %d hits, want 400 and no hit", key, answer.Code, answer.hits)
		}
	})
}

// TestAdmissionSessions compares the two ways in for one person on one route
// of each permission: a session that lacks the permission gets the very answer
// that the personal access token gets.
func TestAdmissionSessions(t *testing.T) {
	h := newAdmissionHarness(t)
	guards := h.fa2ddeGuards(t)
	covered := map[core.Capability]bool{}
	for _, key := range []string{
		"GET /v1/tasks",
		"POST /v1/tasks/{id}/review-rounds/{round}/summaries",
		"POST /v1/tasks/{id}/request-changes",
		"POST /v1/requirements",
		"POST /v1/decisions/{id}/confirm",
		"POST /v1/workspaces/{workspace_id}/members",
		"PUT /v1/tasks/{id}/assignee",
		"POST /v1/tasks",
		"PUT /v1/tasks/{id}/hold",
		"POST /v1/tasks/{id}/recover",
		"PUT /v1/workspaces/{workspace_id}/config",
		"POST /v1/reference-documents",
		"POST /v1/workspaces/{workspace_id}/forum/threads",
		"PATCH /v1/workspaces/{workspace_id}/forum/threads/{threadID}",
	} {
		sequence := guards[key]
		if len(sequence) == 0 {
			t.Fatalf("%s is not a workspace route", key)
		}
		covered[sequence[len(sequence)-1]] = true
		// The resolver asks one question before the route's own.
		last := len(sequence) + 1
		asked := fa2ddeGrants(h.member.ID, sequence, last)
		token, session := h.send(key, "token", last, nil), h.send(key, "session", last, nil)
		requireAdmissionHidden(t, key+" with a token", token, asked)
		requireAdmissionHidden(t, key+" with a session", session, asked)
		if !reflect.DeepEqual(session.Header(), token.Header()) {
			t.Fatalf("%s: a refused session gets headers %v, want the token's %v", key, session.Header(), token.Header())
		}
		for _, credential := range []string{"token", "session"} {
			if answer := h.send(key, credential, 0, nil); answer.hits != 1 {
				t.Fatalf("%s with the permission and a %s: %d after %d hits, want one hit", key, credential, answer.Code, answer.hits)
			}
		}
	}
	for capability := range fa2ddeRoles {
		if !covered[capability] {
			t.Fatalf("no route of permission %s was compared", capability)
		}
	}
}

// admissionBackend is the whole store of a server. A test sets Backend to nil
// after setup, so a handler that then calls any store method panics and its
// request answers 500. A refusal without a 500 has therefore read nothing.
type admissionBackend struct{ store.Backend }

// admissionSessions keeps the session check while the store is out, because
// that check is part of the credential check. It counts the password acts and
// notes each password that the store accepted, because the store lists none.
type admissionSessions struct {
	store.InvitationSessionStore
	check        store.InvitationSessionStore
	passwords    map[string]string
	passwordActs int
}

func (s *admissionSessions) VerifyDashboardSession(ctx context.Context, value string) (core.AuthenticatedCredential, error) {
	return s.check.VerifyDashboardSession(ctx, value)
}

func (s *admissionSessions) SetOwnPassword(ctx context.Context, userID, sessionID, current, next string) error {
	s.passwordActs++
	err := s.InvitationSessionStore.SetOwnPassword(ctx, userID, sessionID, current, next)
	if err == nil {
		s.passwords[userID] = next
	}
	return err
}

// admissionStoreHarness is an OAuth harness whose server reads one removable
// store. Only the credential checks go around it.
type admissionStoreHarness struct {
	*oauthHarness
	backend  *admissionBackend
	sessions *admissionSessions
}

func newAdmissionStoreHarness(t *testing.T) *admissionStoreHarness {
	t.Helper()
	captureOAuthLogs(t)
	h := &admissionStoreHarness{oauthHarness: newOAuthHarness(t)}
	h.backend = &admissionBackend{h.st}
	h.sessions = &admissionSessions{InvitationSessionStore: h.backend, check: h.st, passwords: map[string]string{}}
	server := NewServer(h.backend)
	server.Credentials, server.InvitationSessions = h.st, h.sessions
	server.Workspaces, server.ConfigStore = h.st, h.st
	server.InvitationDelivery.PublicURL, server.oauthResolver = oauthTestIssuer, h.server.oauthResolver
	h.oauth = &recordingOAuthStore{OAuthStore: h.backend, expiredClients: map[string]bool{}}
	server.OAuth = h.oauth
	h.server = server
	return h
}

// without sends a request while the server's store is out.
func (h *admissionStoreHarness) without(request oauthRequest) *httptest.ResponseRecorder {
	h.t.Helper()
	h.backend.Backend = nil
	defer func() { h.backend.Backend = h.st }()
	return h.do(request)
}

func admissionJSON(t *testing.T, value any, err error) string {
	t.Helper()
	requireOKHTTP(t, err)
	data, err := json.Marshal(value)
	requireOKHTTP(t, err)
	return string(data)
}

// admissionOwnHarness gives two people the same kinds of own records, each
// with a value that names its owner.
type admissionOwnHarness struct {
	*admissionStoreHarness
	client string
	// Each map holds one value for each person, by user ID. tokens names a
	// token that pats does not use for the member.
	cookies, pats, tokens, grants map[string]string
}

func newAdmissionOwnHarness(t *testing.T) *admissionOwnHarness {
	t.Helper()
	h := &admissionOwnHarness{admissionStoreHarness: newAdmissionStoreHarness(t), tokens: map[string]string{}, grants: map[string]string{}}
	h.client = h.register(oauthTestRedirect)
	h.cookies = map[string]string{h.member.ID: h.memberSession, h.other.ID: h.otherSession}
	h.pats = map[string]string{h.member.ID: h.memberPAT}
	for name, user := range map[string]core.IdentityUser{"member": h.member, "other": h.other} {
		session := h.cookies[user.ID]
		target := h.approve(session, h.client, oauthTestRedirect, name)
		decodeTokenPair(t, h.token(codeExchangeForm(target.Query().Get("code"), h.client, oauthTestRedirect)))
		grants, err := h.st.ListOwnOAuthGrants(t.Context(), user.ID)
		requireOKHTTP(t, err)
		h.grants[user.ID] = grants[0].ID
		token, err := h.st.IssueOwnPersonalAccessToken(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, name+" spare")
		requireOKHTTP(t, err)
		h.tokens[user.ID] = token.ID
		if h.pats[user.ID] == "" {
			h.pats[user.ID] = token.Value
		}
		for path, body := range map[string]string{
			"/v1/me/stage-preferences": admissionStages(name),
			"/v1/me/notifications":     admissionNotifications(map[string]int{"member": 7, "other": 9}[name]),
		} {
			if response := h.do(oauthRequest{method: http.MethodPut, path: path, body: body, session: session, proof: true, header: map[string]string{"If-Match": "0"}}); response.Code != http.StatusOK {
				t.Fatalf("seed %s: %d %s", path, response.Code, response.Body)
			}
		}
	}
	return h
}

func admissionStages(harness string) string {
	return fmt.Sprintf(`{"stages":{"verify":{"harness":%q,"model":"m"}}}`, harness+" harness")
}

func admissionNotifications(hour int) string {
	return fmt.Sprintf(`{"categories":{"approvals":"digest","failures":"immediate","proposals":"off","feedback":"off","completions":"immediate","forum":"off"},"default_task_scope":"all","digest":{"cadence":"daily","utc_hour":%d},"workspace_task_scopes":{}}`, hour)
}

// records reads everything of one person that an own-resource route can touch.
func (h *admissionOwnHarness) records(t *testing.T, userID string) map[string]string {
	t.Helper()
	records := map[string]string{"password": h.sessions.passwords[userID]}
	add := func(name string, value any, err error) { records[name] = admissionJSON(t, value, err) }
	identity, err := h.st.GetCallerIdentity(t.Context(), userID, "")
	add("identity", identity, err)
	// Only the stage preference code may call its store, so these come from the
	// person's own read.
	stages := h.do(oauthRequest{method: http.MethodGet, path: "/v1/me/stage-preferences", bearer: h.pats[userID]})
	if stages.Code != http.StatusOK {
		t.Fatalf("read stage preferences: %d %s", stages.Code, stages.Body)
	}
	records["stage preferences"] = stages.Body.String()
	notifications, err := h.st.GetNotificationPreferences(t.Context(), userID)
	add("notifications", notifications, err)
	tokens, err := h.st.ListOwnPersonalAccessTokens(t.Context(), userID)
	for index := range tokens {
		// A token notes when it last opened a request.
		tokens[index].LastUsedAt = nil
	}
	add("tokens", tokens, err)
	grants, err := h.st.ListOwnOAuthGrants(t.Context(), userID)
	add("grants", grants, err)
	codes := 0
	for _, code := range h.oauth.issued {
		if code.UserID == userID {
			codes++
		}
	}
	add("codes", codes, nil)
	_, err = h.st.VerifyDashboardSession(t.Context(), h.cookies[userID])
	add("session", err == nil, nil)
	return records
}

// admissionOwnRoutes are the routes that act on the credential's owner. token
// is the answer to a personal access token where only a session may act, and
// changes names the one record of the owner that the act changes. A read
// answers with mine and never with theirs.
var admissionOwnRoutes = []struct {
	key, path, body, match string
	ok, token              int
	changes, mine, theirs  string
}{
	{key: "POST /v1/sign-out", ok: http.StatusNoContent, token: http.StatusBadRequest, changes: "session"},
	{key: "POST /v1/password", body: `{"current_password":"","new_password":"correct horse battery"}`, ok: http.StatusNoContent, token: http.StatusBadRequest, changes: "password"},
	{key: "GET /v1/me", ok: http.StatusOK, mine: "member@example.test", theirs: "other@example.test"},
	{key: "PUT /v1/me", body: `{"display_name":"Renamed"}`, ok: http.StatusOK, token: http.StatusBadRequest, changes: "identity"},
	{key: "GET /v1/me/stage-preferences", ok: http.StatusOK, mine: "member harness", theirs: "other harness"},
	{key: "PUT /v1/me/stage-preferences", body: admissionStages("changed"), match: "1", ok: http.StatusOK, changes: "stage preferences"},
	{key: "GET /v1/me/notifications", ok: http.StatusOK, mine: `"utc_hour":7`, theirs: `"utc_hour":9`},
	{key: "PUT /v1/me/notifications", body: admissionNotifications(11), match: "1", ok: http.StatusOK, changes: "notifications"},
	{key: "GET /v1/tokens", ok: http.StatusOK, mine: "member spare", theirs: "other spare"},
	{key: "POST /v1/tokens", body: `{"label":"new"}`, ok: http.StatusCreated, changes: "tokens"},
	{key: "DELETE /v1/tokens/{token_id}", ok: http.StatusNoContent, changes: "tokens"},
	{key: "GET /v1/oauth/authorize", ok: http.StatusOK, token: http.StatusUnauthorized, mine: "member@example.test", theirs: "other@example.test"},
	{key: "POST /v1/oauth/authorize", ok: http.StatusOK, token: http.StatusUnauthorized, changes: "codes"},
	{key: "GET /v1/oauth/grants", ok: http.StatusOK, token: http.StatusUnauthorized, mine: "GRANT", theirs: "OTHER GRANT"},
	{key: "DELETE /v1/oauth/grants/{grant_id}", ok: http.StatusOK, token: http.StatusUnauthorized, changes: "grants"},
}

// TestAdmissionOwn proves for each own-resource route that a missing or bad
// credential stops it before any read, and that each kind of credential it
// takes acts on its owner alone, also when the request names another person.
func TestAdmissionOwn(t *testing.T) {
	named := map[string]bool{}
	for _, route := range admissionOwnRoutes {
		named[route.key] = true
		credentials := []string{"token", "session"}
		if route.token != 0 {
			credentials = credentials[1:]
		}
		for _, credential := range credentials {
			t.Run(route.key+" "+credential, func(t *testing.T) {
				h := newAdmissionOwnHarness(t)
				method, pattern, _ := strings.Cut(route.key, " ")
				path := strings.NewReplacer("{token_id}", h.tokens[h.member.ID], "{grant_id}", h.grants[h.member.ID]).Replace(pattern) + "?user_id=" + h.other.ID
				request := oauthRequest{method: method, path: path, body: route.body, proof: true, header: map[string]string{"If-Match": route.match}}
				switch route.key {
				case "GET /v1/oauth/authorize":
					request.path += "&" + oauthAuthorizeQuery(h.client, oauthTestRedirect, "s")
				case "POST /v1/oauth/authorize":
					// The decision takes no query, so it can name nobody else.
					request.path, request.contentType = pattern, "application/json"
					request.body = oauthDecisionBody("approve", h.client, oauthTestRedirect, "s")
				}
				mine, theirs := h.records(t, h.member.ID), h.records(t, h.other.ID)

				for name, refused := range map[string]struct {
					bearer, session, challenge string
					status                     int
				}{
					"no credential":           {"", "", "Bearer", http.StatusUnauthorized},
					"a bad token":             {"not-a-token", "", "Bearer", http.StatusUnauthorized},
					"a bad session":           {"", "not-a-session", "Bearer", http.StatusUnauthorized},
					"a personal access token": {h.memberPAT, "", map[int]string{http.StatusUnauthorized: "Bearer"}[route.token], route.token},
				} {
					if refused.status == 0 {
						continue
					}
					request.bearer, request.session = refused.bearer, refused.session
					if response := h.without(request); response.Code != refused.status || response.Header().Get("WWW-Authenticate") != refused.challenge {
						t.Fatalf("%s: %d challenge %q %s, want %d with no store read", name, response.Code, response.Header().Get("WWW-Authenticate"), response.Body, refused.status)
					}
				}
				if after := h.records(t, h.member.ID); !maps.Equal(after, mine) {
					t.Fatalf("the refused requests changed the owner's records from %v to %v", mine, after)
				}

				request.bearer, request.session = h.memberPAT, ""
				if credential == "session" {
					request.bearer, request.session = "", h.memberSession
				}
				// The same request with the store out proves that the store is what
				// the refusals above did not read.
				if response := h.without(request); response.Code != http.StatusInternalServerError {
					t.Fatalf("the valid request without a store: %d %s, want 500", response.Code, response.Body)
				}
				response := h.do(request)
				if response.Code != route.ok {
					t.Fatalf("the valid request: %d %s, want %d", response.Code, response.Body, route.ok)
				}
				grant := strings.NewReplacer("OTHER GRANT", h.grants[h.other.ID], "GRANT", h.grants[h.member.ID])
				if route.mine != "" && (!strings.Contains(response.Body.String(), grant.Replace(route.mine)) || strings.Contains(response.Body.String(), grant.Replace(route.theirs))) {
					t.Fatalf("the read answered %s, want %q and not %q", response.Body, grant.Replace(route.mine), grant.Replace(route.theirs))
				}
				if after := h.records(t, h.other.ID); !maps.Equal(after, theirs) {
					t.Fatalf("the request changed the other person's records from %v to %v", theirs, after)
				}
				after := h.records(t, h.member.ID)
				for name := range mine {
					if (after[name] != mine[name]) != (name == route.changes) {
						t.Fatalf("the owner's %s went from %s to %s, and the act changes %q alone", name, mine[name], after[name], route.changes)
					}
				}
			})
		}
	}
	for _, group := range fa2ddeLeftOut {
		if group.reason != "it serves the credential owner's own records" {
			continue
		}
		for _, key := range regexp.MustCompile(`[A-Z]+ /\S+`).FindAllString(group.routes, -1) {
			if !named[key] {
				t.Errorf("%s serves its owner's records but is not tested here", key)
			}
			delete(named, key)
		}
	}
	if len(named) != 0 {
		t.Errorf("these routes are not own-resource routes: %v", named)
	}

	t.Run("another person's token", func(t *testing.T) {
		for _, credential := range []string{"token", "session"} {
			h := newAdmissionOwnHarness(t)
			remove := func(userID, tokenID string) *httptest.ResponseRecorder {
				// Naming the owner in the request gives nobody the owner's rights.
				request := oauthRequest{method: http.MethodDelete, path: "/v1/tokens/" + tokenID + "?user_id=" + h.other.ID, proof: true}
				if credential == "token" {
					request.bearer = h.pats[userID]
				} else {
					request.session = h.cookies[userID]
				}
				return h.do(request)
			}
			theirs := h.records(t, h.other.ID)
			foreign, missing := remove(h.member.ID, h.tokens[h.other.ID]), remove(h.member.ID, "pat_missing")
			if foreign.Code != http.StatusNotFound || missing.Code != http.StatusNotFound || foreign.Body.String() != missing.Body.String() {
				t.Fatalf("with a %s another person's token answers %d %s, want the 404 of a missing one: %d %s", credential, foreign.Code, foreign.Body, missing.Code, missing.Body)
			}
			if after := h.records(t, h.other.ID); !maps.Equal(after, theirs) {
				t.Fatalf("with a %s the refusal changed the other person's records from %v to %v", credential, theirs, after)
			}
			if own := remove(h.other.ID, h.tokens[h.other.ID]); own.Code != http.StatusNoContent {
				t.Fatalf("with a %s its owner revokes the token: %d %s", credential, own.Code, own.Body)
			}
		}
	})
}

// TestAdmissionPassword proves that only the person's own session sets their
// password: the same request with their personal access token changes nothing.
func TestAdmissionPassword(t *testing.T) {
	const password = "correct horse battery"
	h := newAdmissionStoreHarness(t)
	opens := func() bool {
		_, _, err := h.st.SignInWithPassword(t.Context(), h.member.Email, password)
		return err == nil
	}
	request := oauthRequest{method: http.MethodPost, path: "/v1/password", body: `{"current_password":"","new_password":"` + password + `"}`, proof: true}
	request.bearer = h.memberPAT
	if response := h.do(request); response.Code != http.StatusBadRequest || response.Body.String() != "session required\n" || h.sessions.passwordActs != 0 || opens() {
		t.Fatalf("a personal access token: %d %q after %d password acts, want 400 after none and no new password", response.Code, response.Body, h.sessions.passwordActs)
	}
	request.bearer, request.session = "", h.memberSession
	if response := h.do(request); response.Code != http.StatusNoContent || !maps.Equal(h.sessions.passwords, map[string]string{h.member.ID: password}) || !opens() {
		t.Fatalf("the person's session: %d %q after %d password acts, want 204 and the new password", response.Code, response.Body, h.sessions.passwordActs)
	}
}

// admissionPanicStore measures its requests and fails inside a task read.
type admissionPanicStore struct {
	measuredStore
	reads *int
}

func (s admissionPanicStore) GetTask(context.Context, string) (core.Task, error) {
	*s.reads++
	panic("task read failed")
}

// TestAdmissionOrder reads the access line and the timing header of one
// request at a time. The two early refusals come before the timing and after
// the access log, and a panic is recovered inside both.
func TestAdmissionOrder(t *testing.T) {
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	reads := 0
	server := NewServer(admissionPanicStore{measuredStore{Backend: st, capability: allMetrics}, &reads})
	server.Credentials = staticCredentialVerifier{"person-token": {ID: "pat", OwnerUserID: "person", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	handler := server.Handler()
	logs := captureOAuthLogs(t)
	line := regexp.MustCompile(`(?m)^\[[^\]\s]+\] "GET http://example\.com/v1/tasks/t HTTP/1\.1" from \S+ - (\d{3}) `)
	for _, step := range []struct {
		name, bearer string
		status       int
		timed        bool
	}{
		{"an OAuth token outside the agent connection", "cv_oat_unknown_value", http.StatusUnauthorized, false},
		{"an environment key outside its two routes", store.EnvironmentKeyPrefix + "x", http.StatusUnauthorized, false},
		{"a panic in the handler", "person-token", http.StatusInternalServerError, true},
	} {
		written := len(logs.String())
		request := httptest.NewRequest(http.MethodGet, "/v1/tasks/t", nil)
		request.Header.Set("Authorization", "Bearer "+step.bearer)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		// Result holds the headers as they were when the status was written.
		response := recorder.Result()
		if response.StatusCode != step.status || (response.Header.Get("Server-Timing") != "") != step.timed {
			t.Fatalf("%s: %d with timing %q, want %d and timing=%t", step.name, response.StatusCode, response.Header.Get("Server-Timing"), step.status, step.timed)
		}
		if step.status == http.StatusUnauthorized && response.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("%s: challenge %q, want Bearer", step.name, response.Header.Get("WWW-Authenticate"))
		}
		text := logs.String()[written:]
		if lines := line.FindAllStringSubmatch(text, -1); len(lines) != 1 || lines[0][1] != fmt.Sprint(step.status) {
			t.Fatalf("%s: the log holds %q, want one access line with a request ID and status %d", step.name, text, step.status)
		}
	}
	if reads != 1 {
		t.Fatalf("the task was read %d times, want once, by the handler that panics", reads)
	}
}

// TestAdmissionHold proves that the retired hold route still checks the
// credential and the permission before it says that it is gone.
func TestAdmissionHold(t *testing.T) {
	h := newOAuthHarness(t)
	request := oauthRequest{method: http.MethodPut, path: "/v1/tasks/t/hold", body: `{"hold":true}`, proof: true, header: map[string]string{"X-Workspace-ID": "alpha"}}
	if response := h.do(request); response.Code != http.StatusUnauthorized {
		t.Fatalf("no credential: %d %s, want 401", response.Code, response.Body)
	}
	request.session = h.otherSession
	if response := h.do(request); response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
		t.Fatalf("a viewer: %d %s, want the 404 of an unknown workspace", response.Code, response.Body)
	}
	request.session = h.memberSession
	if response := h.do(request); response.Code != http.StatusGone || !strings.Contains(response.Body.String(), taskHoldRetired) {
		t.Fatalf("a person who may operate gates: %d %s, want 410", response.Code, response.Body)
	}
}

// TestAdmissionReplyPaths proves that a reply link opens its two routes only.
// Any other GET under the same path is an unknown API path, with or without
// the link, and never the dashboard page.
func TestAdmissionReplyPaths(t *testing.T) {
	h := newReplyPublicHarness(t, 0, roomy)
	link := replyFormBody(h.link.Value)
	requireReplyStatus(t, "the live link on its form route", h.post("/v1/reply/form", link, "", nil), http.StatusOK)
	if len(h.double.takeCalls()) == 0 {
		t.Fatal("the form route read no link, so an empty read list below proves nothing")
	}
	for _, body := range []string{link, ""} {
		for _, path := range []string{"/v1/reply/other", "/v1/reply/"} {
			response := h.serve(httptest.NewRequest(http.MethodGet, path, strings.NewReader(body)))
			if response.Code != http.StatusNotFound || response.Body.String() != "404 page not found\n" || response.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Fatalf("GET %s (link sent=%t): %d %q %s, want the plain 404", path, body != "", response.Code, response.Header().Get("Content-Type"), response.Body)
			}
		}
	}
	if calls := h.double.takeCalls(); len(calls) != 0 {
		t.Fatalf("a request outside the two routes read %v", calls)
	}
}

// admissionAuthority records every authority question that administration and
// workspace creation ask.
type admissionAuthority struct {
	store.MembershipStore
	asked []string
}

func (a *admissionAuthority) AuthorizeInstanceAdministration(ctx context.Context, userID string) (bool, error) {
	a.asked = append(a.asked, "owner? "+userID)
	return a.MembershipStore.AuthorizeInstanceAdministration(ctx, userID)
}

func (a *admissionAuthority) AuthorizeDeployment(ctx context.Context, userID string, capability core.Capability) (bool, error) {
	a.asked = append(a.asked, string(capability)+"? "+userID)
	return a.MembershipStore.AuthorizeDeployment(ctx, userID, capability)
}

func (a *admissionAuthority) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	a.asked = append(a.asked, string(capability)+"? "+userID+" "+workspaceID)
	return a.MembershipStore.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
}

// TestAdmissionAuthority proves that instance administration and workspace
// creation refuse a missing or bad credential before they ask who may act.
func TestAdmissionAuthority(t *testing.T) {
	h := newInstanceAdminHarness(t)
	authority := &admissionAuthority{MembershipStore: h.server.Memberships}
	h.server.Memberships = authority
	send := func(path, body, bearer, session string) (int, []string) {
		authority.asked = nil
		response := h.do(instanceRequest{method: http.MethodPost, path: path, body: body, bearer: bearer, session: session, headers: sessionProof()})
		return response.Code, authority.asked
	}
	for _, route := range []struct {
		path, body string
		ok         int
	}{
		{"/v1/users", `{"email":"new@example.test","display_name":"New"}`, http.StatusOK},
		{"/v1/users/deactivate", `{"email":"alpha-viewer@example.test"}`, http.StatusOK},
		{"/v1/users/reactivate", `{"email":"alpha-viewer@example.test"}`, http.StatusOK},
		// The server has no mail, which its handler says after admission.
		{"/v1/mail/test", mailTestBody, http.StatusBadRequest},
		{"/v1/workspaces", `{"id":"%s","name":"%s"}`, http.StatusCreated},
	} {
		for name, refused := range map[string][2]string{"no credential": {}, "a bad token": {"not-a-token", ""}, "a bad session": {"", "not-a-session"}} {
			if status, asked := send(route.path, route.body, refused[0], refused[1]); status != http.StatusUnauthorized || len(asked) != 0 {
				t.Fatalf("%s with %s: %d after %v, want 401 before any question", route.path, name, status, asked)
			}
		}
		for name, valid := range map[string][2]string{"token": {h.ownerPAT, ""}, "session": {"", h.session}} {
			body := strings.ReplaceAll(route.body, "%s", "made-by-"+name)
			if status, asked := send(route.path, body, valid[0], valid[1]); status != route.ok || !slices.Equal(asked, []string{"owner? " + h.owner.ID}) {
				t.Fatalf("%s with the owner's %s: %d after %v, want %d after one question", route.path, name, status, asked, route.ok)
			}
		}
	}
	creator := h.users["beta-operator"].ID
	want := []string{"owner? " + creator, string(core.CapabilityManageWorkspace) + "? " + creator}
	if status, asked := send("/v1/workspaces", `{"id":"made-by-operator","name":"Made by operator"}`, h.nonowners["beta-operator"], ""); status != http.StatusCreated || !slices.Equal(asked, want) {
		t.Fatalf("an operator creates a workspace: %d after %v, want 201 after %v", status, asked, want)
	}
}

// TestAdmissionOrigin sends one session change under many addresses. Without a
// public URL the request's own scheme and host count, and with one only it does.
func TestAdmissionOrigin(t *testing.T) {
	const public = "https://public.test:9443"
	h := newOAuthHarness(t)
	for index, step := range []struct {
		public, target, forwarded, origin string
		admitted                          bool
	}{
		{"", "http://app.test:8080", "", "http://app.test:8080", true},
		{"", "http://app.test:8080", "", "http://other.test:8080", false},
		{"", "http://app.test:8080", "", "https://app.test:8080", false},
		{"", "http://app.test:8080", "", "http://app.test:8081", false},
		{"", "https://app.test:8080", "", "https://app.test:8080", true},
		{"", "https://app.test:8080", "", "http://app.test:8080", false},
		{"", "http://app.test:8080", "https", "https://app.test:8080", true},
		{"", "http://app.test:8080", "https", "http://app.test:8080", false},
		{public, "https://app.test:8080", "", public, true},
		{public, "https://app.test:8080", "", "https://app.test:8080", false},
		{public, "https://app.test:8080", "", "http://public.test:9443", false},
		{public, "https://app.test:8080", "", "https://public.test:9444", false},
	} {
		what := fmt.Sprintf("public URL %q, request to %s forwarded as %q, origin %s", step.public, step.target, step.forwarded, step.origin)
		h.server.InvitationDelivery.PublicURL = step.public
		before, err := h.st.GetCallerIdentity(t.Context(), h.member.ID, "")
		requireOKHTTP(t, err)
		name := fmt.Sprintf("Name %d", index)
		header := map[string]string{"X-Conveyor-CSRF": "1", "Origin": step.origin}
		if step.forwarded != "" {
			header["X-Forwarded-Proto"] = step.forwarded
		}
		response := h.do(oauthRequest{method: http.MethodPut, path: step.target + "/v1/me", body: fmt.Sprintf(`{"display_name":%q}`, name), session: h.memberSession, header: header})
		after, err := h.st.GetCallerIdentity(t.Context(), h.member.ID, "")
		requireOKHTTP(t, err)
		status, want := http.StatusForbidden, before.DisplayName
		if step.admitted {
			status, want = http.StatusOK, name
		}
		if response.Code != status || after.DisplayName != want {
			t.Fatalf("%s: %d %s and the saved name %q, want %d and %q", what, response.Code, response.Body, after.DisplayName, status, want)
		}
	}
}

// TestAdmissionWorkspace proves that a request with two different workspaces,
// or with one the person cannot reach, is refused before its task or
// requirement is read.
func TestAdmissionWorkspace(t *testing.T) {
	h := newAdmissionStoreHarness(t)
	h.server.Memberships = h.st
	system := store.WithActor(t.Context(), store.SystemActor())
	_, err := h.st.BootstrapWorkspaceConfig(store.WithWorkspace(system, "beta"), &config.Config{Workspace: "beta"})
	requireOKHTTP(t, err)
	alpha := store.WithWorkspace(system, "alpha")
	requireOKHTTP(t, h.st.CreateTask(alpha, core.Task{ID: "t", Workspace: "alpha", Repo: "app", State: core.TaskQueued, NextStage: core.StageTriage}))
	_, _, err = h.st.CreateRequirement(alpha, core.Requirement{ID: "r", Title: "Rules"}, core.RequirementVersion{Content: boundsRequirement, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bodies are bounded."}}, Origin: core.RequirementOriginOperator})
	requireOKHTTP(t, err)
	for _, path := range []string{"/v1/tasks/t", "/v1/requirements/r"} {
		request := func(query, header string) oauthRequest {
			return oauthRequest{method: http.MethodGet, path: path + "?workspace_id=" + query, bearer: h.memberPAT, header: map[string]string{"X-Workspace-ID": header}}
		}
		if response := h.without(request("alpha", "beta")); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"workspace_conflict"`) {
			t.Fatalf("%s with two workspaces: %d %s, want 400 with no read", path, response.Code, response.Body)
		}
		if response := h.without(request("beta", "beta")); response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("%s in a workspace the person cannot reach: %d %s, want 404 with no read", path, response.Code, response.Body)
		}
		if response := h.without(request("alpha", "alpha")); response.Code != http.StatusInternalServerError {
			t.Fatalf("%s without a store: %d %s, want the 500 that shows its read", path, response.Code, response.Body)
		}
		if response := h.do(request("alpha", "alpha")); response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s, want 200", path, response.Code, response.Body)
		}
	}
}

// TestAdmissionNoWorkspace covers a person who never had a membership and who
// names no workspace.
func TestAdmissionNoWorkspace(t *testing.T) {
	h := newOAuthHarness(t)
	user, err := h.st.ProvisionIdentityUser(h.ownerCtx, "new@example.test", "New Person")
	requireOKHTTP(t, err)
	token, err := h.st.IssueOwnPersonalAccessToken(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "new")
	requireOKHTTP(t, err)
	if response := h.do(oauthRequest{method: http.MethodGet, path: "/v1/tasks", bearer: token.Value}); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"workspace_unavailable"`) {
		t.Fatalf("a person with no membership: %d %s, want 409 workspace_unavailable", response.Code, response.Body)
	}
	if response := h.do(oauthRequest{method: http.MethodGet, path: "/v1/tasks", bearer: h.memberPAT}); response.Code != http.StatusOK {
		t.Fatalf("a person with one membership: %d %s, want 200", response.Code, response.Body)
	}
}
