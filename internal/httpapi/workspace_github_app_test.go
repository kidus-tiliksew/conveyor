package httpapi

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5/middleware"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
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
	// installationGrants is what a mint reports as granted permissions.
	var installationGrants atomic.Value
	installationGrants.Store(map[string]string{"metadata": "read", "deployments": "read"})
	reset := time.Now().Add(20 * time.Minute).Truncate(time.Second).UTC()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app-manifests/code/conversions":
			conversions++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 41, "slug": "conveyor-alpha", "client_id": "client", "pem": private, "webhook_secret": "conversion-webhook-secret-from-github"})
		case "/app-manifests/bad-code/conversions":
			w.WriteHeader(http.StatusUnauthorized)
		case "/app/installations/99/access_tokens":
			// GitHub hides another App's installation.
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Not Found"}`)
		case "/app/installations/12/access_tokens":
			if failInstallation.Load() {
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprint(w, `{"message":"token request failed upstream"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "http-installation-private-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second), "permissions": installationGrants.Load()})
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
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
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
	if secret, _, err := st.GetWorkspaceGitHubWebhookSecretForUse(store.WithWorkspace(t.Context(), "alpha"), "alpha"); err != nil || secret != "conversion-webhook-secret-from-github" {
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
	// deployment_status event the installation lacks. The access comes from the
	// token and the events from GitHub's signed messages. A lack is status data,
	// so the read still answers 200 with its coverage.
	server.GitHubWebhookApplier = &fakeWebhookApplier{}
	for i, c := range []struct {
		permissions map[string]string
		events      string
		want        string
	}{
		{map[string]string{"metadata": "read", "deployments": "read"}, "", "event_unknown"},
		{map[string]string{"metadata": "read", "deployments": "read"}, `["pull_request","deployment_status"]`, "on"},
		{map[string]string{"deployments": "write"}, `["deployment_status"]`, "on"},
		{map[string]string{"metadata": "read"}, `["pull_request","deployment_status"]`, "missing_permission"},
		{map[string]string{"deployments": "read"}, `["pull_request"]`, "missing_event"},
		{map[string]string{"metadata": "read"}, `["pull_request"]`, "missing_permission_and_event"},
	} {
		installationGrants.Store(c.permissions)
		server.GitHubApps.Invalidate("alpha")
		if c.events != "" {
			body := []byte(`{"action":"created","installation":{"id":12,"app_id":41,"account":{"login":"org"},"events":` + c.events + `}}`)
			if got := postWebhook(server, "alpha", signWebhook("conversion-webhook-secret-from-github", body), fmt.Sprintf("flow-%d", i), "installation", body); got.Code != http.StatusAccepted {
				t.Fatalf("installation message %d: %d %s", i, got.Code, got.Body.String())
			}
		}
		got = call("GET", "", "", "maintainer", false)
		var view map[string]any
		if err := json.Unmarshal(got.Body.Bytes(), &view); err != nil || got.Code != 200 || view["deployment_reports"] != c.want || view["repositories"] == nil {
			t.Fatalf("grants %v events %s: %d %s, want deployment_reports %s", c.permissions, c.events, got.Code, got.Body.String(), c.want)
		}
	}
	// A failed token request keeps the status read's failure answer and
	// repeats nothing GitHub sent.
	failInstallation.Store(true)
	server.GitHubApps.Invalidate("alpha")
	got = call("GET", "", "", "maintainer", false)
	if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), `"error":"github_app_permission"`) || strings.Contains(got.Body.String(), "upstream") {
		t.Fatalf("failed token request %d %s", got.Code, got.Body.String())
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

// appProofKey is one App key for every fixture below, because generating one
// for each case only costs time.
var appProofKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

const (
	appProofSecret = "proof-webhook-secret-material-0123456789"
	appProofAppID  = 41
)

// appProofStore records the order of the writes under test and lets a case
// stop or fail one of them at the store's door.
type appProofStore struct {
	store.Backend
	mu    sync.Mutex
	trace []string
	// before runs at the door of the named call, outside the lock.
	before map[string]func(context.Context) error
}

func (s *appProofStore) enter(ctx context.Context, name string) error {
	s.mu.Lock()
	s.trace = append(s.trace, name)
	before := s.before[name]
	s.mu.Unlock()
	if before == nil {
		return nil
	}
	return before(ctx)
}

func (s *appProofStore) at(name string, before func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.before == nil {
		s.before = map[string]func(context.Context) error{}
	}
	s.before[name] = before
}

// take returns the calls since the last take.
func (s *appProofStore) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	trace := s.trace
	s.trace = nil
	return trace
}

func (s *appProofStore) GetWorkspaceGitHubAppStatus(ctx context.Context, id string) (core.WorkspaceGitHubAppStatus, error) {
	if err := s.enter(ctx, "status"); err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	return s.Backend.GetWorkspaceGitHubAppStatus(ctx, id)
}

func (s *appProofStore) GetWorkspaceGitHubAppForUse(ctx context.Context, id string) (core.WorkspaceGitHubAppCredential, error) {
	if err := s.enter(ctx, "credential"); err != nil {
		return core.WorkspaceGitHubAppCredential{}, err
	}
	return s.Backend.GetWorkspaceGitHubAppForUse(ctx, id)
}

func (s *appProofStore) RecordWorkspaceGitHubAppInstallation(ctx context.Context, id string, appID, installationID int64, account string) (core.WorkspaceGitHubAppStatus, error) {
	if err := s.enter(ctx, "setup"); err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	return s.Backend.RecordWorkspaceGitHubAppInstallation(ctx, id, appID, installationID, account)
}

func (s *appProofStore) RecordGitHubWebhookDelivery(ctx context.Context, id, deliveryID, event string, at, verified time.Time) (bool, error) {
	if err := s.enter(ctx, "receipt"); err != nil {
		return false, err
	}
	return s.Backend.RecordGitHubWebhookDelivery(ctx, id, deliveryID, event, at, verified)
}

func (s *appProofStore) RecordGitHubInstallationFacts(ctx context.Context, id string, facts core.GitHubInstallationFacts) error {
	if err := s.enter(ctx, "facts"); err != nil {
		return err
	}
	return s.Backend.RecordGitHubInstallationFacts(ctx, id, facts)
}

func (s *appProofStore) ForgetGitHubWebhookDelivery(ctx context.Context, id, deliveryID string) error {
	if err := s.enter(ctx, "forget"); err != nil {
		return err
	}
	return s.Backend.ForgetGitHubWebhookDelivery(ctx, id, deliveryID)
}

// appProofCall is one GitHub request. The credential is "app" for a JWT the
// App key signed and "installation 12 #1" for the first token minted for
// installation 12, so a trace names no secret.
type appProofCall struct{ request, credential string }

// appProofFixture is a workspace with a connected App in front of a GitHub
// stand-in that records every request.
type appProofFixture struct {
	t       *testing.T
	server  *Server
	store   *appProofStore
	applier *fakeWebhookApplier
	ctx     context.Context

	mu     sync.Mutex
	calls  []appProofCall
	tokens map[string]string
	minted map[string]int
	// permissions is what each mint grants, and repositories lists pages of
	// full names by installation.
	permissions  map[string]string
	repositories map[string][][]string
	// refuse answers a request instead of the stand-in when it returns true.
	refuse func(request, installation string, w http.ResponseWriter) bool
	posted int
}

func newAppProofFixture(t *testing.T) *appProofFixture {
	t.Helper()
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	f := &appProofFixture{t: t, store: &appProofStore{Backend: backend}, applier: &fakeWebhookApplier{},
		ctx:          store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha"),
		tokens:       map[string]string{},
		minted:       map[string]int{},
		permissions:  map[string]string{"metadata": "read", "deployments": "read"},
		repositories: map[string][][]string{"12": {{"Org/Repo"}}, "99": {{"Second-Org/Repo"}}},
	}
	cfg := &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "covered", GitHub: "org/repo"}}}
	if _, err := backend.BootstrapWorkspaceConfig(f.ctx, cfg); err != nil {
		t.Fatal(err)
	}
	backend.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	f.connect(appProofAppID)
	memberships := &membershipFixture{workspaces: []core.Workspace{{ID: "alpha", Name: "Alpha"}}, roles: map[string]map[string]core.WorkspaceRole{"operator": {"alpha": core.WorkspaceRoleOperator}}}
	f.server = NewServer(backend)
	f.server.WorkspaceGitHubApps, f.server.GitHubWebhooks, f.server.GitHubWebhookApplier = f.store, f.store, f.applier
	f.server.Workspaces, f.server.Memberships = memberships, memberships
	f.server.InvitationDelivery.PublicURL = "https://conveyor.example"
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	f.server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{ID: "session-1", OwnerUserID: "operator", Kind: core.CredentialUser, Method: core.CredentialMethodSession, Scope: core.CredentialScopeOperator}}
	provider := httptest.NewServer(http.HandlerFunc(f.serveGitHub))
	t.Cleanup(provider.Close)
	// Go repeats a read on its own when a kept connection breaks. With one
	// connection for each request, a trace holds only Conveyor's requests.
	provider.Client().Transport.(*http.Transport).DisableKeepAlives = true
	f.server.GitHubApps = github.NewAppClient(provider.Client(), provider.URL)
	return f
}

// connect stores the App, which replaces an earlier connection.
func (f *appProofFixture) connect(appID int64) {
	f.t.Helper()
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: appID, AppSlug: "conveyor-alpha", ClientID: "client"}, WebhookSecret: appProofSecret,
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(appProofKey())}))}
	if _, err := f.store.Backend.StoreWorkspaceGitHubApp(f.ctx, "alpha", app); err != nil {
		f.t.Fatal(err)
	}
}

// credential names the credential of a request without repeating it.
func (f *appProofFixture) credential(header string) string {
	token, _ := strings.CutPrefix(header, "Bearer ")
	if name, ok := f.tokens[token]; ok {
		return name
	}
	parts := strings.Split(token, ".")
	if len(parts) == 3 {
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		signature, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err == nil && rsa.VerifyPKCS1v15(&appProofKey().PublicKey, crypto.SHA256, digest[:], signature) == nil {
			return "app"
		}
	}
	return "unknown"
}

func (f *appProofFixture) serveGitHub(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	request, credential := r.Method+" "+r.URL.Path, f.credential(r.Header.Get("Authorization"))
	f.calls = append(f.calls, appProofCall{request, credential})
	installation, mint := strings.CutPrefix(r.URL.Path, "/app/installations/")
	installation, isToken := strings.CutSuffix(installation, "/access_tokens")
	mint = mint && isToken && r.Method == http.MethodPost
	if !mint {
		installation = ""
		if fields := strings.Fields(credential); len(fields) == 3 {
			installation = fields[1]
		}
	}
	if f.refuse != nil && f.refuse(request, installation, w) {
		return
	}
	switch {
	case mint:
		f.minted[installation]++
		name := fmt.Sprintf("installation %s #%d", installation, f.minted[installation])
		token := fmt.Sprintf("proof-private-token-%s-%d", installation, f.minted[installation])
		f.tokens[token] = name
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_at": time.Now().Add(50 * time.Minute).UTC().Truncate(time.Second), "permissions": f.permissions})
	case r.URL.Path == "/installation/repositories":
		type repository struct {
			FullName string `json:"full_name"`
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page = max(page, 1)
		pages := f.repositories[installation]
		repositories := []repository{}
		if page <= len(pages) {
			for _, name := range pages[page-1] {
				repositories = append(repositories, repository{name})
			}
		}
		if page < len(pages) {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/installation/repositories?per_page=100&page=%d>; rel="next"`, r.Host, page+1))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"repositories": repositories})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// takeCalls returns the GitHub requests since the last take.
