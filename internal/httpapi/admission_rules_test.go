package httpapi

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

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

var admissionCredentials = []string{"none", "bad token", "bad session", "token", "session", "oauth", "environment", "forum companion", "companion"}

const (
	admissionAnyone = "none, bad token, bad session, token, session, forum companion, companion"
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
	{name: "Companion connection", admits: "forum companion, companion", routes: `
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
	{name: "agent connection", admits: "token, oauth, forum companion, companion", routes: `
		ANY /mcp`},
	{name: "member or Companion connection", admits: "token, session, forum companion, companion", routes: `
		GET /v1/workspaces/{workspace_id}/companions/agents`},
	{name: "member or Forum Companion", admits: "token, session, forum companion", routes: `
		GET /v1/workspaces/{workspace_id}/forum/subforums
		GET /v1/workspaces/{workspace_id}/forum/threads
		GET /v1/workspaces/{workspace_id}/forum/threads/{threadID}
		POST /v1/workspaces/{workspace_id}/forum/threads
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/comments`},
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
	for name, capability := range map[string]core.Capability{"forum companion": core.CapabilityForumParticipate, "companion": core.CapabilityClaimWork} {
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
// the endpoint, the actor it reached it as, and the authority questions.
type admissionAnswer struct {
	*httptest.ResponseRecorder
	hits  int
	actor store.Actor
	asked []fa2ddeGrant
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
				if !slices.Contains(route.admits, credential) {
					status := http.StatusUnauthorized
					switch {
					case credential == "companion" && route.class.name == "member or Forum Companion":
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
				case h.companions[credential] != "":
					actor = core.CompanionActor(h.companions[credential], h.member.ID, "")
				case credential == "environment":
					actor = store.SystemActor()
				}
				if answer.hits != 1 || answer.Code != http.StatusNoContent {
					t.Fatalf("%s: %d after %d hits, want one hit", what, answer.Code, answer.hits)
				}
				if !reflect.DeepEqual(answer.asked, asked) {
					t.Fatalf("%s: asked %+v, want %+v", what, answer.asked, asked)
				}
				if answer.actor != actor {
					t.Fatalf("%s: acts as %+v, want %+v", what, answer.actor, actor)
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
