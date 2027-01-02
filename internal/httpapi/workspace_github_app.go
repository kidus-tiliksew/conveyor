package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"github.com/go-chi/chi/v5/middleware"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type manifestState struct {
	session   [32]byte
	workspace string
	expires   time.Time
}
type manifestStates struct {
	mu     sync.Mutex
	values map[[32]byte]manifestState
	now    func() time.Time
}

func (s *manifestStates) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}
func (s *manifestStates) issue(workspace, cookie string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[[32]byte]manifestState{}
	}
	now := s.clock()
	for key, value := range s.values {
		if !now.Before(value.expires) {
			delete(s.values, key)
		}
	}
	// Bound concurrent sessions and discard prior unused states for this session.
	session := sha256.Sum256([]byte(cookie))
	for key, value := range s.values {
		if value.workspace == workspace && value.session == session {
			delete(s.values, key)
		}
	}
	if len(s.values) >= 4096 {
		return "", errors.New("too many pending GitHub App connections")
	}
	s.values[sha256.Sum256([]byte(state))] = manifestState{session, workspace, now.Add(10 * time.Minute)}
	return state, nil
}
func (s *manifestStates) consume(workspace, cookie, state string) bool {
	if len(state) != 43 {
		return false
	}
	key := sha256.Sum256([]byte(state))
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.values[key]
	if !ok || entry.workspace != workspace || entry.session != sha256.Sum256([]byte(cookie)) {
		return false
	}
	delete(s.values, key)
	return s.clock().Before(entry.expires)
}
func appHTTPError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}
func (s *Server) appClient() *github.AppClient {
	if s.GitHubApps != nil {
		return s.GitHubApps
	}
	return github.DefaultAppClient
}
func appSession(r *http.Request) (string, bool) {
	credential, ok := store.CredentialFromContext(r.Context())
	if !ok || credential.Kind != core.CredentialUser || credential.Method != core.CredentialMethodSession {
		return "", false
	}
	cookie, err := r.Cookie(dashboardSessionCookie)
	returnCookie := ""
	if err == nil {
		returnCookie = cookie.Value
	}
	return returnCookie, returnCookie != ""
}
func (s *Server) createWorkspaceGitHubAppManifest(w http.ResponseWriter, r *http.Request) {
	cookie, ok := appSession(r)
	if !ok {
		appHTTPError(w, http.StatusUnauthorized, "dashboard_session_required")
		return
	}
	workspace, _ := store.WorkspaceFromContext(r.Context())
	if s.WorkspaceGitHubApps == nil || s.Workspaces == nil {
		appHTTPError(w, http.StatusNotFound, "github_app_unavailable")
		return
	}
	record, err := s.Workspaces.GetWorkspace(r.Context(), workspace)
	if err != nil {
		writeWorkspaceReadError(w, r, err)
		return
	}
	base, err := url.Parse(strings.TrimRight(s.InvitationDelivery.PublicURL, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.RawQuery != "" || base.Fragment != "" {
		appHTTPError(w, http.StatusServiceUnavailable, "public_url_required")
		return
	}
	state, err := s.appStates.issue(workspace, cookie)
	if err != nil {
		appHTTPError(w, http.StatusInternalServerError, "manifest_state_failed")
		return
	}
	path := base.String() + "/v1/workspaces/" + url.PathEscape(workspace) + "/github-app"
	// Webhook delivery is active: GitHub signs each delivery with the secret
	// the conversion returns, and checks read admits check_suite and
	// check_run deliveries (component-identity-membership; req-quiet-idle-runtime
	// AC-3.1). Deployments read admits deployment_status deliveries
	// (feature-production-feedback-live FB-4; DEC-149(5)).
	manifest := map[string]any{"name": "Conveyor " + record.Name, "url": base.String(), "public": true, "redirect_url": path + "/callback", "setup_url": path + "/setup", "setup_on_update": true, "hook_attributes": map[string]any{"active": true, "url": gitHubWebhookReceiverURL(base.String(), workspace)}, "default_events": append([]string(nil), github.WebhookEvents...), "default_permissions": map[string]string{"metadata": "read", "checks": "read", "contents": "write", "pull_requests": "write", "issues": "write", "statuses": "write", "deployments": "read"}}
	s.setAppReturnCookie(w, r, workspace, cookie)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"manifest": manifest, "state": state})
}
func (s *Server) workspaceGitHubAppCallback(w http.ResponseWriter, r *http.Request) {
	cookie, ok := appSession(r)
	if !ok {
		appHTTPError(w, http.StatusUnauthorized, "dashboard_session_required")
		return
	}
	workspace, _ := store.WorkspaceFromContext(r.Context())
	if !s.appStates.consume(workspace, cookie, r.URL.Query().Get("state")) {
		appHTTPError(w, http.StatusBadRequest, "invalid_manifest_state")
		return
	}
	if s.WorkspaceGitHubApps == nil {
		appHTTPError(w, http.StatusNotFound, "github_app_unavailable")
		return
	}
	app, err := s.appClient().ConvertManifest(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		appHTTPError(w, http.StatusUnprocessableEntity, "manifest_conversion_failed")
		return
	}
	setupState, err := s.appSetupStates.issue(workspace, cookie)
	if err != nil {
		appHTTPError(w, http.StatusInternalServerError, "installation_state_failed")
		return
	}
	if _, err = s.WorkspaceGitHubApps.StoreWorkspaceGitHubApp(r.Context(), workspace, app); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	s.appClient().Invalidate(workspace)
	s.setAppReturnCookie(w, r, workspace, cookie)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "https://github.com/apps/"+app.AppSlug+"/installations/new?state="+url.QueryEscape(setupState), http.StatusFound)
}
func (s *Server) workspaceGitHubAppSetup(w http.ResponseWriter, r *http.Request) {
	cookie, ok := appSession(r)
	if !ok {
		appHTTPError(w, http.StatusUnauthorized, "dashboard_session_required")
		return
	}
	workspace, _ := store.WorkspaceFromContext(r.Context())
	id, err := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	action := r.URL.Query().Get("setup_action")
	if err != nil || id <= 0 || (action != "install" && action != "update") {
		appHTTPError(w, http.StatusBadRequest, "invalid_installation")
		return
	}
	if s.WorkspaceGitHubApps == nil {
		appHTTPError(w, http.StatusNotFound, "github_app_unavailable")
		return
	}
	app, err := s.WorkspaceGitHubApps.GetWorkspaceGitHubAppForUse(r.Context(), workspace)
	if err != nil {
		writeGitHubAppSetupError(w, r, err)
		return
	}
	if !s.appSetupStates.consume(workspace, cookie, r.URL.Query().Get("state")) {
		appHTTPError(w, http.StatusBadRequest, "invalid_installation_state")
		return
	}
	owner, err := s.verifyInstallation(r.Context(), workspace, app, id)
	if err != nil {
		appHTTPError(w, http.StatusUnprocessableEntity, "installation_verification_failed")
		return
	}
	if _, err = s.WorkspaceGitHubApps.RecordWorkspaceGitHubAppInstallation(r.Context(), workspace, app.AppID, id, owner); err != nil {
		writeGitHubAppSetupError(w, r, err)
		return
	}
	s.appClient().Invalidate(workspace)
	// The return lands on the workspace's own Settings address
	// (req-workspace-addresses AC-1.10).
	http.Redirect(w, r, strings.TrimRight(s.InvitationDelivery.PublicURL, "/")+"/w/"+url.PathEscape(workspace)+"/settings", http.StatusFound)
}