func (f *appProofFixture) takeCalls() []appProofCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func (f *appProofFixture) requireCalls(label string, want ...appProofCall) {
	f.t.Helper()
	got := f.takeCalls()
	if len(got) == 0 && len(want) != 0 {
		f.t.Fatalf("%s: GitHub received no request", label)
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("%s: GitHub requests=%v, want %v", label, got, want)
	}
}

func mintCall(installation string) appProofCall {
	return appProofCall{"POST /app/installations/" + installation + "/access_tokens", "app"}
}
func listCall(token string) appProofCall {
	return appProofCall{"GET /installation/repositories", token}
}

func (f *appProofFixture) call(path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "https://conveyor.example/v1/workspaces/alpha/github-app"+path, nil)
	r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-a"})
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), "PRIVATE KEY") || strings.Contains(w.Body.String(), "proof-private-token") || strings.Contains(w.Body.String(), appProofSecret) {
		f.t.Error("HTTP response contains an App secret")
	}
	return w
}

// setup makes GitHub's return to the setup address with a fresh state.
func (f *appProofFixture) setup(installation string) *httptest.ResponseRecorder {
	f.t.Helper()
	state, err := f.server.appSetupStates.issue("alpha", "session-a")
	if err != nil {
		f.t.Fatal(err)
	}
	return f.call("/setup?installation_id=" + installation + "&setup_action=install&state=" + url.QueryEscape(state))
}

