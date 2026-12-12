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
// (component-companions, Public surfaces).
var companionAdmittedRoutes = []string{
	"GET /v1/workspaces/{workspace_id}/companions/agents",
	"PUT /v1/workspaces/{workspace_id}/companions/self/roster",
	"GET /v1/workspaces/{workspace_id}/companions/events",
}

// companionPublicRoutes answer without any credential, so a Companion token
// adds nothing there: public content, signature-checked receivers, sign-in,
// reply links, and the dashboard.
var companionPublicRoutes = regexp.MustCompile(`^[A-Z]+ (/v1/version|/v1/github/webhook/\{workspace\}|/v1/sign-in/[a-z]+|/v1/reply/[a-z]+|/\.well-known/.*|/oauth/(register|token|revoke)|/|/\*|/assets/\*|/oauth/authorize|/healthz)$`)

// companionRefusalExceptions are guarded routes whose guard refuses a
// Companion token with a code other than 401 before any handler runs.
var companionRefusalExceptions = map[string]bool{}

// TestCompanionCapabilityCeilingAcrossRoutes walks every mounted route with
// an active Companion token whose stored capabilities hold the whole
// ceiling. Only the three Companion routes succeed; every other guarded
// route refuses the token before any handler acts, whatever capability it
// needs (req-companion-connections AC-2.2; req-security-boundaries AC-1.7;
// component-companions invariant 1).
func TestCompanionCapabilityCeilingAcrossRoutes(t *testing.T) {
	h := newCompanionHarness(t)
	_, token := h.create(`{"name":"Ceiling","capabilities":["forum_participate","claim_work","request_changes"],"allowed_stages":["plan","implement","verify","review","risk"]}`)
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
		if slices.Contains(companionAdmittedRoutes, route) || companionPublicRoutes.MatchString(route) || method == http.MethodOptions || method == http.MethodConnect || method == http.MethodTrace {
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