// writeGitHubAppSetupError answers a store error of the installation return: no
// App, an App that was replaced in between, or a store failure.
func writeGitHubAppSetupError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrGitHubAppChanged):
		appHTTPError(w, http.StatusConflict, "github_app_changed")
	case errors.Is(err, store.ErrNotFound):
		appHTTPError(w, http.StatusNotFound, "github_app_not_connected")
	default:
		writeStoreFailure(w, r, err)
	}
}

// appStoreFailure logs a store failure's cause and answers 500 with the fixed
// code that the settings page knows.
func appStoreFailure(w http.ResponseWriter, r *http.Request, code string, err error) {
	logStoreFailure(r, err)
	appHTTPError(w, http.StatusInternalServerError, code)
}

// verifyInstallation proves that the App can act for the installation the
// browser named: GitHub mints a token only for an installation of this App
// that is not suspended. It returns the owner of the installation's
// repositories, read with that token, or an empty owner when the installation
// covers none. The token comes from a client of its own that ends with the
// request, so a refused or abandoned setup never puts the candidate's token
// where ordinary requests of the recorded installation would find it.
func (s *Server) verifyInstallation(ctx context.Context, workspace string, app core.WorkspaceGitHubAppCredential, installationID int64) (string, error) {
	shared := s.appClient()
	client := &github.AppClient{Runner: shared.Runner, HTTP: shared.HTTP, BaseURL: shared.BaseURL, Now: shared.Now}
	app.InstallationID = installationID
	token, err := client.Token(ctx, workspace, app)
	if err != nil {
		return "", err
	}
	repositories, err := client.Repositories(ctx, workspace, token)
	if err != nil {
		return "", err
	}
	// The first name in order makes the answer the same on every setup.
	for _, name := range slices.Sorted(maps.Keys(repositories)) {
		if owner, repo, ok := strings.Cut(name, "/"); ok && owner != "" && repo != "" && !strings.Contains(repo, "/") {
			return owner, nil
		}
	}
	return "", nil
}
func (s *Server) getWorkspaceGitHubApp(w http.ResponseWriter, r *http.Request) {
	workspace, _ := store.WorkspaceFromContext(r.Context())
	if s.WorkspaceGitHubApps == nil {
		appHTTPError(w, http.StatusNotFound, "github_app_unavailable")
		return
	}
	status, err := s.WorkspaceGitHubApps.GetWorkspaceGitHubAppStatus(r.Context(), workspace)
	if errors.Is(err, store.ErrNotFound) {
		writeWorkspaceNotFound(w)
		return
	}
	if err != nil {
		appStoreFailure(w, r, "github_app_status_failed", err)
		return
	}
	type repositoryCoverage struct {
		Name    string `json:"name"`
		Covered bool   `json:"covered"`
	}
	repositories := []repositoryCoverage{}
	covered := map[string]bool{}
	deploymentReports := ""
	if status.Connected && status.InstallationID > 0 {
		// One credential read supplies the token, the account name and the
		// events, so the answer never mixes two installations.
		app, err := s.WorkspaceGitHubApps.GetWorkspaceGitHubAppForUse(r.Context(), workspace)
		switch {
		case errors.Is(err, store.ErrNotFound):
			// The App was disconnected after the first read.
			status = core.WorkspaceGitHubAppStatus{WorkspaceID: workspace}
		case err != nil:
			writeStoreFailure(w, r, err)
			return
		default:
			status = app.WorkspaceGitHubAppStatus
			token, permissions, err := s.appClient().TokenWithPermissions(r.Context(), workspace, app)
			if err == nil {
				covered, err = s.appClient().Repositories(r.Context(), workspace, token)
			}
			if err != nil {
				writeGitHubAppStatusFailure(w, workspace, err)
				return
			}
			deploymentReports = gitHubDeploymentReports(permissions, status.InstallationEvents)
		}
	}
	if s.ConfigProvider != nil {
		cfg, err := s.ConfigProvider(r.Context())
		if err != nil {
			appStoreFailure(w, r, "workspace_config_failed", err)
			return
		}
		for _, repo := range cfg.Repos {
			repositories = append(repositories, repositoryCoverage{repo.Name, covered[strings.ToLower(repo.GitHub)]})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	result := map[string]any{"connected": status.Connected, "app_slug": status.AppSlug, "installation_account": status.InstallationAccount, "repositories": repositories}
	if deploymentReports != "" {
		result["deployment_reports"] = deploymentReports
	}
	webhook, err := s.workspaceGitHubWebhookView(r, workspace)
	if err != nil {
		appStoreFailure(w, r, "github_webhook_status_failed", err)
		return
	}
	result["webhook"] = webhook
	// An operator can resume installation from settings without registering a
	// replacement app. The state also protects setup_action=update returns.
	if cookie, ok := appSession(r); ok && status.Connected && s.Memberships != nil {
		credential, _ := store.CredentialFromContext(r.Context())
		allowed, err := s.Memberships.AuthorizeWorkspace(r.Context(), credential.OwnerUserID, workspace, core.CapabilityManageWorkspace)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		if allowed {
			state, err := s.appSetupStates.issue(workspace, cookie)
			if err == nil {
				result["installation_url"] = "https://github.com/apps/" + status.AppSlug + "/installations/new?state=" + url.QueryEscape(state)
				s.setAppReturnCookie(w, r, workspace, cookie)
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// deployment_reports values: on, or which of deployments read access and the
// deployment_status event the installation lacks. event_unknown says that the
// access is there and that GitHub has not stated the installation's events yet.
const (
	deploymentReportsOn                        = "on"
	deploymentReportsMissingPermission         = "missing_permission"
	deploymentReportsMissingEvent              = "missing_event"
	deploymentReportsEventUnknown              = "event_unknown"
	deploymentReportsMissingPermissionAndEvent = "missing_permission_and_event"
)

// gitHubDeploymentReports states whether the installation grants read access to
// deployments and sends deployment_status. The permissions are the ones GitHub
// granted the installation token, and the events are the ones a signed
// installation message stated. Write access to deployments also admits reads.
// Nil events are unknown: they never count as sent, and they never count as
// missing.
func gitHubDeploymentReports(permissions map[string]string, events []string) string {
	access := permissions["deployments"]
	permission := access == "read" || access == "write"
	event := slices.Contains(events, "deployment_status")
	switch {
	case permission && event:
		return deploymentReportsOn
	case permission && events == nil:
		return deploymentReportsEventUnknown
	case permission:
		return deploymentReportsMissingEvent
	case event || events == nil:
		return deploymentReportsMissingPermission
	}
	return deploymentReportsMissingPermissionAndEvent
}

// writeGitHubAppStatusFailure answers a failed installation token or
// coverage read. A rate-limited read answers 503 github_app_rate_limited
// with the time GitHub allows the next request, because the installation is
// healthy and only its GitHub allowance is spent. Every other failure keeps
// the 403 github_app_permission answer (component-identity-membership).
func writeGitHubAppStatusFailure(w http.ResponseWriter, workspace string, err error) {
	retryAt, limited := github.RateLimitRetryAt(err)
	if !limited {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "github_app_permission", "forge_error_category": string(github.ForgePermission), "message": github.AppPermission(workspace).Error()})
		return
	}
	message := "workspace " + workspace + " GitHub App has exhausted its GitHub rate limit; retry after GitHub resets it"
	body := map[string]string{"error": "github_app_rate_limited", "forge_error_category": string(github.ForgeRateLimited), "message": message}
	if !retryAt.IsZero() {
		retryAt = retryAt.UTC().Truncate(time.Second)
		body["retry_at"] = retryAt.Format(time.RFC3339)
		body["message"] = "workspace " + workspace + " GitHub App has exhausted its GitHub rate limit; retry after " + retryAt.Format(time.RFC3339)
		if wait := time.Until(retryAt); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		}
	}
	writeJSON(w, http.StatusServiceUnavailable, body)
}

func (s *Server) deleteWorkspaceGitHubApp(w http.ResponseWriter, r *http.Request) {
	workspace, _ := store.WorkspaceFromContext(r.Context())
	if s.WorkspaceGitHubApps == nil {
		appHTTPError(w, http.StatusNotFound, "github_app_unavailable")
		return
	}
	if err := s.WorkspaceGitHubApps.DeleteWorkspaceGitHubApp(r.Context(), workspace); err != nil {
		appStoreFailure(w, r, "github_app_disconnect_failed", err)
		return
	}
	s.appClient().Invalidate(workspace)
	w.WriteHeader(http.StatusNoContent)
}

// Manifest codes and session-bound state must not enter access logs. Route the
// original request while giving chi's logger a query-free copy for this flow.
func githubAppRequestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logged := r
		githubApp := strings.Contains(r.URL.Path, "/github-app")
		// OAuth paths carry client state and codes in their query, so the
		// access log keeps only their path (oauth.go).
		tokenPresented := workOrderTokenPresented(r)
		if githubApp || oauthLoggedPath(r.URL.Path) || tokenPresented {
			if githubApp {
				w.Header().Set("Referrer-Policy", "no-referrer")
				w.Header().Set("Cache-Control", "no-store")
			}
			logged = r.Clone(r.Context())
			u := *r.URL
			u.RawQuery = ""
			u.ForceQuery = false
			if tokenPresented {
				// A work-order token in the path never reaches the log.
				u.Path = workOrderTokenShape.ReplaceAllString(u.Path, "[redacted]")
				u.RawPath = ""
			}
			logged.URL = &u
			logged.RequestURI = u.RequestURI()
		}
		// The logger prints the ID that the caller chose, which can hold a
		// credential, so it gets the ID that failure lines carry. Everything
		// behind it reads the same one. The notification preference path comes
		// here with an ID that its own, stricter rule already chose.
		if r.URL.Path != notificationPreferencePath {
			logged = logged.WithContext(context.WithValue(logged.Context(), middleware.RequestIDKey, loggedRequestID(r)))
		}
		middleware.Logger(http.HandlerFunc(func(w http.ResponseWriter, lr *http.Request) { next.ServeHTTP(w, r.WithContext(lr.Context())) })).ServeHTTP(w, logged)
	})
}

