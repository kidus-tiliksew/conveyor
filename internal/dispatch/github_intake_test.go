package dispatch

import (
	"bytes"
	"context"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"gopkg.in/yaml.v3"
)

// intakeAccess is a dispatcher whose intake runs against the fake GitHub, with
// every log line and every label move recorded.
type intakeAccess struct {
	*appAccessGitHub
	d     *Dispatcher
	st    store.Store
	ctx   context.Context
	log   *bytes.Buffer
	moved []string
}

const (
	intakeRocketIssues = "GET /repos/acme/rocket/issues"
	intakeMoonIssues   = "GET /repos/acme/moon/issues"
	intakeStarIssues   = "GET /repos/acme/star/issues"
)

func newIntakeAccess(t *testing.T, repos ...config.Repo) *intakeAccess {
	t.Helper()
	st := store.NewMemory()
	g, d, ctx := newAppAccess(t, st, "acme-space", repos...)
	f := &intakeAccess{appAccessGitHub: g, d: d, st: st, ctx: ctx, log: &bytes.Buffer{}}
	for i, name := range []string{"rocket", "moon", "star"} {
		number := strconv.Itoa(i + 1)
		g.issues["acme/"+name] = `[{"number":` + number + `,"title":"Issue of ` + name + `","body":"Text","html_url":"https://github.com/acme/` + name + `/issues/` + number + `"}]`
	}
	d.MarkIssueDispatched = func(_ context.Context, repo string, number int, _ string) error {
		f.moved = append(f.moved, repo+"#"+strconv.Itoa(number))
		return nil
	}
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(f.log)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })
	return f
}

// intakeRepos are three repositories, whose aliases never show in a text, and
// one without GitHub.
func intakeRepos() []config.Repo {
	return []config.Repo{{Name: "alias-star", GitHub: "acme/star"}, {Name: "alias-local"}, {Name: "alias-rocket", GitHub: "acme/rocket"}, {Name: "alias-moon", GitHub: "acme/moon"}}
}

// pass runs one poll and returns its log lines and its GitHub requests.
func (f *intakeAccess) pass(t *testing.T) (lines, requests []string) {
	t.Helper()
	f.log.Reset()
	f.d.PollOnce(f.ctx)
	requireNoAppAccessSecret(t, f.log.String())
	if text := strings.TrimSuffix(f.log.String(), "\n"); text != "" {
		lines = strings.Split(text, "\n")
	}
	return lines, f.take()
}

func (f *intakeAccess) sources(t *testing.T) []string {
	t.Helper()
	tasks, err := f.st.ListTasksFiltered(f.ctx, store.TaskFilter{})
	if err != nil {
		t.Fatal(err)
	}
	sources := []string{}
	for _, task := range tasks {
		sources = append(sources, task.Source)
	}
	slices.Sort(sources)
	return sources
}

func (f *intakeAccess) requirePass(t *testing.T, label string, wantLines, wantRequests, wantSources []string) {
	t.Helper()
	lines, requests := f.pass(t)
	if !slices.Equal(requests, wantRequests) {
		t.Fatalf("%s: requests\n got %q\nwant %q", label, requests, wantRequests)
	}
	if !slices.Equal(lines, wantLines) {
		t.Fatalf("%s: log\n got %q\nwant %q", label, lines, wantLines)
	}
	if sources := f.sources(t); !slices.Equal(sources, wantSources) {
		t.Fatalf("%s: tasks %q, want %q", label, sources, wantSources)
	}
}

func intakeDenied(repository string) string {
	return "GitHub intake: " + appAccessText("acme-space", repository)
}

var (
	intakeAllDenied = []string{intakeDenied("acme/star"), intakeDenied("acme/rocket"), intakeDenied("acme/moon")}
	intakeAllTasks  = []string{"github:acme/moon#2", "github:acme/rocket#1", "github:acme/star#3"}
)

