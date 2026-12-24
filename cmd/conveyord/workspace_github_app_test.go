package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type appTestTransport func(*http.Request) (*http.Response, error)

func (f appTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestWorkspaceGitHubAppResolverUsesInstallationIdentity(t *testing.T) {
	t.Setenv("GH_TOKEN", "host-token-must-not-be-used")
	t.Setenv("PATH", t.TempDir())
	st := store.NewVolatileBackend()
	defer st.Close()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", GitHub: "org/repo"}}}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-test", ClientID: "client"}, PrivateKey: private}
	if _, err = st.StoreWorkspaceGitHubApp(ctx, "demo", app); err != nil {
		t.Fatal(err)
	}
	if _, err = st.RecordWorkspaceGitHubAppInstallation(ctx, "demo", 41, 12, "org"); err != nil {
		t.Fatal(err)
	}
	var forgeCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/12":
			fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"org"}}`)
		case "/app/installations/12/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "resolver-installation-secret", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)})
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"org/repo"}]}`)
		case "/repos/org/repo/pulls/1/files":
			forgeCalls++
			if r.Header.Get("Authorization") != "Bearer resolver-installation-secret" {
				t.Error("forge act did not authenticate with minted token")
			}
			fmt.Fprint(w, `[{"filename":"README.md"}]`)
		default:
			t.Errorf("unexpected GitHub endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := github.NewAppClient(server.Client(), server.URL)
	originalRunner := client.Runner
	client.Runner = func(token, identity string) github.AppRunner {
		if identity != "workspace demo GitHub App" {
			t.Error("wrong identity attribution")
		}
		return originalRunner(token, identity)
	}
	originalTransport := http.DefaultTransport
	http.DefaultTransport = appTestTransport(func(r *http.Request) (*http.Response, error) {
		cloned := r.Clone(r.Context())
		u := *r.URL
		if u.Host == "api.github.com" {
			u.Scheme = "http"
			u.Host = strings.TrimPrefix(server.URL, "http://")
		}
		cloned.URL = &u
		return originalTransport.RoundTrip(cloned)
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	resolve := func(c context.Context, repo string) (context.Context, error) {
		workspace, _ := store.WorkspaceFromContext(c)
		_, e := workspaceMonitorGitHubRunner(c, st, workspace, repo, client)
		return c, e
	}
	run, e := workspaceMonitorGitHubRunner(ctx, st, "demo", "org/repo", client)
	if e != nil {
		t.Fatal(e)
	}
	_, err = run(ctx, "api", "/repos/org/repo/pulls/1/files")

	if err != nil {
		t.Fatal(err)
	}
	if forgeCalls != 1 {
		t.Fatal("forge act was not executed")
	}
	if _, err = resolve(store.WithActor(context.Background(), store.SystemActor()), "org/repo"); github.ErrorCategory(err) != github.ForgePermission {
		t.Fatal("implicit workspace accepted")
	}
	// The token cache is warm here. A caller that names demo outside demo's
	// scope still gets no runner, and the caller in scope keeps its own.
	for name, tc := range map[string]struct {
		scope   context.Context
		refusal error
	}{
		"missing binding": {store.WithWorkspace(ctx, ""), store.ErrWorkspaceRequired},
		"foreign binding": {store.WithWorkspace(ctx, "other"), store.ErrNotFound},
	} {
		if runner, err := workspaceMonitorGitHubRunner(tc.scope, st, "demo", "org/repo", client); !errors.Is(err, tc.refusal) || runner != nil {
			t.Fatalf("%s: runner=%v err=%v, want the store's refusal %v", name, runner != nil, err, tc.refusal)
		}
	}
	if runner, err := workspaceMonitorGitHubRunner(ctx, st, "demo", "org/repo", client); err != nil || runner == nil {
		t.Fatalf("matching binding after the refusals: err=%v", err)
	}
	if _, err = resolve(ctx, "org/uncovered"); github.ErrorCategory(err) != github.ForgePermission {
		t.Fatal("uncovered repository accepted")
	}
	if err = st.DeleteWorkspaceGitHubApp(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if _, err = resolve(ctx, "org/repo"); github.ErrorCategory(err) != github.ForgePermission {
		t.Fatal("deleted app fell back to cache or legacy token")
	}
	events, err := st.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "resolver-installation-secret") || strings.Contains(string(raw), private) {
		t.Fatal("forge credential in event")
	}
}

// monitorAccessStore is an App store that a test disconnects.
type monitorAccessStore struct {
	app core.WorkspaceGitHubAppCredential
	err error
}

func (s *monitorAccessStore) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	return s.app, s.err
}

// TestMonitorAppAccess: the monitor of a repository names it when the App gives
// no access, and gets no runner. Another failure names none. The same monitor
// gets its runner once access is back.
func TestMonitorAppAccess(t *testing.T) {
	const denied = "workspace acme-space GitHub App is missing, revoked, suspended, or lacks access to repository acme/rocket; connect the GitHub App in workspace settings"
	const token, response = "opaque-monitor-token", "opaque-monitor-response"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	connected := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: "acme-space", AppID: 41, InstallationID: 12},
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	for name, tc := range map[string]struct {
		app      core.WorkspaceGitHubAppCredential
		status   int
		covered  string
		category github.ForgeErrorCategory
		want     string
		requests int
	}{
		"no App":                  {core.WorkspaceGitHubAppCredential{}, 0, "acme/rocket", github.ForgePermission, denied, 0},
		"a refused token":         {connected, http.StatusUnauthorized, "acme/rocket", github.ForgePermission, denied, 1},
		"an uncovered repository": {connected, 0, "acme/other", github.ForgePermission, denied, 2},
		"a server error":          {connected, http.StatusBadGateway, "acme/rocket", github.ForgeStatus, "GitHub App request failed: GitHub error status", 1},
	} {
		t.Run(name, func(t *testing.T) {
			status, covered, requests := tc.status, tc.covered, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				switch {
				case r.URL.Path == "/app/installations/12/access_tokens" && status != 0:
					w.WriteHeader(status)
					fmt.Fprintf(w, `{"message":%q,"token":%q}`, response, token)
				case r.URL.Path == "/app/installations/12/access_tokens":
					_ = json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_at": time.Now().Add(30 * time.Minute)})
				case r.URL.Path == "/installation/repositories":
					fmt.Fprintf(w, `{"repositories":[{"full_name":%q}]}`, covered)
				default:
					t.Errorf("unexpected GitHub endpoint %s", r.URL.Path)
				}
			}))
			defer server.Close()
			st := &monitorAccessStore{app: tc.app}
			client := github.NewAppClient(server.Client(), server.URL)
			runner, err := workspaceMonitorGitHubRunner(t.Context(), st, "acme-space", "acme/rocket", client)
			if runner != nil || err == nil || err.Error() != tc.want || github.ErrorCategory(err) != tc.category {
				t.Fatalf("runner=%t category=%q\n got %v\nwant %s", runner != nil, github.ErrorCategory(err), err, tc.want)
			}
			if requests < tc.requests || tc.requests == 0 && requests != 0 {
				t.Fatalf("GitHub requests=%d, want %d", requests, tc.requests)
			}
			st.app, status, covered = connected, 0, "acme/rocket"
			if runner, err = workspaceMonitorGitHubRunner(t.Context(), st, "acme-space", "acme/rocket", client); err != nil || runner == nil {
				t.Fatalf("with access: runner=%t err=%v", runner != nil, err)
			}
		})
	}
}