// Keep the ordinary /v1 session cookie Strict. A ten-minute, HttpOnly copy
// scoped to this workspace's app endpoints permits GitHub's top-level GET
// returns. Both mutating GETs additionally consume session-bound state.
func (s *Server) setAppReturnCookie(w http.ResponseWriter, r *http.Request, workspace, value string) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(strings.ToLower(s.InvitationDelivery.PublicURL), "https://")
	http.SetCookie(w, &http.Cookie{Name: dashboardSessionCookie, Value: value, Path: "/v1/workspaces/" + url.PathEscape(workspace) + "/github-app", HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode, MaxAge: 600, Expires: time.Now().Add(10 * time.Minute)})
}

// gitHubWebhookReceiverURL is the workspace's webhook receiver
// (component-http-api, GitHub webhook receiver).
func gitHubWebhookReceiverURL(base, workspace string) string {
	return strings.TrimRight(base, "/") + "/v1/github/webhook/" + url.PathEscape(workspace)
}

// publicReceiverURL returns the receiver URL, or empty without a valid
// public URL.
func (s *Server) publicReceiverURL(workspace string) string {
	base, err := url.Parse(strings.TrimRight(s.InvitationDelivery.PublicURL, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.RawQuery != "" || base.Fragment != "" {
		return ""
	}
	return gitHubWebhookReceiverURL(base.String(), workspace)
}

// gitHubWebhookView is the secret-free webhook settings projection
// (component-identity-membership; req-quiet-idle-runtime AC-3.6). A
// workspace has webhook delivery from its first accepted delivery.
// SilenceFallbackActive reports whether this daemon's timed GitHub checks
// run because the workspace's deliveries have gone silent (AC-3.8).
type gitHubWebhookView struct {
	ReceiverURL           string     `json:"receiver_url"`
	Events                []string   `json:"events"`
	SecretConfigured      bool       `json:"secret_configured"`
	SecretSetAt           *time.Time `json:"secret_set_at"`
	LastDeliveryAt        *time.Time `json:"last_delivery_at"`
	Configured            bool       `json:"configured"`
	SilenceFallbackActive bool       `json:"silence_fallback_active"`
}

func (s *Server) workspaceGitHubWebhookView(r *http.Request, workspace string) (gitHubWebhookView, error) {
	view := gitHubWebhookView{ReceiverURL: s.publicReceiverURL(workspace), Events: append([]string(nil), github.WebhookEvents...)}
	if s.GitHubSilenceFallback != nil {
		view.SilenceFallbackActive = s.GitHubSilenceFallback(workspace)
	}
	if s.GitHubWebhooks == nil {
		return view, nil
	}
	status, err := s.GitHubWebhooks.GitHubWebhookStatus(r.Context(), workspace)
	if err != nil {
		return view, err
	}
	view.SecretConfigured, view.SecretSetAt = status.SecretConfigured, status.SecretSetAt
	view.LastDeliveryAt, view.Configured = status.LastDeliveryAt, status.HasWebhookDelivery()
	return view, nil
}

// createWorkspaceGitHubWebhookSecret generates the workspace's webhook
// secret and returns it once. No later response carries it; calling the
// route again regenerates it (component-identity-membership).
func (s *Server) createWorkspaceGitHubWebhookSecret(w http.ResponseWriter, r *http.Request) {
	workspace, _ := store.WorkspaceFromContext(r.Context())
	if s.GitHubWebhooks == nil {
		appHTTPError(w, http.StatusNotFound, "github_app_unavailable")
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		appHTTPError(w, http.StatusInternalServerError, "github_webhook_secret_failed")
		return
	}
	secret := hex.EncodeToString(raw)
	setAt, err := s.GitHubWebhooks.SetWorkspaceGitHubWebhookSecret(r.Context(), workspace, secret)
	if errors.Is(err, store.ErrNotFound) {
		appHTTPError(w, http.StatusNotFound, "github_app_not_connected")
		return
	}
	if err != nil {
		appStoreFailure(w, r, "github_webhook_secret_failed", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "secret_set_at": setAt, "receiver_url": s.publicReceiverURL(workspace), "events": append([]string(nil), github.WebhookEvents...)})
}