// TestPollAppAccess: a poll names each repository that the App does not reach,
// and still reads the others.
func TestPollAppAccess(t *testing.T) {
	t.Run("mixed", func(t *testing.T) {
		f := newIntakeAccess(t, intakeRepos()...)
		f.covered = []string{"Acme/Rocket", "acme/moon"}
		f.requirePass(t, "one uncovered repository", []string{intakeDenied("acme/star")},
			[]string{appAccessMint, appAccessList, intakeRocketIssues, intakeMoonIssues}, []string{"github:acme/moon#2", "github:acme/rocket#1"})
		// The next pass reads the coverage again and takes in the rest.
		f.covered = append(f.covered, "acme/star")
		f.requirePass(t, "full coverage", nil,
			[]string{appAccessList, intakeStarIssues, intakeRocketIssues, intakeMoonIssues}, intakeAllTasks)
		if want := []string{"acme/rocket#1", "acme/moon#2", "acme/star#3"}; !slices.Equal(f.moved, want) {
			t.Fatalf("labels moved %q, want %q", f.moved, want)
		}
	})
	t.Run("missing", func(t *testing.T) {
		refused := appAccessStatus(http.StatusForbidden, nil)
		for _, tc := range []struct {
			name     string
			deny     func(*intakeAccess)
			requests []string
			again    []string
		}{
			{"no App", func(f *intakeAccess) { f.connected = false }, nil, []string{appAccessMint, appAccessList}},
			{"refused token", func(f *intakeAccess) { f.fail[appAccessMint] = appAccessStatus(http.StatusUnauthorized, nil) }, []string{appAccessMint}, []string{appAccessMint, appAccessList}},
			{"refused repository list", func(f *intakeAccess) { f.fail[appAccessList] = refused }, []string{appAccessMint, appAccessList}, []string{appAccessList}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newIntakeAccess(t, intakeRepos()...)
				tc.deny(f)
				f.requirePass(t, tc.name, intakeAllDenied, tc.requests, []string{})
				if (len(tc.requests) > 0) != (f.served == 1) {
					t.Fatalf("GitHub refused %d requests", f.served)
				}
				f.connected = true
				clear(f.fail)
				f.requirePass(t, "access again", nil, append(tc.again, intakeStarIssues, intakeRocketIssues, intakeMoonIssues), intakeAllTasks)
			})
		}
	})
	t.Run("pages", func(t *testing.T) {
		f := newIntakeAccess(t, intakeRepos()...)
		f.pages = 3
		lists := []string{appAccessList, appAccessList, appAccessList}
		issues := []string{intakeStarIssues, intakeRocketIssues, intakeMoonIssues}
		f.requirePass(t, "first pass", nil, slices.Concat([]string{appAccessMint}, lists, issues), intakeAllTasks)
		f.requirePass(t, "second pass", nil, slices.Concat(lists, issues), intakeAllTasks)
	})
	t.Run("upstream", func(t *testing.T) {
		reset := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		for _, request := range []string{appAccessMint, appAccessList} {
			for _, tc := range []struct {
				name     string
				fail     func(http.ResponseWriter)
				category github.ForgeErrorCategory
				at       time.Time
				line     string
			}{
				{"limit with a reset", appAccessStatus(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10)}), github.ForgeRateLimited, reset, "GitHub intake: GitHub App request rate limited"},
				{"limit without a reset", appAccessStatus(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"}), github.ForgeRateLimited, time.Time{}, "GitHub intake: GitHub App request rate limited"},
				{"server error", appAccessStatus(http.StatusBadGateway, nil), github.ForgeStatus, time.Time{}, "GitHub intake: GitHub App request failed: GitHub error status"},
				{"transport", nil, github.ForgeRequest, time.Time{}, "GitHub intake: GitHub App request failed: transport error"},
			} {
				t.Run(request+"/"+tc.name, func(t *testing.T) {
					f := newIntakeAccess(t, intakeRepos()...)
					if tc.fail != nil {
						f.fail[request] = tc.fail
					} else {
						f.lost[request] = true
					}
					// The pass hands its caller the typed error once, for all
					// repositories together.
					var denied []error
					f.d.pollReadyIssues(f.ctx, func(err error) { denied = append(denied, err) })
					if f.served == 0 || len(denied) != 1 {
						t.Fatalf("served=%d errors=%v", f.served, denied)
					}
					at, limited := github.RateLimitRetryAt(denied[0])
					if github.ErrorCategory(denied[0]) != tc.category || limited != (tc.category == github.ForgeRateLimited) || !at.Equal(tc.at) {
						t.Fatalf("category=%q limited=%t at=%s want %s", github.ErrorCategory(denied[0]), limited, at, tc.at)
					}
					f.take()
					lines, requests := f.pass(t)
					if !slices.Equal(lines, []string{tc.line}) || slices.ContainsFunc(requests, func(r string) bool { return strings.Contains(r, "/repos/") }) || len(f.sources(t)) != 0 {
						t.Fatalf("log %q requests %q", lines, requests)
					}
					clear(f.fail)
					clear(f.lost)
					if lines, _ = f.pass(t); len(lines) != 0 || !slices.Equal(f.sources(t), intakeAllTasks) {
						t.Fatalf("after the failure: log %q tasks %q", lines, f.sources(t))
					}
				})
			}
		}
	})
	t.Run("failed issue list", func(t *testing.T) {
		// A failed read of one repository's issues keeps its own line.
		f := newIntakeAccess(t, intakeRepos()...)
		f.fail[intakeRocketIssues] = func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }
		lines, requests := f.pass(t)
		if len(lines) != 1 || !strings.HasPrefix(lines[0], "poll acme/rocket: ") || !slices.Contains(requests, intakeMoonIssues) || !slices.Equal(f.sources(t), []string{"github:acme/moon#2", "github:acme/star#3"}) {
			t.Fatalf("log %q requests %q", lines, requests)
		}
	})
	t.Run("no GitHub repository", func(t *testing.T) {
		f := newIntakeAccess(t, config.Repo{Name: "alias-local"}, config.Repo{Name: "alias-blank", GitHub: " "})
		f.connected = false
		f.requirePass(t, "nothing to read", nil, nil, []string{})
		f.connected = true
		f.requirePass(t, "nothing to read with an App", nil, nil, []string{})
	})
}

