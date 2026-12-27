package github

import (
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
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

// appClockAllowance is how far GitHub's clock may be from the local one. The
// signed request backdates its issue time by it, and a token's lifetime check
// adds it.
const appClockAllowance = time.Minute

// AppCredentials signs only in memory (DEC-59; req-delivery-and-forge AC-1.6).
type AppCredentials struct {
	AppID      int64
	PrivateKey string
}

func (a AppCredentials) JWT(now time.Time) (string, error) {
	block, rest := pem.Decode([]byte(a.PrivateKey))
	if block == nil || strings.TrimSpace(string(rest)) != "" {
		return "", errors.New("invalid GitHub App private key")
	}
	var key *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = parsed
	} else if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		key, _ = parsed.(*rsa.PrivateKey)
	}
	if key == nil || a.AppID <= 0 || key.N.BitLen() < 2048 {
		return "", errors.New("invalid GitHub App RSA identity")
	}
	if err := key.Validate(); err != nil {
		return "", errors.New("invalid GitHub App RSA identity")
	}
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-appClockAllowance).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": a.AppID})
	input := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", errors.New("sign GitHub App JWT failed")
	}
	token := input + "." + base64.RawURLEncoding.EncodeToString(signature)
	redact.RegisterSecret(a.PrivateKey, time.Time{})
	redact.RegisterSecret(token, now.Add(9*time.Minute))
	return token, nil
}

type AppRunner = func(context.Context, ...string) ([]byte, error)
type cachedAppToken struct {
	fingerprint [32]byte
	token       string
	permissions map[string]string
	expires     time.Time
}

// AppClient shares the existing explicit-token REST seam. The injectable
// transport is for GitHub fixtures; production never reads host credentials.
type AppClient struct {
	Runner  func(string, string) AppRunner
	HTTP    *http.Client
	BaseURL string
	Now     func() time.Time
	mu      sync.Mutex
	cache   map[string]cachedAppToken
}

var DefaultAppClient = &AppClient{}

// NewAppClient supplies an explicit GitHub HTTP transport, including fixtures.
func NewAppClient(client *http.Client, baseURL string) *AppClient {
	return &AppClient{HTTP: client, BaseURL: baseURL, Runner: func(token, identity string) AppRunner { return newRESTRunner(client, baseURL, token, identity) }}
}

func (c *AppClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now().UTC()
}
func AppIdentity(workspace string) string { return "workspace " + workspace + " GitHub App" }
func AppPermission(workspace string) error {
	return PermissionError(fmt.Errorf("workspace %s GitHub App is missing, revoked, suspended, or lacks repository access; connect the GitHub App in workspace settings", workspace))
}

// AppRepositoryPermission is AppPermission for an act that addressed one
// repository, so the failure names that repository as well as the workspace
// and the remedy. Its inner error is typed, so a surface that hides forge text
// can still show this one. An empty slug has nothing to name and answers
// AppPermission.
func AppRepositoryPermission(workspace, slug string) error {
	if slug == "" {
		return AppPermission(workspace)
	}
	return PermissionError(&core.AppRepositoryAccessError{Workspace: workspace, Repository: slug})
}
func (c *AppClient) runner(token, workspace string) AppRunner {
	if c.Runner != nil {
		return c.Runner(token, AppIdentity(workspace))
	}
	return RESTRunner(token, AppIdentity(workspace))
}
func appOperationError(workspace string, err error) error {
	if err == nil || RequestRefused(err) != nil {
		// A refused request never reached GitHub, so it is no App failure.
		return err
	}
	// RESTRunner has no status field on errors; its stable HTTP 404 text is the
	// existing seam for an installation GitHub deliberately hides from the app.
	if ErrorCategory(err) == ForgePermission || strings.Contains(err.Error(), "status 404") {
		return AppPermission(workspace)
	}
	// Do not propagate a GitHub response body or a transport URL carrying a
	// code. The replacement names the category, and a rate limit keeps the
	// time GitHub allows the next request, so callers and log lines keep the
	// cause.
	if retryAt, ok := RateLimitRetryAt(err); ok {
		return &Error{Category: ForgeRateLimited, RetryAt: retryAt, Err: errors.New("GitHub App request rate limited")}
	}
	category := ErrorCategory(err)
	return &Error{Category: category, Err: errors.New(appFailureMessage(category))}
}

