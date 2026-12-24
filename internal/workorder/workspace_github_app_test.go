package workorder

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
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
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
	s := &Service{Store: st, WorkspaceGitHubApps: st, GitHubApps: client}
	resolve := func(c context.Context, repo string) (context.Context, error) { return s.workspaceForgeContext(c, repo) }
	forgeCtx, e := resolve(ctx, "org/repo")
	if e != nil {
		t.Fatal(e)
	}
	_, err = github.PullRequestFiles(forgeCtx, "org/repo", 1)

	if err != nil {
		t.Fatal(err)
	}
	if forgeCalls != 1 {
		t.Fatal("forge act was not executed")
	}
	if _, err = resolve(store.WithActor(context.Background(), store.SystemActor()), "org/repo"); github.ErrorCategory(err) != github.ForgePermission {
		t.Fatal("implicit workspace accepted")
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

const (
	workAccessToken    = "opaque-work-access-token"
	workAccessResponse = "opaque-work-access-response"
	workAccessMint     = "POST /app/installations/12/access_tokens"
	workAccessList     = "GET /installation/repositories"
)

// workAccess is GitHub and the stored App of one service test. It records each
// request in order, and refuse names a request that it answers with 403.
type workAccess struct {
	store.WorkspaceGitHubAppStore
	key       string
	workspace string
	connected bool
	// broken fails every read of the stored App.
	broken   error
	covered  string
	refuse   string
	refused  int
	requests []string
}

func (g *workAccess) GetWorkspaceGitHubAppStatus(context.Context, string) (core.WorkspaceGitHubAppStatus, error) {
	return core.WorkspaceGitHubAppStatus{Connected: g.connected}, g.broken
}

func (g *workAccess) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	if g.broken != nil {
		return core.WorkspaceGitHubAppCredential{}, g.broken
	}
	if !g.connected {
		return core.WorkspaceGitHubAppCredential{}, errors.New(workAccessResponse)
	}
	return core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: g.workspace, AppID: 41, InstallationID: 12}, PrivateKey: g.key}, nil
}

func (g *workAccess) take() []string {
	requests := g.requests
	g.requests = nil
	return requests
}

// newWorkAccess gives s an App whose installation covers slug, and answers
// every GitHub request of the test.
func newWorkAccess(t *testing.T, s *Service, workspace, slug string) *workAccess {
	t.Helper()
	t.Setenv("GH_TOKEN", "host-token-must-not-be-used")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &workAccess{key: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), workspace: workspace, connected: true, covered: slug}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = appTestTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		request := r.Method + " " + r.URL.Path
		g.requests = append(g.requests, request)
		repository := "/repos/" + slug
		switch path := r.URL.Path; {
		case request == g.refuse:
			g.refused++
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `{"message":%q,"token":%q}`, workAccessResponse, workAccessToken)
		case request == workAccessMint:
			_ = json.NewEncoder(w).Encode(map[string]any{"token": workAccessToken, "expires_at": time.Now().Add(30 * time.Minute)})
		case r.Header.Get("Authorization") != "Bearer "+workAccessToken:
			t.Errorf("%s lacks the App's token", request)
		case request == workAccessList:
			fmt.Fprintf(w, `{"repositories":[{"full_name":%q}]}`, g.covered)
		case path == repository+"/pulls":
			fmt.Fprint(w, `[{"number":7,"state":"open"}]`)
		case path == repository+"/pulls/7":
			fmt.Fprintf(w, `{"number":7,"html_url":"https://github.com/%s/pull/7","state":"open","body":"Description","head":{"sha":"approved-head"},"base":{"sha":"base"}}`, slug)
		case strings.HasPrefix(path, repository+"/compare/") && strings.Contains(r.Header.Get("Accept"), "diff"):
			fmt.Fprint(w, "diff --git a/a.go b/a.go\n+change\n")
		case strings.HasPrefix(path, repository+"/compare/"):
			fmt.Fprint(w, `{"status":"ahead","ahead_by":1,"behind_by":0,"files":[],"total_commits":1,"merge_base_commit":{"sha":"base"}}`)
		case strings.HasPrefix(path, repository+"/git/ref/heads/"):
			fmt.Fprintf(w, `{"object":{"type":"commit","sha":%q}}`, strings.Repeat("c", 40))
		default:
			t.Errorf("unexpected GitHub request %s", request)
		}
		response := w.Result()
		response.Request = r
		return response, nil
	})
	s.GitHubApps, s.WorkspaceGitHubApps = &github.AppClient{}, g
	return g
}