// TestWebhookAppAccess: a labeled issue that a webhook delivers names the
// configured repository when the App gives no access to it, and the issue stays
// ready. The same delivery is taken in once access is back.
func TestWebhookAppAccess(t *testing.T) {
	issue := github.Issue{Number: 5, Title: "Delivered", Body: "Text"}
	for name, tc := range map[string]struct {
		deny     func(*intakeAccess)
		requests []string
	}{
		"no App":                  {func(f *intakeAccess) { f.connected = false }, nil},
		"an uncovered repository": {func(f *intakeAccess) { f.covered = []string{"acme/moon"} }, []string{appAccessMint, appAccessList}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIntakeAccess(t, intakeRepos()...)
			covered := f.covered
			tc.deny(f)
			err := f.d.IntakeReadyIssue(f.ctx, "acme/rocket", issue)
			if err == nil || err.Error() != appAccessText("acme-space", "acme/rocket") || github.ErrorCategory(err) != github.ForgePermission {
				t.Fatalf("category=%q err=%v", github.ErrorCategory(err), err)
			}
			if got := f.take(); !slices.Equal(got, tc.requests) || len(f.moved) != 0 || len(f.sources(t)) != 0 {
				t.Fatalf("requests %q labels %q tasks %q", got, f.moved, f.sources(t))
			}
			f.connected, f.covered = true, covered
			if err = f.d.IntakeReadyIssue(f.ctx, "acme/rocket", issue); err != nil {
				t.Fatal(err)
			}
			// Only the delivered repository is checked.
			if got := f.take(); got[len(got)-1] != appAccessList || !slices.Equal(f.moved, []string{"acme/rocket#5"}) || !slices.Equal(f.sources(t), []string{"github:acme/rocket#5"}) {
				t.Fatalf("requests %q labels %q tasks %q", got, f.moved, f.sources(t))
			}
		})
	}
}

// An issue of a repository that was saved without a base branch becomes a task
// with main, and one with a stated base keeps it. The row that a person saved
// before the fix still holds the empty base.
func TestIssueTaskUsesMainWithoutBase(t *testing.T) {
	const workspace = "acme-space"
	repos := []config.Repo{{Name: "alias-rocket", URL: "https://github.com/acme/rocket", GitHub: "acme/rocket"}, {Name: "alias-moon", URL: "https://github.com/acme/moon", GitHub: "acme/moon", Base: "develop"}}
	for _, saved := range []bool{true, false} {
		backend := store.NewVolatileBackend()
		t.Cleanup(backend.Close)
		g, d, ctx := newAppAccess(t, backend, workspace, repos...)
		g.issues["acme/rocket"] = `[{"number":1,"title":"Issue of rocket","body":"Text","html_url":"https://github.com/acme/rocket/issues/1"}]`
		g.issues["acme/moon"] = `[{"number":2,"title":"Issue of moon","body":"Text","html_url":"https://github.com/acme/moon/issues/2"}]`
		d.MarkIssueDispatched = func(context.Context, string, int, string) error { return nil }
		deployment := &config.Config{Workspace: workspace}
		d.ConfigProvider = func(ctx context.Context) (*config.Config, error) { return backend.RuntimeConfig(ctx, deployment) }
		if _, err := backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: repos}); err != nil {
			t.Fatal(err)
		}
		stored, err := backend.WorkspaceConfig(ctx)
		if err != nil || stored.Document.Repos[0].Base != "" {
			t.Fatalf("the seeded row holds %+v, want a repository without a base: %v", stored.Document.Repos, err)
		}
		if saved {
			text, err := yaml.Marshal(stored.Document)
			if err != nil {
				t.Fatal(err)
			}
			next, err := config.ParseWorkspaceDocument(text, deployment, "saved settings")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := backend.UpdateWorkspaceConfig(ctx, stored.Version, next); err != nil {
				t.Fatal(err)
			}
		}
		d.PollOnce(ctx)
		tasks, err := backend.ListTasksFiltered(ctx, store.TaskFilter{})
		if err != nil {
			t.Fatal(err)
		}
		bases := map[string]string{}
		for _, task := range tasks {
			bases[task.Source] = task.BaseBranch
		}
		if want := map[string]string{"github:acme/rocket#1": "main", "github:acme/moon#2": "develop"}; !maps.Equal(bases, want) {
			t.Fatalf("saved=%t: the issues became tasks with the bases %q, want %q", saved, bases, want)
		}
	}
}