func (f *appProofFixture) requireSetup(installation string) {
	f.t.Helper()
	if got := f.setup(installation); got.Code != http.StatusFound || got.Header().Get("Location") != "https://conveyor.example/w/alpha/settings" {
		f.t.Fatalf("setup %s: %d %s", installation, got.Code, got.Body.String())
	}
}

// view is the served status. A left out deployment_reports reads as nil.
func (f *appProofFixture) view(label string) map[string]any {
	f.t.Helper()
	got := f.call("")
	var view map[string]any
	if err := json.Unmarshal(got.Body.Bytes(), &view); err != nil || got.Code != http.StatusOK {
		f.t.Fatalf("%s: status read %d %s", label, got.Code, got.Body.String())
	}
	return view
}

func (f *appProofFixture) requireView(label, account string, reports any) {
	f.t.Helper()
	view := f.view(label)
	if view["connected"] != true || view["installation_account"] != account || view["deployment_reports"] != reports {
		f.t.Fatalf("%s: account=%q deployment_reports=%v, want %q %v", label, view["installation_account"], view["deployment_reports"], account, reports)
	}
}

// record is the whole stored App record a reader can see.
func (f *appProofFixture) record() core.WorkspaceGitHubAppStatus {
	f.t.Helper()
	status, err := f.store.Backend.GetWorkspaceGitHubAppStatus(f.ctx, "alpha")
	if err != nil {
		f.t.Fatal(err)
	}
	credential, err := f.store.Backend.GetWorkspaceGitHubAppForUse(f.ctx, "alpha")
	if err != nil || !reflect.DeepEqual(credential.WorkspaceGitHubAppStatus, status) {
		f.t.Fatalf("the two App reads differ: err=%v", err)
	}
	return status
}

func (f *appProofFixture) requireRecord(label string, installation int64, account string, events []string) {
	f.t.Helper()
	got := f.record()
	if got.InstallationID != installation || got.InstallationAccount != account || !reflect.DeepEqual(got.InstallationEvents, events) {
		f.t.Fatalf("%s: installation=%d account=%q events=%#v, want %d %q %#v", label, got.InstallationID, got.InstallationAccount, got.InstallationEvents, installation, account, events)
	}
}

// install records an installation without a request to GitHub.
func (f *appProofFixture) install(installation int64, account string) {
	f.t.Helper()
	if _, err := f.store.Backend.RecordWorkspaceGitHubAppInstallation(f.ctx, "alpha", f.record().AppID, installation, account); err != nil {
		f.t.Fatal(err)
	}
}

// installationMessage is the body of one installation message. An empty login
// leaves the login out, and empty events leave the events out.
func installationMessage(action string, installation, appID int64, login, events string) []byte {
	account := "null"
	if login != "" {
		account = `{"login":"` + login + `","type":"Organization"}`
	}
	if events != "" {
		events = `,"events":` + events
	}
	return fmt.Appendf(nil, `{"action":%q,"installation":{"id":%d,"app_id":%d,"account":%s,"permissions":{"deployments":"write"},"suspended_at":"2026-12-01T00:00:00Z"%s},"repositories":[{"full_name":"stranger/repo"}],"sender":{"login":"stranger"}}`, action, installation, appID, account, events)
}

