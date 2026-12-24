package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/go-chi/chi/v5/middleware"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func TestAppManifestStateAtomicSessionBindingAndExpiry(t *testing.T) {
	now := time.Now()
	states := manifestStates{now: func() time.Time { return now }}
	value, err := states.issue("alpha", "session-a")
	if err != nil {
		t.Fatal(err)
	}
	if states.consume("beta", "session-a", value) || states.consume("alpha", "session-b", value) {
		t.Fatal("foreign session/workspace consumed state")
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if states.consume("alpha", "session-a", value) {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatal("state was not atomic single use")
	}
	value, err = states.issue("alpha", "session-a")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Minute)
	if states.consume("alpha", "session-a", value) {
		t.Fatal("expired state accepted")
	}
}
func TestWorkspaceGitHubAppHTTPFlow(t *testing.T) {
	st := store.NewVolatileBackend()
	defer st.Close()
	cfg := &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "covered", GitHub: "org/repo"}, {Name: "missing", GitHub: "org/missing"}}}
	if _, err := st.BootstrapWorkspaceConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	memberships := &membershipFixture{workspaces: []core.Workspace{{ID: "alpha", Name: "Alpha"}}, roles: map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}, "maintainer": {"alpha": core.WorkspaceRoleMaintainer}}}
	server := NewServer(st)
	server.Workspaces = memberships
	server.Memberships = memberships
	server.InvitationDelivery.PublicURL = "https://conveyor.example"
	server.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	sessions := &invitationSessionFixture{credential: core.AuthenticatedCredential{ID: "session-1", OwnerUserID: "operator", Kind: core.CredentialUser, Method: core.CredentialMethodSession, Scope: core.CredentialScopeOperator}}
	server.InvitationSessions = sessions
	server.Credentials = staticCredentialVerifier{"operator": {ID: "pat", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}, "maintainer": {ID: "pat2", OwnerUserID: "maintainer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}, "agent": {ID: "agent", OwnerUserID: "operator", Kind: retiredAgentKind, Scope: core.CredentialScopeUser}}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	var conversions int
	// limitRepositories and denyRepositories make the coverage read answer
	// as GitHub does for an exhausted rate limit or a revoked installation.
	var limitRepositories, denyRepositories, failInstallation atomic.Bool
	// installationGrants is what the installation read reports as granted
	// permissions and subscribed events (feature-production-feedback-live
	// FB-4).
	var installationGrants atomic.Value
	installationGrants.Store(`,"permissions":{"metadata":"read","deployments":"read"},"events":["pull_request","deployment_status"]`)
	reset := time.Now().Add(20 * time.Minute).Truncate(time.Second).UTC()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app-manifests/code/conversions":
			conversions++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 41, "slug": "conveyor-alpha", "client_id": "client", "pem": private, "webhook_secret": "conversion-webhook-secret-from-github"})
		case "/app/installations/12":
			if failInstallation.Load() {
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprint(w, `{"message":"installation read failed upstream"}`)
				return
			}
			fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"}`+installationGrants.Load().(string)+`}`)
		case "/app/installations/99":
			fmt.Fprint(w, `{"id":99,"app_id":999,"account":{"login":"stranger"}}`)
		case "/app/installations/12/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "http-installation-private-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)})
		case "/installation/repositories":
			switch {
			case limitRepositories.Load():
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"API rate limit exceeded for installation ID 12."}`)
			case denyRepositories.Load():
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
			default:
				fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
			}
		default:
			w.WriteHeader(401)
		}
	}))
	defer provider.Close()
	server.GitHubApps = github.NewAppClient(provider.Client(), provider.URL)
	call := func(method, path, cookie, bearer string, proof bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "https://conveyor.example/v1/workspaces/alpha/github-app"+path, nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: cookie})
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if proof {
			r.Header.Set("Origin", "https://conveyor.example")
			r.Header.Set("X-Conveyor-CSRF", "1")
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		if strings.Contains(w.Body.String(), private) || strings.Contains(w.Body.String(), "http-installation-private-token") || strings.Contains(w.Body.String(), "conversion-webhook-secret-from-github") {
			t.Fatal("HTTP response contains app secret")
		}
		return w
	}
	for _, route := range []struct{ method, path string }{{"POST", "/manifest"}, {"GET", "/callback?code=code&state=bad"}, {"GET", "/setup?installation_id=12&setup_action=install"}, {"GET", ""}, {"DELETE", ""}} {
		if got := call(route.method, route.path, "", "agent", false); got.Code != 401 {
			t.Fatalf("agent %s %s: %d", route.method, route.path, got.Code)
		}
		if got := call(route.method, route.path, "", "", false); got.Code != 401 {
			t.Fatalf("anonymous %s: %d", route.path, got.Code)
		}
		got := call(route.method, route.path, "", "maintainer", false)
		if route.method == "GET" && route.path == "" {
			if got.Code != 200 {
				t.Fatalf("viewer status: %d", got.Code)
			}
		} else if got.Code != 404 {
			t.Fatalf("maintainer mutation %s: %d", route.path, got.Code)
		}
	}
	if got := call("POST", "/manifest", "session-a", "", false); got.Code != 403 {
		t.Fatal("manifest bypasses CSRF")
	}
	if got := call("POST", "/manifest", "", "operator", false); got.Code != 401 {
		t.Fatal("manifest not session bound")
	}
	for _, publicURL := range []string{"", "conveyor.example", "ftp://conveyor.example", "https://conveyor.example?query=1", "https://conveyor.example/#fragment", "https://%"} {
		t.Run("invalid public URL "+publicURL, func(t *testing.T) {
			server.InvitationDelivery.PublicURL = publicURL
			before := len(server.appStates.values)
			// Exercise URL validation directly: malformed configured origins can
			// otherwise be refused by CSRF middleware before this handler runs.
			r := httptest.NewRequest("POST", "/v1/workspaces/alpha/github-app/manifest", nil)
			r = r.WithContext(withCredentialActor(store.WithWorkspace(r.Context(), "alpha"), sessions.credential))
			r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-a"})
			w := httptest.NewRecorder()
			server.createWorkspaceGitHubAppManifest(w, r)
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "public_url_required") {
				t.Fatalf("invalid public URL: %d %s", w.Code, w.Body.String())
			}
			if len(server.appStates.values) != before || len(w.Result().Cookies()) != 0 {
				t.Fatal("invalid public URL issued state or return cookie")
			}
		})
	}
	server.InvitationDelivery.PublicURL = ""
	if w := call("POST", "/manifest", "session-a", "", true); w.Code != http.StatusServiceUnavailable || len(w.Result().Cookies()) != 0 {
		t.Fatal("missing public URL must refuse through the HTTP router without a return cookie")
	}
	server.InvitationDelivery.PublicURL = "https://conveyor.example"
	manifest := func() string {
		t.Helper()
		w := call("POST", "/manifest", "session-a", "", true)
		if w.Code != 200 {
			t.Fatalf("manifest %d %s", w.Code, w.Body.String())
		}
		var scoped *http.Cookie
		for _, cookie := range w.Result().Cookies() {
			if cookie.Path == "/v1/workspaces/alpha/github-app" {
				scoped = cookie
			}
		}
		if scoped == nil || !scoped.HttpOnly || !scoped.Secure || scoped.SameSite != http.SameSiteLaxMode || scoped.MaxAge != 600 {
			t.Fatal("GitHub return cookie contract")
		}
		var result struct {
			State    string         `json:"state"`
			Manifest map[string]any `json:"manifest"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Manifest["name"] != "Conveyor Alpha" || result.Manifest["public"] != true || result.Manifest["setup_on_update"] != true || result.Manifest["redirect_url"] != "https://conveyor.example/v1/workspaces/alpha/github-app/callback" {
			t.Fatal("manifest contract")
		}
		// Webhook delivery is active at the workspace receiver with the six
		// events and checks read (component-identity-membership). Assert
		// the serialized HTTP response, not the construction map.
		hook, ok := result.Manifest["hook_attributes"].(map[string]any)
		if !ok || hook["active"] != true || hook["url"] != "https://conveyor.example/v1/github/webhook/alpha" {
			t.Fatalf("manifest webhook=%v", result.Manifest["hook_attributes"])
		}
		// The deployment_status event and deployments read are the only
		// additions for deployment reports (feature-production-feedback-live
		// FB-4).
		events, _ := json.Marshal(result.Manifest["default_events"])
		if string(events) != `["pull_request","check_suite","check_run","status","push","issues","deployment_status"]` {
			t.Fatalf("manifest events=%s", events)
		}
		permissions, _ := json.Marshal(result.Manifest["default_permissions"])
		if string(permissions) != `{"checks":"read","contents":"write","deployments":"read","issues":"write","metadata":"read","pull_requests":"write","statuses":"write"}` {
			t.Fatalf("manifest permissions=%s", permissions)
		}
		if result.Manifest["url"] != "https://conveyor.example" || result.Manifest["setup_url"] != "https://conveyor.example/v1/workspaces/alpha/github-app/setup" {
			t.Fatal("manifest homepage/setup URLs")
		}
		if result.State == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("manifest state/cache contract")
		}
		return result.State
	}
	state := manifest()
	callback := "/callback?code=code&state=" + url.QueryEscape(state)
	if got := call("GET", callback, "session-b", "", false); got.Code != 400 {
		t.Fatal("cross-session callback")
	}
	got := call("GET", callback, "session-a", "", false)
	if got.Code != 302 || !strings.HasPrefix(got.Header().Get("Location"), "https://github.com/apps/conveyor-alpha/installations/new?state=") {
		t.Fatalf("callback %d %s", got.Code, got.Body.String())
	}
	installationURL, err := url.Parse(got.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	setupState := installationURL.Query().Get("state")
	if got := call("GET", callback, "session-a", "", false); got.Code != 400 || conversions != 1 {
		t.Fatal("callback replay")
	}
	// The callback stores the webhook secret GitHub's conversion returned
	// (component-identity-membership, The webhook secret).
	if secret, err := st.GetWorkspaceGitHubWebhookSecretForUse(store.WithWorkspace(t.Context(), "alpha"), "alpha"); err != nil || secret != "conversion-webhook-secret-from-github" {
		t.Fatalf("conversion webhook secret not stored: err=%v", err)
	}
	if got := call("GET", "/setup?installation_id=99&setup_action=install&state="+setupState, "session-a", "", false); got.Code != 422 {
		t.Fatal("foreign app installation accepted")
	}
	status, err := st.GetWorkspaceGitHubAppStatus(t.Context(), "alpha")
	if err != nil || status.InstallationID != 0 {
		t.Fatal("failed setup stored installation")
	}
	// A failed installation consumes state; the settings status offers a fresh URL.
	statusResponse := call("GET", "", "session-a", "", false)
	var resume struct {
		URL               string  `json:"installation_url"`
		DeploymentReports *string `json:"deployment_reports"`
	}
	if err := json.Unmarshal(statusResponse.Body.Bytes(), &resume); err != nil {
		t.Fatal(err)
	}
	// With no installation there is nothing to assess, so the field is
	// left out.
	if resume.DeploymentReports != nil {
		t.Fatalf("deployment_reports=%q without an installation, want it left out", *resume.DeploymentReports)
	}
	resumeURL, err := url.Parse(resume.URL)
	if err != nil {
		t.Fatal(err)
	}
	setupState = resumeURL.Query().Get("state")
	got = call("GET", "/setup?installation_id=12&setup_action=install&state="+setupState, "session-a", "", false)
	if got.Code != 302 || got.Header().Get("Location") != "https://conveyor.example/w/alpha/settings" {
		t.Fatalf("setup %d %s", got.Code, got.Body.String())
	}
	got = call("GET", "", "", "maintainer", false)
	if got.Code != 200 || !strings.Contains(got.Body.String(), `"covered":true`) || !strings.Contains(got.Body.String(), `"covered":false`) {
		t.Fatalf("coverage %d %s", got.Code, got.Body.String())
	}
	// deployment_reports states which of deployments read and the
	// deployment_status event the installation lacks. Write access admits
	// reads. A lack is status data, so the read still answers 200 with its
	// coverage (component-production-feedback invariant 12; DEC-149(5)).
	for _, c := range []struct{ grants, want string }{
		{`,"permissions":{"metadata":"read","deployments":"read"},"events":["pull_request","deployment_status"]`, "on"},
		{`,"permissions":{"deployments":"write"},"events":["deployment_status"]`, "on"},
		{`,"permissions":{"metadata":"read"},"events":["pull_request","deployment_status"]`, "missing_permission"},
		{`,"permissions":{"deployments":"read"},"events":["pull_request"]`, "missing_event"},
		{`,"permissions":{"metadata":"read"},"events":["pull_request"]`, "missing_permission_and_event"},
		{``, "missing_permission_and_event"},
	} {
		installationGrants.Store(c.grants)
		got = call("GET", "", "", "maintainer", false)
		var view map[string]any
		if err := json.Unmarshal(got.Body.Bytes(), &view); err != nil || got.Code != 200 || view["deployment_reports"] != c.want || view["repositories"] == nil {
			t.Fatalf("grants %s: %d %s, want deployment_reports %s", c.grants, got.Code, got.Body.String(), c.want)
		}
	}
	// A failed installation read keeps the status read's failure answer and
	// repeats nothing GitHub sent.
	failInstallation.Store(true)
	got = call("GET", "", "", "maintainer", false)
	if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), `"error":"github_app_permission"`) || strings.Contains(got.Body.String(), "upstream") {
		t.Fatalf("failed installation read %d %s", got.Code, got.Body.String())
	}
	failInstallation.Store(false)
	// A rate-limited coverage read answers 503 github_app_rate_limited with
	// GitHub's reset time; a genuine permission failure keeps the 403
	// github_app_permission answer (component-identity-membership).
	limitRepositories.Store(true)
	got = call("GET", "", "", "maintainer", false)
	var limited map[string]string
	if err := json.Unmarshal(got.Body.Bytes(), &limited); err != nil {
		t.Fatalf("rate-limited status %d %s", got.Code, got.Body.String())
	}
	if got.Code != http.StatusServiceUnavailable || limited["error"] != "github_app_rate_limited" || limited["forge_error_category"] != string(github.ForgeRateLimited) ||
		limited["retry_at"] != reset.Format(time.RFC3339) || !strings.Contains(limited["message"], "rate limit") || got.Header().Get("Retry-After") == "" {
		t.Fatalf("rate-limited status %d %v Retry-After=%q", got.Code, limited, got.Header().Get("Retry-After"))
	}
	if strings.Contains(got.Body.String(), "API rate limit exceeded for installation") {
		t.Fatalf("rate-limited status leaked the GitHub response body: %s", got.Body.String())
	}
	limitRepositories.Store(false)
	denyRepositories.Store(true)
	got = call("GET", "", "", "maintainer", false)
	if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), `"error":"github_app_permission"`) || !strings.Contains(got.Body.String(), `"forge_error_category":"forge_permission"`) {
		t.Fatalf("permission status %d %s", got.Code, got.Body.String())
	}
	denyRepositories.Store(false)
	state = manifest()
	got = call("GET", "/callback?code=bad-code&state="+state, "session-a", "", false)
	if got.Code != 422 {
		t.Fatal("conversion failure code")
	}
	after, err := st.GetWorkspaceGitHubAppStatus(t.Context(), "alpha")
	if err != nil || after.InstallationID != 12 {
		t.Fatal("failed conversion changed app")
	}
	if got = call("DELETE", "", "session-a", "", true); got.Code != 204 {
		t.Fatalf("delete: %d", got.Code)
	}
	if got = call("GET", "/setup?installation_id=12&setup_action=install", "session-a", "", false); got.Code != 404 {
		t.Fatal("setup unknown app accepted")
	}
}

func TestAppRequestLoggerOmitsHandshakeQueries(t *testing.T) {
	var logs bytes.Buffer
	original := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(&logs, "", 0), NoColor: true})
	t.Cleanup(func() { middleware.DefaultLogger = original })
	handler := githubAppRequestLogger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("code") != "one-use-conversion-code" || r.URL.Query().Get("state") != "session-bound-state" {
			t.Error("handler lost original handshake")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest("GET", "/v1/workspaces/demo/github-app/callback?code=one-use-conversion-code&state=session-bound-state", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if strings.Contains(logs.String(), "one-use-conversion-code") || strings.Contains(logs.String(), "session-bound-state") {
		t.Fatal("access log persisted handshake credentials")
	}
	if response.Header().Get("Referrer-Policy") != "no-referrer" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("handshake response can leak by caching or referrer")
	}
}
