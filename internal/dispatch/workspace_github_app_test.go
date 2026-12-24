package dispatch

import (
	"bytes"
	"cmp"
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
	"slices"
	"strconv"
	"strings"
	"sync"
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
		case "/repos/org/repo/compare/base-sha...named-head":
			if r.Header.Get("Authorization") != "Bearer resolver-installation-secret" {
				t.Error("compare missing workspace app credential")
			}
			if strings.Contains(r.Header.Get("Accept"), ".diff") {
				fmt.Fprint(w, "diff --git a/internal/change.go b/internal/change.go\n+change\n")
				return
			}
			if r.URL.Query().Get("page") != "1" {
				t.Error("compare files paginated")
			}
			fmt.Fprint(w, `{"files":[{"filename":"internal/change.go"}],"total_commits":1000}`)
		case "/repos/org/repo/pulls/12/merge":
			if r.Method != http.MethodPut || r.Header.Get("Authorization") != "Bearer resolver-installation-secret" {
				t.Error("merge did not authenticate with the App")
			}
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload["commit_message"] != "Approved-by: Approving Operator <approver@example.com>" {
				t.Errorf("merge message=%v", payload["commit_message"])
			}
			fmt.Fprint(w, `{"merged":true}`)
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
	d := New(st, cfg, nil)
	d.GitHubApps = client
	resolve := func(c context.Context, repo string) (context.Context, error) { return d.workspaceForgeContext(c, repo) }
	_, err = d.ListPullRequestFiles(ctx, "org/repo", 1)

	if err != nil {
		t.Fatal(err)
	}
	if forgeCalls != 1 {
		t.Fatal("forge act was not executed")
	}
	task := core.Task{ID: "compare-governance", Workspace: "demo", Repo: "repo", Branch: "mutable-branch", BaseBranch: "base-sha", ReviewedHeadSHA: "named-head", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "compare-design", Title: "Compare", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Compare\n\n```conveyor:governs\n- repo: repo\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	paths, err := d.ReviewChangedPaths(ctx, cfg, task)
	if err != nil || len(paths) != 1 || paths[0] != "internal/change.go" {
		t.Fatalf("compare paths=%v err=%v", paths, err)
	}
	attached, err := st.AttachSubmissionGovernance(ctx, task.ID, task.Repo, paths, store.SubmissionGovernanceAttribution{})
	if err != nil || len(attached.Attached) != 1 || attached.Attached[0].ID != design.ID {
		t.Fatalf("compare governance=%+v err=%v", attached, err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"base_sha": "base-sha", "head_sha": "named-head"})}); err != nil {
		t.Fatal(err)
	}
	// Mutating the task's branch/base/head projections cannot change review input.
	task.BaseBranch, task.ReviewedHeadSHA = "moved-base", "moved-head"
	diff, err := d.ReviewDiff(ctx, cfg, task)
	if err != nil || !strings.Contains(diff, "+change") {
		t.Fatalf("diff=%q err=%v", diff, err)
	}
	if _, err = resolve(store.WithActor(context.Background(), store.SystemActor()), "org/repo"); github.ErrorCategory(err) != github.ForgePermission {
		t.Fatal("implicit workspace accepted")
	}
	if _, err = resolve(ctx, "org/uncovered"); github.ErrorCategory(err) != github.ForgePermission {
		t.Fatal("uncovered repository accepted")
	}
	mergeTask := core.Task{ID: "app-merge", Workspace: "demo", Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-app-merge", State: core.TaskApproved, MergeApproval: true, ReviewedHeadSHA: "head", ApprovedHeadSHA: "head", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, mergeTask); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: mergeTask.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
		t.Fatal(err)
	}
	d.Store = mergeIdentityStore{st}
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		views++
		return github.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", Merged: views > 1, HeadSHA: "head"}, nil
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, mergeTask); err != nil {
		t.Fatal(err)
	}
	mergeEvents, err := st.ListEvents(ctx, mergeTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range mergeEvents {
		if event.Kind != "merge.confirmed" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		found = payload["forge_author_class"] == "workspace" && payload["approving_operator_user_id"] == "usr-approver" && payload["approving_operator_display_name"] == "Approving Operator"
	}
	if !found {
		t.Fatal("merge confirmation omitted the approving operator")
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

const (
	appAccessToken = "opaque-app-access-token"
	appAccessBody  = "opaque-app-access-response"
	appAccessMint  = "POST /app/installations/12/access_tokens"
	appAccessList  = "GET /installation/repositories"
)

// appAccessText is the text of missing App access, written out here so that no
// test takes it from the code under test.
func appAccessText(workspace, repository string) string {
	return "workspace " + workspace + " GitHub App is missing, revoked, suspended, or lacks access to repository " + repository + "; connect the GitHub App in workspace settings"
}

var appAccessKey = sync.OnceValues(func() (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), nil
})

// appAccessGitHub is GitHub and the stored App of one test. Each request is
// recorded in order. fail answers a request with a failure instead, and its
// body holds the token and a response sentinel that no text may show. A lost
// request gets no answer.
type appAccessGitHub struct {
	store.WorkspaceGitHubAppStore
	key       string
	workspace string
	connected bool
	// broken fails every read of the stored App.
	broken   error
	covered  []string
	pages    int
	issues   map[string]string
	fail     map[string]func(http.ResponseWriter)
	lost     map[string]bool
	served   int
	requests []string
}

func (g *appAccessGitHub) GetWorkspaceGitHubAppStatus(context.Context, string) (core.WorkspaceGitHubAppStatus, error) {
	return core.WorkspaceGitHubAppStatus{Connected: g.connected}, g.broken
}

func (g *appAccessGitHub) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	if g.broken != nil {
		return core.WorkspaceGitHubAppCredential{}, g.broken
	}
	if !g.connected {
		return core.WorkspaceGitHubAppCredential{}, errors.New(appAccessBody)
	}
	return core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: g.workspace, AppID: 41, InstallationID: 12}, PrivateKey: g.key}, nil
}

func (g *appAccessGitHub) answer(w http.ResponseWriter, r *http.Request) {
	request := r.Method + " " + r.URL.Path
	g.requests = append(g.requests, request)
	if fail := g.fail[request]; fail != nil {
		g.served++
		fail(w)
		return
	}
	if request == appAccessMint {
		_ = json.NewEncoder(w).Encode(map[string]any{"token": appAccessToken, "expires_at": time.Now().Add(30 * time.Minute)})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+appAccessToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if request == appAccessList {
		// The covered repositories are on the last page.
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		repos := []map[string]string{}
		if page = max(page, 1); page < g.pages {
			w.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/installation/repositories?per_page=100&page=%d>; rel="next"`, page+1))
		} else {
			for _, name := range g.covered {
				repos = append(repos, map[string]string{"full_name": name})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"repositories": repos})
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/repos/"), "/", 3)
	if len(parts) < 3 {
		w.WriteHeader(http.StatusTeapot)
		return
	}
	pull := `{"number":7,"html_url":"https://github.com/x/y/pull/7","state":"open","mergeable":true,"head":{"sha":"head-sha","ref":"conveyor/task-access"},"base":{"sha":"base-sha","ref":"main"}}`
	switch rest := parts[2]; {
	case r.Method == http.MethodGet && rest == "issues":
		fmt.Fprint(w, cmp.Or(g.issues[parts[0]+"/"+parts[1]], "[]"))
	case r.Method == http.MethodGet && strings.HasSuffix(rest, "/comments"):
		fmt.Fprint(w, `[]`)
	case strings.HasPrefix(rest, "issues"):
		fmt.Fprint(w, `{"number":3,"html_url":"https://github.com/x/y/issues/3","state":"open","id":9}`)
	case rest == "pulls":
		fmt.Fprint(w, "["+pull+"]")
	case rest == "pulls/7":
		fmt.Fprint(w, pull)
	case strings.HasSuffix(rest, "/files"):
		fmt.Fprint(w, `[{"filename":"internal/change.go"}]`)
	case strings.HasPrefix(rest, "compare/") && strings.Contains(r.Header.Get("Accept"), "diff"):
		fmt.Fprint(w, "diff --git a/internal/change.go b/internal/change.go\n+change\n")
	case strings.HasPrefix(rest, "compare/"+strings.Repeat("c", 40)):
		// The two compared heads change different files.
		fmt.Fprintf(w, `{"base_commit":{"sha":%[1]q},"merge_base_commit":{"sha":%[1]q},"files":[{"filename":%[2]q,"status":"modified","additions":1,"deletions":0,"changes":1}]}`, strings.Repeat("c", 40), "internal/"+rest[len(rest)-1:]+".go")
	case strings.HasPrefix(rest, "git/ref/heads/"):
		fmt.Fprintf(w, `{"object":{"type":"commit","sha":%q}}`, strings.Repeat("c", 40))
	case strings.HasSuffix(rest, "/update-branch"):
		w.WriteHeader(http.StatusAccepted)
	case strings.HasPrefix(rest, "compare/"):
		fmt.Fprint(w, `{"status":"ahead","files":[{"filename":"internal/change.go"}],"total_commits":1,"merge_base_commit":{"sha":"base-sha"}}`)
	case strings.HasSuffix(rest, "/check-runs"):
		fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
	case strings.HasSuffix(rest, "/status"):
		fmt.Fprint(w, `{"state":"success","statuses":[]}`)
	default:
		fmt.Fprint(w, `{}`)
	}
}