func (f *appProofFixture) deliver(delivery string, body []byte) *httptest.ResponseRecorder {
	return postWebhook(f.server, "alpha", signWebhook(appProofSecret, body), delivery, "installation", body)
}

func (f *appProofFixture) requireDelivery(delivery string, body []byte, code int, answer string) {
	f.t.Helper()
	if got := f.deliver(delivery, body); got.Code != code || !strings.Contains(got.Body.String(), answer) {
		f.t.Fatalf("delivery %s: %d %s, want %d %s", delivery, got.Code, got.Body.String(), code, answer)
	}
}

// accept delivers a message under an ID of its own.
func (f *appProofFixture) accept(body []byte) {
	f.t.Helper()
	f.posted++
	f.requireDelivery(fmt.Sprintf("accepted-%d", f.posted), body, http.StatusAccepted, "accepted")
}

// TestAppSetupMintProof: setup proves an installation by minting a token for
// it, reads everything else with that token, and records only after both
// succeeded. A failed setup leaves the recorded installation and its cached
// token as they were.
func TestAppSetupMintProof(t *testing.T) {
	t.Run("trace", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.requireSetup("12")
		f.requireCalls("setup", mintCall("12"), listCall("installation 12 #1"))
		if got := f.store.take(); !slices.Equal(got, []string{"credential", "setup"}) {
			t.Fatalf("setup store calls=%v", got)
		}
		f.requireRecord("setup", 12, "org", nil)
	})

	// failed runs one setup of installation 99 that must fail while 12 is
	// installed and its token is cached, then repeats it without the fault.
	failed := func(t *testing.T, code int, answer string, wantCalls []appProofCall, wantStore []string, inject, repair func(*appProofFixture)) {
		t.Helper()
		f := newAppProofFixture(t)
		f.install(12, "org")
		f.accept(installationMessage("created", 12, appProofAppID, "org", `["deployment_status"]`))
		f.requireView("before", "org", "on")
		f.requireCalls("before", mintCall("12"), listCall("installation 12 #1"))
		before := f.record()
		f.store.take()
		inject(f)
		if got := f.setup("99"); got.Code != code || !strings.Contains(got.Body.String(), answer) {
			t.Fatalf("setup: %d %s, want %d %s", got.Code, got.Body.String(), code, answer)
		}
		f.requireCalls("failed setup", wantCalls...)
		if got := f.store.take(); !slices.Equal(got, wantStore) {
			t.Fatalf("failed setup store calls=%v, want %v", got, wantStore)
		}
		if after := f.record(); !reflect.DeepEqual(after, before) {
			t.Fatalf("failed setup changed the record: %+v, want %+v", after, before)
		}
		// The next ordinary read uses the earlier installation's cached token
		// and asks GitHub nothing about the candidate.
		f.requireView("after", "org", "on")
		f.requireCalls("after", listCall("installation 12 #1"))
		if token, err := f.server.GitHubApps.WorkspaceToken(f.ctx, f.store, "alpha"); err != nil || f.tokens[token] != "installation 12 #1" {
			t.Fatalf("workspace token after the failed setup: err=%v", err)
		}
		f.requireCalls("workspace token")
		repair(f)
		f.requireSetup("99")
		f.requireRecord("repeated setup", 99, "second-org", nil)
	}
	noRefusal := func(f *appProofFixture) { f.refuse = nil }
	refuse := func(prefix string, answer func(http.ResponseWriter)) func(*appProofFixture) {
		return func(f *appProofFixture) {
			f.refuse = func(request, installation string, w http.ResponseWriter) bool {
				if installation != "99" || !strings.HasPrefix(request, prefix) {
					return false
				}
				answer(w)
				return true
			}
		}
	}
	answers := []struct {
		name   string
		answer func(http.ResponseWriter)
	}{
		{"suspended", func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }},
		{"foreign", func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }},
		{"limited", func(w http.ResponseWriter) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
		}},
		{"upstream", func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }},
		{"transport", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }},
		{"unreadable", func(w http.ResponseWriter) { _, _ = w.Write([]byte("{")) }},
	}
	for _, c := range answers {
		t.Run("refused/"+c.name, func(t *testing.T) {
			failed(t, http.StatusUnprocessableEntity, "installation_verification_failed",
				[]appProofCall{mintCall("99")}, []string{"credential"}, refuse("POST /app/", c.answer), noRefusal)
		})
		t.Run("listFailure/"+c.name, func(t *testing.T) {
			failed(t, http.StatusUnprocessableEntity, "installation_verification_failed",
				[]appProofCall{mintCall("99"), listCall("installation 99 #1")}, []string{"credential"}, refuse("GET /installation/", c.answer), noRefusal)
		})
	}
	t.Run("conflict", func(t *testing.T) {
		failed(t, http.StatusConflict, "github_app_changed",
			[]appProofCall{mintCall("99"), listCall("installation 99 #1")}, []string{"credential", "setup"},
			func(f *appProofFixture) {
				f.store.at("setup", func(context.Context) error { return store.ErrGitHubAppChanged })
			},
			func(f *appProofFixture) { f.store.at("setup", nil) })
	})
	t.Run("empty", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.repositories["12"] = nil
		f.requireSetup("12")
		f.requireCalls("setup", mintCall("12"), listCall("installation 12 #1"))
		f.requireRecord("setup without a repository", 12, "", nil)
		f.requireView("before any message", "", "event_unknown")
	})
	t.Run("switch", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.install(12, "org")
		f.accept(installationMessage("created", 12, appProofAppID, "org", `["deployment_status"]`))
		f.requireView("before", "org", "on")
		// The owner is the first valid name in order, over every page.
		f.repositories["99"] = [][]string{{"Zeta/Repo", "", "/leading", "Beta/Repo"}, {"Alpha-Org/Thing", "aaa", "Alpha-Org/Other"}}
		f.takeCalls()
		f.requireSetup("99")
		f.requireCalls("switch", mintCall("99"), listCall("installation 99 #1"), listCall("installation 99 #1"))
		f.requireRecord("switch", 99, "alpha-org", nil)
		// Success drops the old token, so the next read mints for 99.
		f.requireView("after", "alpha-org", "event_unknown")
		f.requireCalls("after", mintCall("99"), listCall("installation 99 #2"), listCall("installation 99 #2"))
	})
}

