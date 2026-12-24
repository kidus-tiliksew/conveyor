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
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

func appTestKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}
func TestAppJWT(t *testing.T) {
	key, private := appTestKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	token, err := (AppCredentials{41, private}).JWT(now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatal("JWT parts")
	}
	claimsRaw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]int64
	if err = json.Unmarshal(claimsRaw, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["iat"] != now.Add(-time.Minute).Unix() || claims["exp"] != now.Add(9*time.Minute).Unix() || claims["iss"] != 41 {
		t.Fatalf("claims %v", claims)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	if err = rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatal(err)
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	if _, err = (AppCredentials{41, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))}).JWT(now); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []AppCredentials{{41, "invalid"}, {0, private}, {41, private + "extra"}} {
		if _, err := invalid.JWT(now); err == nil {
			t.Fatal("invalid key accepted")
		}
	}
}

// signedByApp reports whether credential is a JWT that this App key signed.
// Callers never print the credential.
func signedByApp(key *rsa.PublicKey, credential string) bool {
	parts := strings.Split(credential, ".")
	if len(parts) != 3 {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	return err == nil && rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) == nil
}

func TestAppManifestInstallationTokensAndCoverage(t *testing.T) {
	key, private := appTestKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	var exchanges atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app-manifests/code/conversions":
			if r.Method != "POST" || r.Header.Get("Authorization") != "" {
				t.Error("conversion credential or method")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 41, "slug": "conveyor-fixture", "client_id": "client", "pem": private})
		case "/app/installations/12/access_tokens":
			if r.Method != "POST" {
				t.Error("exchange method")
			}
			if !signedByApp(&key.PublicKey, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
				t.Error("exchange lacks JWT")
			}
			n := exchanges.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("installation-runtime-secret-%d", n), "expires_at": now.Add(time.Hour)})
		case "/installation/repositories":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer installation-runtime-secret-") {
				t.Error("listing lacks installation token")
			}
			fmt.Fprint(w, `{"repositories":[{"full_name":"Org/Repo"}]}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := &AppClient{HTTP: server.Client(), BaseURL: server.URL, Now: func() time.Time { return now }, Runner: func(token, identity string) AppRunner {
		return newRESTRunner(server.Client(), server.URL, token, identity)
	}}
	app, err := client.ConvertManifest(t.Context(), "code")
	if err != nil {
		t.Fatal(err)
	}
	app.WorkspaceID = "demo"
	app.Connected = true
	app.InstallationID = 12
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.Token(t.Context(), "demo", app); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if exchanges.Load() != 1 {
		t.Fatal("concurrent requests minted duplicate tokens")
	}
	first, err := client.Token(t.Context(), "demo", app)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.RequireRepository(t.Context(), "demo", first, "org/repo"); err != nil {
		t.Fatal(err)
	}
	if err = client.RequireRepository(t.Context(), "demo", first, "org/uncovered"); ErrorCategory(err) != ForgePermission ||
		!strings.Contains(err.Error(), "org/uncovered") || !strings.Contains(err.Error(), "workspace settings") {
		t.Fatalf("uncovered repository err=%v", err)
	}
	now = now.Add(55 * time.Minute)
	second, err := client.Token(t.Context(), "demo", app)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || exchanges.Load() != 2 {
		t.Fatal("refresh margin did not mint")
	}
	app.ConnectedAt = now
	if _, err = client.Token(t.Context(), "demo", app); err != nil {
		t.Fatal(err)
	}
	if exchanges.Load() != 3 {
		t.Fatal("replacement did not invalidate cache")
	}
	client.Invalidate("demo")
	if _, err = client.Token(t.Context(), "demo", app); err != nil {
		t.Fatal(err)
	}
	if exchanges.Load() != 4 {
		t.Fatal("disconnect invalidation ignored")
	}
	clean, _, err := redact.Text(t.Context(), nil, private+first+second)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{private, first, second} {
		if strings.Contains(clean, secret) {
			t.Fatal("live secret escaped redaction")
		}
	}
}

// TestAppPermissionAndMalformedResponses: GitHub itself refuses a token for
// another App's, a suspended or a deleted installation. Each refusal names the
// remedy and leaves no token behind, and the same client then mints normally.
func TestAppPermissionAndMalformedResponses(t *testing.T) {
	_, private := appTestKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: "demo", AppID: 41, InstallationID: 12}, PrivateKey: private}
	for _, tc := range []struct {
		name   string
		status int
		expiry time.Time
		want   ForgeErrorCategory
	}{
		{"unauthorized", 401, now.Add(time.Hour), ForgePermission},
		{"foreign app", 404, now.Add(time.Hour), ForgePermission},
		{"deleted", 404, now.Add(time.Hour), ForgePermission},
		{"suspended", 403, now.Add(time.Hour), ForgePermission},
		{"expired", 201, now, ForgeResponse},
		{"too long", 201, now.Add(2 * time.Hour), ForgeResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			healthy := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if healthy {
					w.WriteHeader(201)
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "healthy-private-token", "expires_at": now.Add(time.Hour)})
					return
				}
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "invalid-candidate-private-token", "expires_at": tc.expiry})
			}))
			defer server.Close()
			client := &AppClient{Now: func() time.Time { return now }, Runner: func(token, identity string) AppRunner {
				return newRESTRunner(server.Client(), server.URL, token, identity)
			}}
			_, err := client.Token(t.Context(), "demo", app)
			if ErrorCategory(err) != tc.want {
				t.Fatalf("category %s: %v", ErrorCategory(err), err)
			}
			if tc.want == ForgePermission && (!strings.Contains(err.Error(), "workspace demo") || !strings.Contains(err.Error(), "connect the GitHub App in workspace settings")) {
				t.Fatal("missing remedy")
			}
			if strings.Contains(err.Error(), "invalid-candidate-private-token") || strings.Contains(err.Error(), private) {
				t.Fatal("error contains secret")
			}
			// GitHub answered 201 with a token that is still live, so it is a
			// secret although Conveyor refuses to use it.
			clean, _, redactErr := redact.Text(t.Context(), nil, "invalid-candidate-private-token")
			if redactErr != nil || (tc.name == "too long" && strings.Contains(clean, "invalid-candidate-private-token")) {
				t.Fatal("a refused candidate token escaped redaction")
			}
			if len(client.cache) != 0 {
				t.Fatal("a refused mint left a cached token")
			}
			healthy = true
			token, err := client.Token(t.Context(), "demo", app)
			if err != nil || token != "healthy-private-token" || len(client.cache) != 1 {
				t.Fatalf("mint after the refusal: err=%v cached=%d", err, len(client.cache))
			}
			if mint := "POST /app/installations/12/access_tokens"; !slices.Equal(requests, []string{mint, mint}) {
				t.Fatalf("requests=%q, want two mints", requests)
			}
		})
	}
	for _, bad := range []core.WorkspaceGitHubAppCredential{{}, {WorkspaceGitHubAppStatus: app.WorkspaceGitHubAppStatus, PrivateKey: "bad"}} {
		if _, err := (&AppClient{}).Token(context.Background(), "demo", bad); ErrorCategory(err) != ForgePermission {
			t.Fatal("missing app/key category")
		}
	}
}

func TestAppRepositoryPermissionNamesRepositoryAndRemedy(t *testing.T) {
	err := AppRepositoryPermission("demo", "org/repo")
	if ErrorCategory(err) != ForgePermission {
		t.Fatalf("category=%q", ErrorCategory(err))
	}
	for _, want := range []string{"workspace demo", "org/repo", "workspace settings"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err=%q missing %q", err, want)
		}
	}
	if err = AppRepositoryPermission("demo", ""); err.Error() != AppPermission("demo").Error() || ErrorCategory(err) != ForgePermission {
		t.Fatalf("empty slug err=%v", err)
	}
	if got := AppPermission("demo").Error(); strings.Contains(got, "org/repo") || !strings.Contains(got, "workspace settings") {
		t.Fatalf("AppPermission=%q", got)
	}
}

// A failed coverage read names the repository only under the permission
// category, and it carries no GitHub response body.
func TestRequireRepositoryCoverageReadFailures(t *testing.T) {
	for _, test := range []struct {
		name     string
		failure  error
		category ForgeErrorCategory
		names    bool
	}{
		{"permission", PermissionError(errors.New("private GitHub body")), ForgePermission, true},
		{"status", StatusError(500, errors.New("private GitHub body")), ForgeStatus, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &AppClient{Runner: func(string, string) AppRunner {
				return func(context.Context, ...string) ([]byte, error) { return nil, test.failure }
			}}
			err := client.RequireRepository(t.Context(), "demo", "token", "org/repo")
			if ErrorCategory(err) != test.category || strings.Contains(err.Error(), "private GitHub body") ||
				strings.Contains(err.Error(), "org/repo") != test.names {
				t.Fatalf("err=%v category=%q", err, ErrorCategory(err))
			}
		})
	}
}

// TestAppMalformedPermissionsKeepTheTokenSecret: GitHub answered with a live
// token and permissions that Conveyor cannot read. The token is refused, and
// it is still a secret. An answer without permissions grants nothing and is
// accepted.
func TestAppMalformedPermissionsKeepTheTokenSecret(t *testing.T) {
	_, private := appTestKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: "demo", AppID: 41, InstallationID: 12}, PrivateKey: private}
	for i, c := range []struct {
		name, permissions string
		refused           bool
	}{
		{"a value that is not a string", `,"permissions":{"metadata":"read","deployments":true}`, true},
		{"not an object", `,"permissions":["deployments"]`, true},
		{"absent", ``, false},
		{"null", `,"permissions":null`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			candidate := fmt.Sprintf("opaque candidate %d of %d", i, now.UnixNano())
			hidden := func() bool {
				t.Helper()
				clean, _, err := redact.Text(t.Context(), nil, "before "+candidate+" after")
				if err != nil {
					t.Fatal(err)
				}
				return !strings.Contains(clean, candidate)
			}
			// Only its registration can make this text a secret.
			if hidden() {
				t.Fatal("the redactor hides the candidate before any answer")
			}
			answer := fmt.Sprintf(`{"token":%q,"expires_at":%q%s}`, candidate, now.Add(time.Hour).Format(time.RFC3339), c.permissions)
			mints := 0
			client := &AppClient{Now: func() time.Time { return now }, Runner: func(string, string) AppRunner {
				return func(context.Context, ...string) ([]byte, error) { mints++; return []byte(answer), nil }
			}}
			token, permissions, err := client.TokenWithPermissions(t.Context(), "demo", app)
			if !hidden() {
				t.Fatal("a live candidate token escaped redaction")
			}
			if !c.refused {
				if err != nil || token != candidate || len(permissions) != 0 || len(client.cache) != 1 || mints != 1 {
					t.Fatalf("permissions=%v cached=%d mints=%d err=%v, want a token without grants", permissions, len(client.cache), mints, err)
				}
				return
			}
			if ErrorCategory(err) != ForgeResponse || token != "" || permissions != nil || len(client.cache) != 0 || mints != 1 {
				t.Fatalf("category=%s permissions=%v cached=%d mints=%d, want a refusal and no cached token", ErrorCategory(err), permissions, len(client.cache), mints)
			}
			for _, part := range []string{candidate, "opaque", "metadata", "deployments", "read", "true", now.Add(time.Hour).Format(time.RFC3339)} {
				if strings.Contains(err.Error(), part) {
					t.Fatal("the error holds a part of the answer")
				}
			}
			answer = fmt.Sprintf(`{"token":"next-private-token","expires_at":%q,"permissions":{"deployments":"read"}}`, now.Add(time.Hour).Format(time.RFC3339))
			token, permissions, err = client.TokenWithPermissions(t.Context(), "demo", app)
			if err != nil || token != "next-private-token" || !maps.Equal(permissions, map[string]string{"deployments": "read"}) || mints != 2 {
				t.Fatalf("mint after the refusal: permissions=%v mints=%d err=%v", permissions, mints, err)
			}
		})
	}
}

// appCall is one GitHub request with the kind of credential it carried.
type appCall struct{ method, endpoint, credential string }

// TestAppMintOnlyTrace records every request of the client. The App's signed
// identity reaches the token endpoint and nothing else.
func TestAppMintOnlyTrace(t *testing.T) {
	key, private := appTestKey(t)
	now := time.Now().UTC().Truncate(time.Second)
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: "demo", AppID: 41, InstallationID: 12}, PrivateKey: private}
	const installationToken = "trace-installation-private-token"
	mintBody := fmt.Sprintf(`{"token":%q,"expires_at":%q,"permissions":{"metadata":"read","deployments":"read"}}`, installationToken, now.Add(time.Hour).Format(time.RFC3339))
	newTrace := func(mint func() ([]byte, error)) (*AppClient, func() []appCall) {
		var calls []appCall
		client := &AppClient{Now: func() time.Time { return now }, Runner: func(token, _ string) AppRunner {
			credential := "other"
			switch {
			case token == installationToken:
				credential = "installation"
			case signedByApp(&key.PublicKey, token):
				credential = "app"
			}
			return func(_ context.Context, args ...string) ([]byte, error) {
				method := "GET"
				if i := slices.Index(args, "--method"); i >= 0 {
					method = args[i+1]
				}
				endpoint, _, _ := strings.Cut(args[1], "?")
				calls = append(calls, appCall{method, endpoint, credential})
				switch endpoint {
				case "/app/installations/12/access_tokens":
					return mint()
				case "/installation/repositories":
					return []byte(`[{"repositories":[{"full_name":"Org/Repo"}]}]`), nil
				}
				return []byte(`{}`), nil
			}
		}}
		return client, func() []appCall { return calls }
	}
	mint := appCall{"POST", "/app/installations/12/access_tokens", "app"}
	list := appCall{"GET", "/installation/repositories", "installation"}
	good := func() ([]byte, error) { return []byte(mintBody), nil }

	t.Run("cold", func(t *testing.T) {
		client, calls := newTrace(good)
		token, err := client.Token(t.Context(), "demo", app)
		if err != nil {
			t.Fatal(err)
		}
		if len(calls()) == 0 {
			t.Fatal("the runner received no call")
		}
		if got := calls(); !slices.Equal(got, []appCall{mint}) {
			t.Fatalf("cold token calls=%v, want one mint", got)
		}
		repositories, err := client.Repositories(t.Context(), "demo", token)
		if err != nil || !repositories["org/repo"] {
			t.Fatalf("repositories=%v err=%v", repositories, err)
		}
		if got := calls(); !slices.Equal(got, []appCall{mint, list}) {
			t.Fatalf("calls=%v, want one mint and one listing", got)
		}
	})
	t.Run("hit", func(t *testing.T) {
		client, calls := newTrace(good)
		want := map[string]string{"metadata": "read", "deployments": "read"}
		first, permissions, err := client.TokenWithPermissions(t.Context(), "demo", app)
		if err != nil || first != installationToken || !maps.Equal(permissions, want) {
			t.Fatalf("mint: permissions=%v err=%v", permissions, err)
		}
		// Each caller owns its map, so a change reaches no later caller.
		permissions["deployments"] = "changed"
		for range 2 {
			second, again, err := client.TokenWithPermissions(t.Context(), "demo", app)
			if err != nil || second != first || !maps.Equal(again, want) {
				t.Fatalf("cache hit: permissions=%v err=%v, want %v", again, err, want)
			}
			again["metadata"] = "changed"
		}
		if got := calls(); !slices.Equal(got, []appCall{mint}) {
			t.Fatalf("calls=%v, want one mint for three reads", got)
		}
	})
	t.Run("errors", func(t *testing.T) {
		reset := now.Add(20 * time.Minute)
		detail := errors.New("private GitHub body")
		answer := func(body string, err error) func() ([]byte, error) {
			return func() ([]byte, error) { return []byte(body), err }
		}
		for _, c := range []struct {
			name string
			mint func() ([]byte, error)
			want ForgeErrorCategory
		}{
			{"permission", answer("", PermissionError(detail)), ForgePermission},
			{"rate limit", answer("", RateLimitedError(reset, detail)), ForgeRateLimited},
			{"status", answer("", StatusError(502, detail)), ForgeStatus},
			{"transport", answer("", &Error{Category: ForgeRequest, Err: detail}), ForgeRequest},
			{"unreadable", answer("{", nil), ForgeResponse},
			{"no token", answer("{}", nil), ForgeResponse},
			{"expired", answer(fmt.Sprintf(`{"token":"expired-private-token","expires_at":%q}`, now.Format(time.RFC3339)), nil), ForgeResponse},
		} {
			t.Run(c.name, func(t *testing.T) {
				next := c.mint
				client, calls := newTrace(func() ([]byte, error) { return next() })
				token, permissions, err := client.TokenWithPermissions(t.Context(), "demo", app)
				if ErrorCategory(err) != c.want || token != "" || permissions != nil || strings.Contains(err.Error(), "private") {
					t.Fatalf("category=%s, want %s", ErrorCategory(err), c.want)
				}
				if retryAt, limited := RateLimitRetryAt(err); limited != (c.want == ForgeRateLimited) || (limited && !retryAt.Equal(reset)) {
					t.Fatalf("limited=%t retry at %v, want %v", limited, retryAt, reset)
				}
				if got := calls(); !slices.Equal(got, []appCall{mint}) || len(client.cache) != 0 {
					t.Fatalf("calls=%v cached=%d, want one mint and no cached token", got, len(client.cache))
				}
				next = good
				if token, err = client.Token(t.Context(), "demo", app); err != nil || token != installationToken {
					t.Fatalf("mint after the failure: %v", err)
				}
				if got := calls(); !slices.Equal(got, []appCall{mint, mint}) {
					t.Fatalf("calls=%v, want a second mint", got)
				}
			})
		}
	})
}