func (g *appAccessGitHub) take() []string {
	requests := g.requests
	g.requests = nil
	return requests
}

// newAppAccess returns a dispatcher whose every GitHub call goes to the fake.
// The repository alias differs from the slug, so a text that shows the alias
// fails.
func newAppAccess(t *testing.T, st store.Store, workspace string, repos ...config.Repo) (*appAccessGitHub, *Dispatcher, context.Context) {
	t.Helper()
	t.Setenv("GH_TOKEN", "host-token-must-not-be-used")
	key, err := appAccessKey()
	if err != nil {
		t.Fatal(err)
	}
	g := &appAccessGitHub{key: key, workspace: workspace, connected: true, issues: map[string]string{}, fail: map[string]func(http.ResponseWriter){}, lost: map[string]bool{}}
	for _, repo := range repos {
		g.covered = append(g.covered, repo.GitHub)
	}
	original := http.DefaultTransport
	http.DefaultTransport = appTestTransport(func(r *http.Request) (*http.Response, error) {
		if request := r.Method + " " + r.URL.Path; g.lost[request] {
			g.served++
			g.requests = append(g.requests, request)
			return nil, errors.New(appAccessBody)
		}
		w := httptest.NewRecorder()
		g.answer(w, r)
		response := w.Result()
		response.Request = r
		return response, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	d := New(st, &config.Config{Workspace: workspace, Repos: repos}, nil)
	d.ReadCommitChecks = realCommitChecksReader(d)
	d.GitHubApps, d.WorkspaceGitHubApps = &github.AppClient{}, g
	return g, d, store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
}

func appAccessStatus(status int, header map[string]string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for name, value := range header {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": appAccessBody, "token": appAccessToken})
	}
}

func requireNoAppAccessSecret(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{appAccessToken, appAccessBody, "BEGIN RSA", "host-token-must-not-be-used"} {
		if strings.Contains(text, secret) {
			t.Fatalf("a token or a GitHub response is in %q", text)
		}
	}
}

// TestDispatcherAppPaths: every dispatcher act on a repository names it when
// the App gives no access, and asks its endpoint nothing. The same act then
// reaches its endpoint with the App's token.
func TestDispatcherAppPaths(t *testing.T) {
	const slug = "acme/rocket"
	repo := config.Repo{Name: "alias", GitHub: slug, Base: "main"}
	task := core.Task{ID: "access", Workspace: "acme-space", Repo: "alias", Branch: "conveyor/task-access", BaseBranch: "base-sha", ReviewedHeadSHA: "head-sha", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	for _, act := range []struct {
		name     string
		run      func(context.Context, *Dispatcher) error
		endpoint string
	}{
		{"SubmissionPR", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.SubmissionPR(ctx, slug, task.Branch)
			return err
		}, "GET /repos/acme/rocket/pulls"},
		{"ReviewChangedPaths", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.ReviewChangedPaths(ctx, d.Cfg, task)
			return err
		}, "GET /repos/acme/rocket/compare/base-sha...head-sha"},
		{"ReviewDiff", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.ReviewDiff(ctx, d.Cfg, task)
			return err
		}, "GET /repos/acme/rocket/compare/base-sha...head-sha"},
		{"PublishIssue", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.PublishIssue(ctx, github.IssuePublication{Repo: slug, TaskID: task.ID, Title: "Title", ApprovedSpec: "Plan", SpecVersion: 1, SourceIssueNumber: 3})
			return err
		}, "GET /repos/acme/rocket/issues/3"},
		{"PublishReview", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.PublishReview(ctx, github.ReviewPublication{Repo: slug, Branch: task.Branch, TaskID: task.ID, ReviewWorkOrderID: "review-1", Verdict: "approve", ReviewedCommitSHA: "head-sha", StatusState: "success"})
			return err
		}, "GET /repos/acme/rocket/pulls"},
		{"PublishPolicyStatus", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.PublishPolicyStatus(ctx, github.PolicyStatusPublication{Repo: slug, Branch: task.Branch, HeadSHA: strings.Repeat("a", 40), State: "success"})
			return err
		}, "GET /repos/acme/rocket/pulls"},
		{"ViewPullRequest", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.ViewPullRequest(ctx, slug, task.Branch)
			return err
		}, "GET /repos/acme/rocket/pulls"},
		{"IsCleanBaseRebase", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.IsCleanBaseRebase(ctx, slug, "main", strings.Repeat("a", 40), strings.Repeat("b", 40))
			return err
		}, "GET /repos/acme/rocket/git/ref/heads/main"},
		{"UpdatePullRequestBranch", func(ctx context.Context, d *Dispatcher) error {
			return d.UpdatePullRequestBranch(ctx, slug, 7, strings.Repeat("a", 40))
		}, "PUT /repos/acme/rocket/pulls/7/update-branch"},
		{"RequestMerge", func(ctx context.Context, d *Dispatcher) error { return d.RequestMerge(ctx, slug, 7) }, "PUT /repos/acme/rocket/pulls/7/merge"},
		{"DeleteBranch", func(ctx context.Context, d *Dispatcher) error { return d.DeleteBranch(ctx, slug, task.Branch) }, "DELETE /repos/acme/rocket/git/refs/heads/conveyor/task-access"},
		{"ListPullRequestFiles", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.ListPullRequestFiles(ctx, slug, 7)
			return err
		}, "GET /repos/acme/rocket/pulls/7/files"},
		{"ReadCommitChecks", func(ctx context.Context, d *Dispatcher) error {
			_, err := d.ReadCommitChecks(ctx, slug, "head-sha")
			return err
		}, "GET /repos/acme/rocket/commits/head-sha/check-runs"},
	} {
		t.Run(act.name, func(t *testing.T) {
			st := store.NewMemory()
			g, d, ctx := newAppAccess(t, st, "acme-space", repo)
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"base_sha": "base-sha", "head_sha": "head-sha"})}); err != nil {
				t.Fatal(err)
			}
			denied := func(label string, ctx context.Context, workspace string, want ...string) {
				t.Helper()
				err := act.run(ctx, d)
				if err == nil || err.Error() != appAccessText(workspace, slug) || github.ErrorCategory(err) != github.ForgePermission {
					t.Fatalf("%s: category=%q\n got %v\nwant %s", label, github.ErrorCategory(err), err, appAccessText(workspace, slug))
				}
				if got := g.take(); !slices.Equal(got, want) {
					t.Fatalf("%s: requests %q, want %q", label, got, want)
				}
			}
			g.connected = false
			denied("no App", ctx, "acme-space")
			denied("no workspace", store.WithActor(t.Context(), store.SystemActor()), "")
			g.connected, g.covered = true, []string{"acme/other"}
			denied("an uncovered repository", ctx, "acme-space", appAccessMint, appAccessList)
			// A failed read of the App is no refusal of GitHub, and its text
			// shows nothing of the store.
			g.broken = errors.New(appAccessBody)
			if err := act.run(ctx, d); !errors.Is(err, g.broken) || github.ErrorCategory(err) != "" || strings.Contains(err.Error(), appAccessBody) || !strings.Contains(err.Error(), "Conveyor could not read the GitHub App settings of the workspace") {
				t.Fatalf("failed read: category=%q err=%v", github.ErrorCategory(err), err)
			}
			if got := g.take(); len(got) != 0 {
				t.Fatalf("failed read: requests %q, want none", got)
			}
			g.broken = nil
			g.covered = []string{slug}
			if err := act.run(ctx, d); err != nil {
				t.Fatalf("with access: %v after %q", err, g.requests)
			}
			if got := g.take(); len(got) < 2 || got[0] != appAccessList || !strings.HasPrefix(got[1], act.endpoint) {
				t.Fatalf("with access: requests %q, want %s after the coverage read", got, act.endpoint)
			}
		})
	}

	// This read falls back without a word: to the paths of the whole change,
	// and then to none.
	t.Run("decisionCoveredPaths", func(t *testing.T) {
		g, d, ctx := newAppAccess(t, store.NewMemory(), "acme-space", repo)
		g.covered = nil
		if paths := d.decisionCoveredPaths(ctx, d.Cfg, task, store.ReviewScopeDelta, "delta-sha", "head-sha"); paths != nil {
			t.Fatalf("paths without access: %q", paths)
		}
		if got := g.take(); !slices.Equal(got, []string{appAccessMint, appAccessList, appAccessList}) {
			t.Fatalf("requests without access: %q", got)
		}
		g.covered = []string{slug}
		if paths := d.decisionCoveredPaths(ctx, d.Cfg, task, store.ReviewScopeDelta, "delta-sha", "head-sha"); !slices.Equal(paths, []string{"internal/change.go"}) {
			t.Fatalf("paths with access: %q", paths)
		}
		if got := g.take(); !slices.Equal(got, []string{appAccessList, "GET /repos/acme/rocket/compare/delta-sha...head-sha"}) {
			t.Fatalf("requests with access: %q", got)
		}
	})
}