// TestAppStatusMintTrace: the status read sends the App's signed identity only
// to the token endpoint, reads the stored credential once, and answers the
// same from the cached token.
func TestAppStatusMintTrace(t *testing.T) {
	f := newAppProofFixture(t)
	f.install(12, "org")
	f.accept(installationMessage("created", 12, appProofAppID, "org", `["deployment_status"]`))
	f.store.take()
	f.requireView("cold", "org", "on")
	f.requireCalls("cold", mintCall("12"), listCall("installation 12 #1"))
	if got := f.store.take(); !slices.Equal(got, []string{"status", "credential"}) {
		t.Fatalf("cold status store calls=%v, want one credential read", got)
	}
	// GitHub would now grant less, so an equal answer proves that the
	// permissions come from the cached token.
	f.mu.Lock()
	f.permissions = map[string]string{"metadata": "read"}
	f.mu.Unlock()
	f.requireView("warm", "org", "on")
	f.requireCalls("warm", listCall("installation 12 #1"))
	f.server.GitHubApps.Invalidate("alpha")
	f.requireView("after a new mint", "org", "missing_permission")
	f.requireCalls("after a new mint", mintCall("12"), listCall("installation 12 #2"))
}

// TestAppInstallationReceipt: an installation message supplies the account name
// and the events after the usual signature and receipt checks, and nothing
// else.
func TestAppInstallationReceipt(t *testing.T) {
	const subscribed = `["pull_request","deployment_status"]`
	subscribedEvents := []string{"pull_request", "deployment_status"}

	t.Run("signature", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.install(12, "org")
		body := installationMessage("created", 12, appProofAppID, "named", subscribed)
		before := f.record()
		readFailure := errors.New("connection read failed")
		f.store.at("status", func(context.Context) error { return readFailure })
		// An unsigned caller learns nothing about the failed read.
		for _, signature := range []string{"", signWebhook("another-secret", body)} {
			if got := postWebhook(f.server, "alpha", signature, "signed-once", "installation", body); got.Code != http.StatusUnauthorized || !strings.Contains(got.Body.String(), "invalid_signature") {
				t.Fatalf("bad signature: %d %s", got.Code, got.Body.String())
			}
		}
		f.requireDelivery("signed-once", body, http.StatusInternalServerError, "internal_error")
		if got := f.store.take(); slices.Contains(got, "receipt") || slices.Contains(got, "facts") {
			t.Fatalf("refused deliveries reached %v", got)
		}
		if after := f.record(); !reflect.DeepEqual(after, before) {
			t.Fatal("a refused delivery changed the record")
		}
		f.store.at("status", nil)
		f.requireDelivery("signed-once", body, http.StatusAccepted, "accepted")
		f.requireRecord("signed delivery", 12, "named", subscribedEvents)
	})

	t.Run("order", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.install(12, "org")
		body := installationMessage("created", 12, appProofAppID, "named", subscribed)
		f.store.at("receipt", func(context.Context) error { return errors.New("receipt failed") })
		f.requireDelivery("ordered", body, http.StatusInternalServerError, "internal_error")
		if got := f.store.take(); !slices.Equal(got, []string{"status", "receipt"}) {
			t.Fatalf("store calls with a failed receipt=%v", got)
		}
		f.requireRecord("failed receipt", 12, "org", nil)
		f.store.at("receipt", nil)
		f.requireDelivery("ordered", body, http.StatusAccepted, "accepted")
		if got := f.store.take(); !slices.Equal(got, []string{"status", "receipt", "facts"}) {
			t.Fatalf("store calls=%v, want the receipt before the values", got)
		}
		f.requireRecord("accepted", 12, "named", subscribedEvents)
	})

	t.Run("actions", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.install(12, "org")
		f.view("warm the token cache")
		f.takeCalls()
		before := f.record()
		requireOnly := func(label, account string, events []string) {
			t.Helper()
			want := before
			want.InstallationAccount, want.InstallationEvents = account, events
			if got := f.record(); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: record=%+v, want %+v", label, got, want)
			}
		}
		for i, action := range []string{"created", "new_permissions_accepted", "suspend", "unsuspend", "deleted"} {
			account, event := fmt.Sprintf("account-%d", i), fmt.Sprintf("event_%d", i)
			f.accept(installationMessage(action, 12, appProofAppID, account, `["`+event+`"]`))
			requireOnly(action, account, []string{event})
		}
		// The last accepted message wins, even when its content is older.
		older := bytes.Replace(installationMessage("created", 12, appProofAppID, "older", subscribed), []byte(`"suspended_at"`), []byte(`"updated_at":"2020-01-01T00:00:00Z","suspended_at"`), 1)
		f.accept(older)
		requireOnly("older content", "older", subscribedEvents)
		// A message without a login keeps the name and replaces the events.
		// Its twin with a login replaces both.
		f.accept(installationMessage("new_permissions_accepted", 12, appProofAppID, "", `["push"]`))
		requireOnly("no login", "older", []string{"push"})
		f.accept(installationMessage("new_permissions_accepted", 12, appProofAppID, "renamed", `["push"]`))
		requireOnly("a new login", "renamed", []string{"push"})
		f.accept(installationMessage("created", 12, appProofAppID, "renamed", `[]`))
		requireOnly("an empty list", "renamed", []string{})
		f.accept(installationMessage("created", 12, appProofAppID, "renamed", `null`))
		requireOnly("null events", "renamed", nil)
		f.accept(installationMessage("created", 12, appProofAppID, "renamed", subscribed))
		f.accept(installationMessage("created", 12, appProofAppID, "renamed", ""))
		requireOnly("no events field", "renamed", nil)
		// No message started repository work or dropped the cached token.
		if f.applier.count() != 0 {
			t.Fatalf("installation messages submitted %d deliveries", f.applier.count())
		}
		f.requireCalls("messages")
		f.view("after the messages")
		f.requireCalls("after the messages", listCall("installation 12 #1"))
		ordinary := []byte(`{"action":"opened"}`)
		if got := postWebhook(f.server, "alpha", signWebhook(appProofSecret, ordinary), "ordinary", "pull_request", ordinary); got.Code != http.StatusAccepted || f.applier.count() != 1 {
			t.Fatalf("ordinary event: %d, submitted %d", got.Code, f.applier.count())
		}
	})

	t.Run("replay", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.install(12, "org")
		f.requireDelivery("matching", installationMessage("created", 12, appProofAppID, "first", subscribed), http.StatusAccepted, "accepted")
		f.requireDelivery("matching", installationMessage("created", 12, appProofAppID, "altered", `[]`), http.StatusOK, "duplicate")
		f.requireRecord("replayed matching message", 12, "first", subscribedEvents)
		before := f.record()
		for name, body := range map[string][]byte{
			"other-installation": installationMessage("created", 99, appProofAppID, "second", subscribed),
			"other-app":          installationMessage("created", 12, 42, "second", subscribed),
			"no-installation":    installationMessage("created", 0, appProofAppID, "second", subscribed),
			"negative":           installationMessage("created", -12, appProofAppID, "second", subscribed),
			"malformed":          []byte(`{"installation":`),
			"wrong-type":         []byte(`{"installation":{"id":12,"app_id":41,"account":{"login":"second"},"events":"push"}}`),
		} {
			f.requireDelivery(name, body, http.StatusAccepted, "accepted")
			f.requireDelivery(name, installationMessage("created", 12, appProofAppID, "altered", `[]`), http.StatusOK, "duplicate")
			if after := f.record(); !reflect.DeepEqual(after, before) {
				t.Fatalf("%s changed the record: %+v", name, after)
			}
		}
		// The replacement's message came while 12 was recorded, so setup of 99
		// starts with unknown events and its own owner.
		f.requireSetup("99")
		f.requireRecord("setup of the replacement", 99, "second-org", nil)
		f.requireDelivery("other-installation", installationMessage("created", 99, appProofAppID, "second", subscribed), http.StatusOK, "duplicate")
		f.accept(installationMessage("created", 99, appProofAppID, "second", subscribed))
		f.requireRecord("a later message of the replacement", 99, "second", subscribedEvents)
	})

	t.Run("retry", func(t *testing.T) {
		f := newAppProofFixture(t)
		f.install(12, "org")
		logs := captureLog(t)
		body := installationMessage("created", 12, appProofAppID, "named", subscribed)
		requireCounted := func(label string, want bool) {
			t.Helper()
			status, err := f.store.GitHubWebhookStatus(f.ctx, "alpha")
			if err != nil || status.HasWebhookDelivery() != want {
				t.Fatalf("%s: last delivery=%v err=%v, want a counted delivery=%t", label, status.LastDeliveryAt, err, want)
			}
		}
		// Without a receipt nothing is applied, and the same delivery can come
		// again.
		f.store.at("receipt", func(context.Context) error { return errors.New("receipt failed") })
		f.requireDelivery("retried", body, http.StatusInternalServerError, "internal_error")
		if got := f.store.take(); !slices.Equal(got, []string{"status", "receipt"}) {
			t.Fatalf("store calls with a failed receipt=%v, want no values", got)
		}
		requireCounted("failed receipt", false)
		f.store.at("receipt", nil)
		// GitHub closes the request while the write fails. The receipt must
		// still go, under a bounded context of the same workspace.
		requestCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.store.at("facts", func(context.Context) error { cancel(); return errors.New("facts failed with " + appProofSecret) })
		f.store.at("forget", func(ctx context.Context) error {
			deadline, bounded := ctx.Deadline()
			workspace, _ := store.WorkspaceFromContext(ctx)
			if ctx.Err() != nil || !bounded || time.Until(deadline) > time.Minute || workspace != "alpha" {
				t.Errorf("forget context: err=%v bounded=%t workspace=%q", ctx.Err(), bounded, workspace)
			}
			return nil
		})
		r := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/v1/github/webhook/alpha", bytes.NewReader(body))
		r.Header.Set("X-Hub-Signature-256", signWebhook(appProofSecret, body))
		r.Header.Set("X-GitHub-Delivery", "retried")
		r.Header.Set("X-GitHub-Event", "installation")
		w := httptest.NewRecorder()
		f.server.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "internal_error") || strings.Contains(w.Body.String(), "facts failed") {
			t.Fatalf("failed write: %d %s", w.Code, w.Body.String())
		}
		if got := f.store.take(); !slices.Equal(got, []string{"status", "receipt", "facts", "forget"}) {
			t.Fatalf("store calls=%v", got)
		}
		f.requireRecord("failed write", 12, "org", nil)
		requireCounted("forgotten receipt", false)
		f.store.at("facts", nil)
		f.requireDelivery("retried", body, http.StatusAccepted, "accepted")
		f.requireRecord("redelivery", 12, "named", subscribedEvents)
		requireCounted("redelivery", true)

		// When the receipt cannot go either, both failures are logged without
		// the secret, and the redelivery stays a duplicate.
		f.store.at("facts", func(context.Context) error { return errors.New("facts failed with " + appProofSecret) })
		f.store.at("forget", func(context.Context) error { return errors.New("forget failed with " + appProofSecret) })
		f.requireDelivery("kept", installationMessage("created", 12, appProofAppID, "later", `[]`), http.StatusInternalServerError, "internal_error")
		f.store.at("facts", nil)
		f.store.at("forget", nil)
		f.requireDelivery("kept", installationMessage("created", 12, appProofAppID, "later", `[]`), http.StatusOK, "duplicate")
		f.requireRecord("kept receipt", 12, "named", subscribedEvents)
		if text := logs.String(); !strings.Contains(text, "facts failed with") || !strings.Contains(text, "forget failed with") || strings.Contains(text, appProofSecret) {
			t.Fatal("the log misses a failure or holds the secret")
		}
	})

	// pause stops the named store call at the door and reports its entry.
	pause := func(f *appProofFixture, name string) (entered <-chan struct{}, release func()) {
		in, gate := make(chan struct{}), make(chan struct{})
		f.store.at(name, func(context.Context) error { close(in); <-gate; return nil })
		return in, func() { close(gate) }
	}

	t.Run("race", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			compete func(*appProofFixture)
			// The end state after the paused message is released.
			installation int64
			account      string
			events       []string
		}{
			{"unrelated change", func(f *appProofFixture) {
				if _, err := f.store.SetWorkspaceGitHubWebhookSecret(f.ctx, "alpha", appProofSecret); err != nil {
					f.t.Error(err)
				}
			}, 12, "named", subscribedEvents},
			{"same App connected again", func(f *appProofFixture) { f.connect(appProofAppID); f.install(12, "fresh") }, 12, "fresh", nil},
			{"another App", func(f *appProofFixture) { f.connect(42); f.install(12, "fresh") }, 12, "fresh", nil},
			{"setup of another installation", func(f *appProofFixture) { f.requireSetup("99") }, 99, "second-org", nil},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newAppProofFixture(t)
				f.install(12, "org")
				entered, release := pause(f, "facts")
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					answer <- f.deliver("racing", installationMessage("created", 12, appProofAppID, "named", subscribed))
				}()
				<-entered
				c.compete(f)
				release()
				if got := <-answer; got.Code != http.StatusAccepted {
					t.Fatalf("racing message: %d %s", got.Code, got.Body.String())
				}
				f.requireRecord(c.name, c.installation, c.account, c.events)
			})
		}
		// The App is replaced between the connection read and the secret read:
		// the message belongs to the earlier connection and changes nothing.
		t.Run("replaced before the secret read", func(t *testing.T) {
			f := newAppProofFixture(t)
			f.install(12, "org")
			f.server.GitHubWebhooks = replacedAppSecrets{f.store, func() { f.connect(appProofAppID); f.install(12, "fresh") }}
			f.accept(installationMessage("created", 12, appProofAppID, "named", subscribed))
			f.requireRecord("message of the earlier connection", 12, "fresh", nil)
			f.server.GitHubWebhooks = f.store
			f.accept(installationMessage("created", 12, appProofAppID, "named", subscribed))
			f.requireRecord("message of the new connection", 12, "named", subscribedEvents)
		})
	})

	t.Run("early", func(t *testing.T) {
		for _, c := range []struct {
			name, installation string
			account            string
			events             []string
			reports            string
		}{
			{"setup of the last message's installation", "99", "second", subscribedEvents, "on"},
			{"setup of the superseded installation", "12", "", nil, "event_unknown"},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newAppProofFixture(t)
				f.repositories = nil
				f.accept(installationMessage("created", 12, appProofAppID, "first", `["push"]`))
				f.accept(installationMessage("created", 99, appProofAppID, "second", subscribed))
				f.requireRecord("before setup", 0, "", nil)
				f.requireView("before setup", "", nil)
				f.requireCalls("before setup")
				f.requireSetup(c.installation)
				installation, _ := strconv.ParseInt(c.installation, 10, 64)
				f.requireRecord("after setup", installation, c.account, c.events)
				f.requireView("after setup", c.account, c.reports)
			})
		}
	})

	t.Run("earlyRace", func(t *testing.T) {
		for _, c := range []struct {
			name         string
			installation int64
			login        string
			account      string
			events       []string
		}{
			{"same installation", 12, "named", "named", subscribedEvents},
			{"same installation without a login", 12, "", "org", subscribedEvents},
			{"another installation", 99, "named", "org", nil},
		} {
			for _, paused := range []string{"facts", "setup"} {
				t.Run(c.name+"/"+paused+" last", func(t *testing.T) {
					f := newAppProofFixture(t)
					entered, release := pause(f, paused)
					message := func() *httptest.ResponseRecorder {
						return f.deliver("early", installationMessage("created", c.installation, appProofAppID, c.login, subscribed))
					}
					setup := func() *httptest.ResponseRecorder { return f.setup("12") }
					last, first, lastCode, firstCode := message, setup, http.StatusAccepted, http.StatusFound
					if paused == "setup" {
						last, first, lastCode, firstCode = setup, message, firstCode, lastCode
					}
					answer := make(chan *httptest.ResponseRecorder, 1)
					go func() { answer <- last() }()
					<-entered
					if got := first(); got.Code != firstCode {
						t.Fatalf("first writer: %d %s", got.Code, got.Body.String())
					}
					release()
					if got := <-answer; got.Code != lastCode {
						t.Fatalf("last writer: %d %s", got.Code, got.Body.String())
					}
					// A value that is still held would read as empty here.
					f.requireRecord("both writers done", 12, c.account, c.events)
				})
			}
		}
	})
}