func workAccessText(workspace, repository string) string {
	return "workspace " + workspace + " GitHub App is missing, revoked, suspended, or lacks access to repository " + repository + "; connect the GitHub App in workspace settings"
}

// workDenials are the two ways an App lacks access, with the requests that show
// each.
var workDenials = map[string]struct {
	deny     func(*workAccess)
	requests []string
}{
	"no App":                  {func(g *workAccess) { g.connected = false }, nil},
	"an uncovered repository": {func(g *workAccess) { g.covered = "acme/other" }, []string{workAccessMint, workAccessList}},
}

// TestWorkOrderAppPaths: every work-order act on a repository names it when the
// App gives no access, and asks its endpoint nothing. The same act then reaches
// its endpoint.
func TestWorkOrderAppPaths(t *testing.T) {
	const slug = "acme/rocket"
	for _, act := range []struct {
		name     string
		run      func(context.Context, *Service) error
		endpoint string
	}{
		{"reviewDiffBetween", func(ctx context.Context, s *Service) error {
			_, err := s.reviewDiffBetween(ctx, slug, "base", "head")
			return err
		}, "GET /repos/acme/rocket/compare/base...head"},
		{"reviewPRDescription", func(ctx context.Context, s *Service) error {
			_, err := s.reviewPRDescription(ctx, slug, "conveyor/task")
			return err
		}, "GET /repos/acme/rocket/pulls"},
		{"ensureCrateBranch", func(ctx context.Context, s *Service) error {
			_, err := s.ensureCrateBranch(ctx, slug, "crate/spring", "main")
			return err
		}, "GET /repos/acme/rocket/git/ref/heads/crate/spring"},
		{"cachedReviewDiff", func(ctx context.Context, s *Service) error {
			_, err := s.cachedReviewDiff(ctx, slug, "base", "head")
			return err
		}, "GET /repos/acme/rocket/compare/base...head"},
		{"submissionAncestry", func(ctx context.Context, s *Service) error {
			_, err := s.submissionAncestry(ctx, slug, "base", "head")
			return err
		}, "GET /repos/acme/rocket/compare/base...head"},
	} {
		t.Run(act.name, func(t *testing.T) {
			s := &Service{}
			g := newWorkAccess(t, s, "acme-space", slug)
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "acme-space")
			denied := func(label string, ctx context.Context, workspace string, want ...string) {
				t.Helper()
				err := act.run(ctx, s)
				if err == nil || err.Error() != workAccessText(workspace, slug) || github.ErrorCategory(err) != github.ForgePermission {
					t.Fatalf("%s: category=%q\n got %v\nwant %s", label, github.ErrorCategory(err), err, workAccessText(workspace, slug))
				}
				if got := g.take(); !slices.Equal(got, want) {
					t.Fatalf("%s: requests %q, want %q", label, got, want)
				}
			}
			for name, tc := range workDenials {
				s.GitHubApps = &github.AppClient{}
				tc.deny(g)
				denied(name, ctx, "acme-space", tc.requests...)
				g.connected, g.covered = true, slug
			}
			denied("no workspace", store.WithActor(t.Context(), store.SystemActor()), "")
			// A failed read of the App is no refusal of GitHub, and its text
			// shows nothing of the store.
			g.broken = errors.New(workAccessResponse)
			if err := act.run(ctx, s); !errors.Is(err, g.broken) || github.ErrorCategory(err) != "" || strings.Contains(err.Error(), workAccessResponse) || !strings.Contains(err.Error(), "Conveyor could not read the GitHub App settings of the workspace") {
				t.Fatalf("failed read: category=%q err=%v", github.ErrorCategory(err), err)
			}
			if got := g.take(); len(got) != 0 {
				t.Fatalf("failed read: requests %q, want none", got)
			}
			g.broken = nil
			s.GitHubApps = &github.AppClient{}
			if err := act.run(ctx, s); err != nil {
				t.Fatalf("with access: %v after %q", err, g.requests)
			}
			if got := g.take(); len(got) < 3 || !slices.Equal(got[:3], []string{workAccessMint, workAccessList, act.endpoint}) {
				t.Fatalf("with access: requests %q, want %s after the coverage read", got, act.endpoint)
			}
			// A comparison that is already kept is still not served without
			// access.
			g.covered = "acme/other"
			denied("access lost again", ctx, "acme-space", workAccessList)
		})
	}

	// A refused claim names the repository behind its own first sentence, and one
	// person's step repairs it. A refusal by GitHub's endpoint keeps the text and
	// the step it has.
	const ownStep = "Claim the order again. If that fails too, ask the operator to check the GitHub connection of the workspace."
	for _, claim := range []struct {
		name, code, first, endpoint string
		stage                       core.Stage
		step                        core.RefusalStep
	}{
		{"review", "review_diff_unavailable", "Conveyor could not read the review diff of work order access-review-1 from GitHub.", "GET /repos/acme/app/compare/base...head", core.StageReview,
			core.RefusalStep{Actor: core.RefusalThisAgent, Text: ownStep, Tool: `claim_work_order({"work_order_id":"access-review-1"})`}},
		{"crate", "crate_branch_unavailable", "Conveyor could not make crate branch crate/spring on acme/app.", "GET /repos/acme/app/git/ref/heads/crate/spring", core.StageImplement,
			core.RefusalStep{Actor: core.RefusalOperator, Text: "Check crate branch crate/spring and the access of Conveyor to acme/app."}},
	} {
		denials := map[string]func(*workAccess){"a refused endpoint": func(g *workAccess) { g.refuse = claim.endpoint }}
		for name, tc := range workDenials {
			denials[name] = tc.deny
		}
		for name, deny := range denials {
			t.Run("claims/"+claim.name+"/"+name, func(t *testing.T) {
				f := newCrateBranchClaimFixture(t)
				f.svc.EnsureBranch, f.svc.ReviewDiffBetween = nil, nil
				g := newWorkAccess(t, f.svc, "demo", "acme/app")
				crate, base := "", "main"
				if claim.stage == core.StageImplement {
					crate, base = f.withBr.ID, "crate/spring"
				}
				id := f.order("access", crate, base, claim.stage)
				order, err := f.st.GetWorkOrder(f.ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				events, err := f.st.ListEvents(f.ctx, "access")
				if err != nil {
					t.Fatal(err)
				}
				deny(g)
				_, err = f.claim(id)
				want := core.RefusalBody{Error: claim.code, Message: claim.first, Unchanged: store.OpClaim.Unchanged(), NextStep: &claim.step}
				if name != "a refused endpoint" {
					want.Message += " " + workAccessText("demo", "acme/app") + "."
					want.NextStep = &core.RefusalStep{Actor: core.RefusalOperator, Text: "Connect the GitHub App in workspace settings."}
				}
				var refusal *core.Refusal
				if !errors.As(err, &refusal) || !errors.Is(err, store.ErrRefusal) || github.ErrorCategory(err) != github.ForgePermission {
					t.Fatalf("category=%q err=%v", github.ErrorCategory(err), err)
				}
				body := refusal.Body()
				if !reflect.DeepEqual(body, want) {
					t.Fatalf("refusal\n got %+v %+v\nwant %+v %+v", body, body.NextStep, want, want.NextStep)
				}
				text := want.Message + " " + want.Unchanged + " Next: " + want.NextStep.Actor.Words() + ": " + want.NextStep.Text
				if !strings.HasPrefix(body.CommandText(), text) || !strings.HasPrefix(body.ToolText(""), claim.code+": "+text) {
					t.Fatalf("texts\n got %q\n and %q\nwant %q", body.CommandText(), body.ToolText(""), text)
				}
				for _, shown := range []string{err.Error(), body.CommandText(), body.ToolText("")} {
					if strings.Contains(shown, workAccessToken) || strings.Contains(shown, workAccessResponse) {
						t.Fatalf("a token or a GitHub response is in %q", shown)
					}
				}
				if got := g.take(); slices.Contains(got, claim.endpoint) != (g.refused > 0) || (g.refused > 0) != (name == "a refused endpoint") {
					t.Fatalf("requests %q, refused %d", got, g.refused)
				}
				after, err := f.st.GetWorkOrder(f.ctx, id)
				if err != nil || !reflect.DeepEqual(after, order) {
					t.Fatalf("the refusal changed the order: err=%v\nbefore %+v\n after %+v", err, order, after)
				}
				if now, err := f.st.ListEvents(f.ctx, "access"); err != nil || !reflect.DeepEqual(now, events) {
					t.Fatalf("the refusal changed the history: err=%v", err)
				}
				g.connected, g.covered, g.refuse = true, "acme/app", ""
				if claimed, err := f.claim(id); err != nil || claimed.State != core.WorkOrderClaimed {
					t.Fatalf("with access: state=%s err=%v", claimed.State, err)
				}
				if got := g.take(); !slices.Contains(got, claim.endpoint) {
					t.Fatalf("with access: requests %q", got)
				}
			})
		}
	}
}

