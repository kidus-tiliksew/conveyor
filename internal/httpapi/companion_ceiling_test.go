package httpapi

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// companionAdmittedRoutes are the only routes a Companion token reaches
// (component-companions, Public surfaces): the three Companion routes,
// the five Forum routes, three GETs and two POSTs, that name a Companion
// (component-forum v2, Public surfaces), and the six interview routes.
var companionAdmittedRoutes = []string{
	"GET /v1/workspaces/{workspace_id}/companions/agents",
	"PUT /v1/workspaces/{workspace_id}/companions/self/roster",
	"GET /v1/workspaces/{workspace_id}/companions/events",
	"GET /v1/workspaces/{workspace_id}/forum/subforums",
	"GET /v1/workspaces/{workspace_id}/forum/threads",
	"GET /v1/workspaces/{workspace_id}/forum/threads/{threadID}",
	"POST /v1/workspaces/{workspace_id}/forum/threads",
	"POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/comments",
	"POST /v1/workspaces/{workspace_id}/interviews",
	"GET /v1/workspaces/{workspace_id}/interviews",
	"GET /v1/workspaces/{workspace_id}/interviews/{id}",
	"PUT /v1/workspaces/{workspace_id}/interviews/{id}",
	"GET /v1/workspaces/{workspace_id}/interviews/{id}/documents",
	"GET /v1/workspaces/{workspace_id}/interviews/{id}/decisions",
}

// companionForumRoutes are the Forum routes of companionAdmittedRoutes.
var companionForumRoutes = companionAdmittedRoutes[3:8]

// companionPublicRoutes answer without any credential, so a Companion token
// adds nothing there: public content, signature-checked receivers, sign-in,
// reply links, and the dashboard.
var companionPublicRoutes = regexp.MustCompile(`^[A-Z]+ (/v1/version|/v1/github/webhook/\{workspace\}|/v1/sign-in/[a-z]+|/v1/reply/[a-z]+|/\.well-known/.*|/oauth/(register|token|revoke)|/|/\*|/assets/\*|/oauth/authorize|/healthz)$`)

// companionRefusalExceptions are guarded routes whose guard refuses a
// Companion token with a code other than 401 before any handler runs.
var companionRefusalExceptions = map[string]bool{}

// TestCompanionCapabilityCeilingAcrossRoutes walks every mounted route with
// an active Companion token whose stored capabilities hold the whole
// ceiling. Only the admitted routes succeed; every other guarded
// route refuses the token before any handler acts, whatever capability it
// needs (req-companion-connections AC-2.2; req-security-boundaries AC-1.7;
// component-companions invariant 1).
func TestCompanionCapabilityCeilingAcrossRoutes(t *testing.T) {
	h := newCompanionHarness(t)
	_, token := h.create(`{"name":"Ceiling","capabilities":["forum_participate","claim_work","request_changes","run_interviews"],"allowed_stages":["plan","implement","verify","review","risk"]}`)
	var routes []string
	if err := chi.Walk(h.handler.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, admitted := range companionAdmittedRoutes {
		if !slices.Contains(routes, admitted) {
			t.Fatalf("Companion route %s is not mounted", admitted)
		}
	}
	params := regexp.MustCompile(`\{[^}]+\}`)
	checked := 0
	for _, route := range routes {
		method, pattern, _ := strings.Cut(route, " ")
		// /mcp admits a Companion connection token on every method
		// (component-mcp-protocol v48 invariant 4), so the token reaches it;
		// its tool set is held by the MCP tests (mcp_companion_auth_test.go).
		if slices.Contains(companionAdmittedRoutes, route) || pattern == "/mcp" || companionPublicRoutes.MatchString(route) || method == http.MethodOptions || method == http.MethodConnect || method == http.MethodTrace {
			continue
		}
		path := params.ReplaceAllStringFunc(pattern, func(param string) string {
			if param == "{workspace_id}" {
				return "alpha"
			}
			return "x"
		})
		path = strings.ReplaceAll(path, "*", "x")
		// Every guard refuses the token as an unknown credential, so the
		// answer is 401; a 404 could also mean the handler ran and found
		// no row, so it does not count as a refusal.
		response := h.do(token, method, path, `{}`)
		if response.Code != http.StatusUnauthorized && !companionRefusalExceptions[route] {
			t.Fatalf("a Companion token on %s answered %d: %s", route, response.Code, response.Body)
		}
		checked++
	}
	if checked < 100 {
		t.Fatalf("only %d guarded routes were checked", checked)
	}
	// The connection is unchanged and still live.
	h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
}

// TestCompanionForumRouteCeiling proves that a Companion token reaches
// exactly three Forum GETs and two Forum POSTs of the 17 mounted Forum
// routes: every other mounted Forum route refuses it with 401 before any
// handler runs, so a Companion never moderates, links, graduates a thread
// into a task, reads the member list, moves a read mark, or reads or sets a
// person's thread subscription (component-forum, Public surfaces;
// component-operator-notifications v5, Public surfaces; DEC-165(9)).
func TestCompanionForumRouteCeiling(t *testing.T) {
	h := newCompanionHarness(t)
	_, token := h.create(`{"name":"Forum ceiling","capabilities":["forum_participate","claim_work","request_changes","run_interviews"]}`)
	var forumRoutes []string
	if err := chi.Walk(h.handler.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.Contains(route, "/forum/") {
			forumRoutes = append(forumRoutes, method+" "+route)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	admitted, gets, posts := 0, 0, 0
	for _, route := range forumRoutes {
		method, pattern, _ := strings.Cut(route, " ")
		path := strings.NewReplacer("{workspace_id}", "alpha", "{threadID}", "missing", "{subforumID}", "missing", "{linkID}", "missing").Replace(pattern)
		response := h.do(token, method, path, `{}`)
		if slices.Contains(companionForumRoutes, route) {
			admitted++
			switch method {
			case http.MethodGet:
				gets++
			case http.MethodPost:
				posts++
			}
			if response.Code == http.StatusUnauthorized || response.Code == http.StatusForbidden {
				t.Fatalf("an admitted Forum route %s refused the Companion: %d %s", route, response.Code, response.Body)
			}
			continue
		}
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("a Companion token on %s answered %d: %s", route, response.Code, response.Body)
		}
	}
	if admitted != 5 || gets != 3 || posts != 2 || len(forumRoutes) != 17 {
		t.Fatalf("admitted=%d gets=%d posts=%d of %d Forum routes", admitted, gets, posts, len(forumRoutes))
	}
}