// TestWebhookResetJSON reads the raw webhook view, because a missing field and
// a null decode to the same Go value.
func TestWebhookResetJSON(t *testing.T) {
	f := newAppProofFixture(t)
	requireWebhook := func(label, configured string, lastDelivery *time.Time) {
		t.Helper()
		got := f.call("")
		var view struct {
			Webhook map[string]json.RawMessage `json:"webhook"`
		}
		if err := json.Unmarshal(got.Body.Bytes(), &view); err != nil || got.Code != http.StatusOK {
			t.Fatalf("%s: status read %d %s", label, got.Code, got.Body.String())
		}
		want := "null"
		if lastDelivery != nil {
			raw, err := json.Marshal(lastDelivery)
			if err != nil {
				t.Fatal(err)
			}
			want = string(raw)
		}
		if raw, ok := view.Webhook["configured"]; !ok || string(raw) != configured {
			t.Fatalf("%s: configured present=%t %s, want %s", label, ok, raw, configured)
		}
		if raw, ok := view.Webhook["last_delivery_at"]; !ok || string(raw) != want {
			t.Fatalf("%s: last_delivery_at present=%t %s, want %s", label, ok, raw, want)
		}
	}
	delivered := func(id string) *time.Time {
		t.Helper()
		f.requireDelivery(id, installationMessage("created", 12, appProofAppID, "org", `["push"]`), http.StatusAccepted, "accepted")
		status, err := f.store.GitHubWebhookStatus(f.ctx, "alpha")
		if err != nil || status.LastDeliveryAt == nil {
			t.Fatalf("delivery %s: last delivery=%v err=%v", id, status.LastDeliveryAt, err)
		}
		return status.LastDeliveryAt
	}
	requireWebhook("a delivery of the first App", "true", delivered("first"))
	f.connect(42)
	requireWebhook("after the replacement", "false", nil)
	requireWebhook("a delivery of the replacement", "true", delivered("second"))
}