// TestRetryAppAccess: a retried review round names the configured repository,
// not its alias, when the App gives no access. The refusal starts no round, and
// the same request starts it once access is back.
func TestRetryAppAccess(t *testing.T) {
	for name, tc := range workDenials {
		t.Run(name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			task := core.Task{ID: "retry-access", Workspace: "demo", Repo: "app", Branch: "conveyor/task-retry-access", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			id := task.ID + "-review-1"
			if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}); err != nil {
				t.Fatal(err)
			}
			if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageReview, State: core.WorkOrderQueued, ExecutionDeadline: time.Now().Add(-time.Minute), ReviewRound: 1, ReviewSeat: 1}); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 7, "head_sha": "approved-head"})}); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour, Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/rocket"}},
				Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, TimeoutText: "45m"}}}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}
			s := &Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
			g := newWorkAccess(t, s, "demo", "acme/rocket")
			orders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			events, err := st.ListEvents(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			tc.deny(g)
			result, err := s.RetryReviewRound(ctx, task.ID, "retry-access-1", "reviewer timed out")
			if err == nil || err.Error() != workAccessText("demo", "acme/rocket") || !errors.Is(err, store.ErrRefusal) || github.ErrorCategory(err) != github.ForgePermission || result.NewRound != 0 {
				t.Fatalf("result=%+v category=%q err=%v", result, github.ErrorCategory(err), err)
			}
			if got := g.take(); !slices.Equal(got, tc.requests) {
				t.Fatalf("requests %q, want %q", got, tc.requests)
			}
			afterOrders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			afterEvents, err := st.ListEvents(ctx, task.ID)
			if err != nil || !reflect.DeepEqual(afterEvents, events) || !reflect.DeepEqual(afterOrders, orders) {
				t.Fatalf("the refusal changed the round: err=%v orders %+v", err, afterOrders)
			}
			g.connected, g.covered = true, "acme/rocket"
			result, err = s.RetryReviewRound(ctx, task.ID, "retry-access-1", "reviewer timed out")
			if err != nil || result.NewRound != 2 || result.PRHead != "approved-head" || len(result.WorkOrders) != 1 {
				t.Fatalf("with access: result=%+v err=%v", result, err)
			}
			if got := g.take(); !slices.Contains(got, "GET /repos/acme/rocket/pulls") {
				t.Fatalf("with access: requests %q", got)
			}
		})
	}
}