// appFailureMessage names a GitHub App failure by its category without any
// GitHub response detail.
func appFailureMessage(category ForgeErrorCategory) string {
	switch category {
	case ForgeRequest:
		return "GitHub App request failed: transport error"
	case ForgeStatus:
		return "GitHub App request failed: GitHub error status"
	case ForgeResponse:
		return "GitHub App request failed: unreadable GitHub response"
	}
	return "GitHub App request failed"
}

// Token returns the workspace installation's token, minting one when the cache
// holds none that is still usable.
func (c *AppClient) Token(ctx context.Context, workspace string, app core.WorkspaceGitHubAppCredential) (string, error) {
	token, _, err := c.TokenWithPermissions(ctx, workspace, app)
	return token, err
}

// TokenWithPermissions returns the installation token together with the
// permissions GitHub granted it. The mint is the only request that carries the
// App's signed identity: GitHub itself refuses a token for a suspended, deleted
// or foreign installation, so nothing reads the installation first. The
// permissions come from the same cached answer as the token, and the caller
// owns the returned map.
func (c *AppClient) TokenWithPermissions(ctx context.Context, workspace string, app core.WorkspaceGitHubAppCredential) (string, map[string]string, error) {
	if workspace == "" || !app.Connected || app.WorkspaceID != workspace || app.InstallationID <= 0 {
		return "", nil, AppPermission(workspace)
	}
	fingerprint := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s:%s", app.AppID, app.InstallationID, app.ConnectedAt.Format(time.RFC3339Nano), app.PrivateKey)))
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if entry, ok := c.cache[workspace]; ok && entry.fingerprint == fingerprint && now.Before(entry.expires.Add(-5*time.Minute)) {
		return entry.token, maps.Clone(entry.permissions), nil
	}
	delete(c.cache, workspace)
	jwt, err := AppCredentials{app.AppID, app.PrivateKey}.JWT(now)
	if err != nil {
		return "", nil, AppPermission(workspace)
	}
	raw, err := c.runner(jwt, workspace)(ctx, "api", fmt.Sprintf("/app/installations/%d/access_tokens", app.InstallationID), "--method", "POST")
	if err != nil {
		return "", nil, appOperationError(workspace, err)
	}
	var result struct {
		Token       string          `json:"token"`
		ExpiresAt   time.Time       `json:"expires_at"`
		Permissions json.RawMessage `json:"permissions"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return "", nil, forgeResponseError("invalid GitHub App token response")
	}
	// Bound expiry from receipt: network time before GitHub mints a token
	// must not make a legitimate one-hour token appear too long-lived. GitHub
	// sets the expiry by its own clock, so a slower local clock needs the
	// allowance too.
	now = c.now()
	// Register even malformed candidate tokens before returning any diagnostic.
	redact.RegisterSecret(result.Token, result.ExpiresAt)
	if result.Token == "" || !result.ExpiresAt.After(now.Add(5*time.Minute)) || result.ExpiresAt.After(now.Add(time.Hour+appClockAllowance)) {
		return "", nil, forgeResponseError("invalid GitHub App token expiry")
	}
	// The permissions are decoded only now, so a value Conveyor cannot read
	// never keeps a live token from being registered above. GitHub may leave
	// them out, which grants nothing.
	var permissions map[string]string
	if len(result.Permissions) > 0 && json.Unmarshal(result.Permissions, &permissions) != nil {
		return "", nil, forgeResponseError("invalid GitHub App token permissions")
	}
	if c.cache == nil {
		c.cache = map[string]cachedAppToken{}
	}
	c.cache[workspace] = cachedAppToken{fingerprint, result.Token, permissions, result.ExpiresAt}
	return result.Token, maps.Clone(permissions), nil
}
func (c *AppClient) Invalidate(workspace string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.cache, workspace)
}
func (c *AppClient) Repositories(ctx context.Context, workspace, token string) (map[string]bool, error) {
	raw, err := c.runner(token, workspace)(ctx, "api", "/installation/repositories?per_page=100", "--paginate", "--slurp")
	if err != nil {
		return nil, appOperationError(workspace, err)
	}
	var pages []struct {
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if json.Unmarshal(raw, &pages) != nil {
		return nil, forgeResponseError("invalid GitHub App repository response")
	}
	repos := map[string]bool{}
	for _, page := range pages {
		for _, r := range page.Repositories {
			repos[strings.ToLower(r.FullName)] = true
		}
	}
	return repos, nil
}

type AppStore interface {
	GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error)
}

// appReadError is a failed read of a workspace's App. Its text names no detail
// of the store, and errors.Is and errors.As still find the cause.
type appReadError struct{ cause error }

func (e *appReadError) Error() string {
	return "Conveyor could not read the GitHub App settings of the workspace"
}

func (e *appReadError) Unwrap() error { return e.cause }

// appReadLogLimit bounds the cause that one log line carries.
const appReadLogLimit = 2048

// appReadLogText is a cause as the log may carry it: without credentials, and
// cut on a rune boundary.
func appReadLogText(err error) string {
	text, _ := redact.New(nil).Redact(err.Error())
	if len(text) <= appReadLogLimit {
		return text
	}
	cut := appReadLogLimit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// appStatusStore is the part of an App store that can state that a workspace
// has no App, which is not a failure.
type appStatusStore interface {
	GetWorkspaceGitHubAppStatus(context.Context, string) (core.WorkspaceGitHubAppStatus, error)
}

// WorkspaceToken returns the token of the workspace's App. A workspace with no
// App is a permission failure, because connecting one is the remedy. A failed
// read says nothing about the App, so it stays the store's error and never
// reads as a refusal of GitHub. This package cannot name the store's error for
// a missing row, so the store's status read decides which of the two it was.
//
// The error reaches answers and logs of many callers, so its text is fixed and
// the cause goes to the log here, once and without credentials.
func (c *AppClient) WorkspaceToken(ctx context.Context, st AppStore, workspace string) (string, error) {
	if st == nil {
		return "", AppPermission(workspace)
	}
	app, err := st.GetWorkspaceGitHubAppForUse(ctx, workspace)
	if err != nil {
		if statuses, ok := st.(appStatusStore); ok {
			if status, statusErr := statuses.GetWorkspaceGitHubAppStatus(ctx, workspace); statusErr == nil && !status.Connected {
				return "", AppPermission(workspace)
			}
		}
		log.Printf("github: App settings read failed: workspace=%q error=%q", workspace, appReadLogText(err))
		return "", &appReadError{cause: err}
	}
	return c.Token(ctx, workspace, app)
}

// RepositoryToken returns the workspace installation's token for an act on
// slugs, after it checks in order that the installation covers each of them. A
// permission failure names the repository that the act addressed, because the
// token request itself knows none. With no slug nothing can be named or
// checked, so the token answers alone. Every other failure keeps its category
// and its reset time, and a failed store read stays the store's error.
func (c *AppClient) RepositoryToken(ctx context.Context, st AppStore, workspace string, slugs ...string) (string, error) {
	first := ""
	if len(slugs) > 0 {
		first = slugs[0]
	}
	// An act without a workspace never reaches the store.
	if strings.TrimSpace(workspace) == "" {
		return "", AppRepositoryPermission(workspace, first)
	}
	token, err := c.WorkspaceToken(ctx, st, workspace)
	if err != nil {
		if ErrorCategory(err) == ForgePermission {
			return "", AppRepositoryPermission(workspace, first)
		}
		return "", err
	}
	for _, slug := range slugs {
		if err := c.RequireRepository(ctx, workspace, token, slug); err != nil {
			return "", err
		}
	}
	return token, nil
}

// repositorySnapshot keeps the first repository list that one pass read. The
// client, workspace and token say whose list it is.
type repositorySnapshot struct {
	mu        sync.Mutex
	client    *AppClient
	workspace string
	token     string
	repos     map[string]bool
}

type repositorySnapshotKey struct{}

// WithRepositorySnapshot is for one issue poll pass over many repositories.
// Under the returned context RequireRepository reads the installation's
// repository list once and answers every later check from it. loaded reports
// whether that list was read: before it is, a permission failure means that the
// list itself failed, and not that one repository is absent. The list lives in
// this context only, so the next pass reads it again.
func WithRepositorySnapshot(ctx context.Context) (snapshot context.Context, loaded func() bool) {
	s := &repositorySnapshot{}
	return context.WithValue(ctx, repositorySnapshotKey{}, s), func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.repos != nil
	}
}

// coveredRepositories is Repositories, answered from the pass's snapshot when
// ctx carries one for the same client, workspace and token.
func (c *AppClient) coveredRepositories(ctx context.Context, workspace, token string) (map[string]bool, error) {
	s, ok := ctx.Value(repositorySnapshotKey{}).(*repositorySnapshot)
	if !ok {
		return c.Repositories(ctx, workspace, token)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repos != nil && s.client == c && s.workspace == workspace && s.token == token {
		return s.repos, nil
	}
	repos, err := c.Repositories(ctx, workspace, token)
	if err == nil && s.repos == nil {
		s.client, s.workspace, s.token, s.repos = c, workspace, token, repos
	}
	return repos, err
}

var appSlugPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
var manifestCodePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// ConvertManifest is the one unauthenticated GitHub exchange. A code is neither
// logged nor reflected in an error; response key material stays in memory.
func (c *AppClient) ConvertManifest(ctx context.Context, code string) (core.WorkspaceGitHubAppCredential, error) {
	var app core.WorkspaceGitHubAppCredential
	failure := errors.New("GitHub App manifest conversion failed")
	if len(code) > 1024 || !manifestCodePattern.MatchString(code) {
		return app, failure
	}
	client := c.HTTP
	if client == nil {
		client = defaultRESTHTTPClient
	}
	base := c.BaseURL
	if base == "" {
		base = defaultRESTBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/app-manifests/"+url.PathEscape(code)+"/conversions", nil)
	if err != nil {
		return app, failure
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	// Never follow a manifest response redirect carrying the single-use code.
	bounded := *client
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := bounded.Do(req)
	if err != nil {
		return app, failure
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return app, failure
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return app, failure
	}
	var result struct {
		ID       int64  `json:"id"`
		Slug     string `json:"slug"`
		ClientID string `json:"client_id"`
		PEM      string `json:"pem"`
		// WebhookSecret is the secret GitHub signs the new App's deliveries
		// with (component-identity-membership, The webhook secret).
		WebhookSecret string `json:"webhook_secret"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return app, failure
	}
	redact.RegisterSecret(result.PEM, time.Time{})
	if result.WebhookSecret != "" {
		redact.RegisterSecret(result.WebhookSecret, time.Time{})
	}
	if result.ID <= 0 || !appSlugPattern.MatchString(result.Slug) || result.ClientID == "" {
		return app, failure
	}
	if _, err = (AppCredentials{result.ID, result.PEM}).JWT(c.now()); err != nil {
		return app, failure
	}
	app.AppID = result.ID
	app.AppSlug = result.Slug
	app.ClientID = result.ClientID
	app.PrivateKey = result.PEM
	app.WebhookSecret = result.WebhookSecret
	return app, nil
}

// RequireRepository makes uncovered installation access a permission failure
// before a monitor operation reaches a repository endpoint.
func (c *AppClient) RequireRepository(ctx context.Context, workspace, token, slug string) error {
	repos, err := c.coveredRepositories(ctx, workspace, token)
	if err != nil {
		if ErrorCategory(err) == ForgePermission {
			return AppRepositoryPermission(workspace, slug)
		}
		return err
	}
	if !repos[strings.ToLower(slug)] {
		return AppRepositoryPermission(workspace, slug)
	}
	return nil
}