// replacedAppSecrets replaces the App right before the webhook secret is read.
type replacedAppSecrets struct {
	*appProofStore
	replace func()
}

func (s replacedAppSecrets) GetWorkspaceGitHubWebhookSecretForUse(ctx context.Context, id string) (string, time.Time, error) {
	s.replace()
	return s.appProofStore.GetWorkspaceGitHubWebhookSecretForUse(ctx, id)
}

// TestAppDeploymentReportFacts crosses the access the token grants with what a
// signed message stated about the events.
func TestAppDeploymentReportFacts(t *testing.T) {
	const omitted = "omitted"
	for _, c := range []struct {
		name string
		// events is the message's list; none means that no message came.
		events            string
		granted, withheld string
	}{
		{"no message", "", "event_unknown", "missing_permission"},
		{"no events field", omitted, "event_unknown", "missing_permission"},
		{"an empty list", `[]`, "missing_event", "missing_permission_and_event"},
		{"other events", `["pull_request","push"]`, "missing_event", "missing_permission_and_event"},
		{"subscribed", `["pull_request","deployment_status"]`, "on", "missing_permission"},
	} {
		for _, access := range []string{"read", "write", ""} {
			t.Run(c.name+"/access "+access, func(t *testing.T) {
				f := newAppProofFixture(t)
				want := c.granted
				f.permissions = map[string]string{"metadata": "read", "deployments": access}
				if access == "" {
					delete(f.permissions, "deployments")
					want = c.withheld
				}
				f.install(12, "org")
				if c.events != "" {
					// The omitted field replaces a list that an earlier message
					// stated.
					f.accept(installationMessage("created", 12, appProofAppID, "org", `["deployment_status"]`))
					f.accept(installationMessage("created", 12, appProofAppID, "org", strings.TrimPrefix(c.events, omitted)))
				}
				f.requireView(c.name, "org", want)
			})
		}
	}
	// Without an installation the field is left out, whatever a message said.
	f := newAppProofFixture(t)
	f.accept(installationMessage("created", 12, appProofAppID, "org", ""))
	f.requireView("no installation", "", nil)
	if _, served := f.view("no installation")["deployment_reports"]; served {
		t.Fatal("deployment_reports served without an installation")
	}
	f.requireSetup("12")
	f.requireView("after setup", "org", "event_unknown")
}
