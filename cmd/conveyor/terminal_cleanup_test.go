package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	doneConfigRead = "GET /v1/workspace/config"
	doneHolderRead = "GET /v1/tasks"
)

// doneCleanupServer serves the reads conveyor done makes and records every
// request in order; status answers the recording request. The workspace
// configuration read answers with repos, unless configFailure handles it.
type doneCleanupServer struct {
	t       *testing.T
	task    core.Task
	holders []core.Task
	status  int

	repos         []config.Repo
	configFailure http.HandlerFunc

	mu       sync.Mutex
	paths    []string
	recorded []terminalCleanupRecord
}

func newDoneCleanupServer(t *testing.T, repoURL string, task core.Task, status int, holders ...core.Task) *doneCleanupServer {
	t.Helper()
	server := &doneCleanupServer{t: t, task: task, holders: holders, status: status, repos: []config.Repo{{Name: "conveyor", URL: repoURL}}}
	httpServer := httptest.NewServer(http.HandlerFunc(server.serve))
	// The HTTP client repeats a read that fails on a reused connection, so
	// each request gets its own connection and paths counts it once.
	httpServer.Config.SetKeepAlivesEnabled(false)
	t.Cleanup(httpServer.Close)
	t.Setenv("CONVEYOR_ADDR", httpServer.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "done-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	return server
}

func (s *doneCleanupServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	s.mu.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer done-token" {
		s.t.Errorf("Authorization = %q", got)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/"+s.task.ID:
		_ = json.NewEncoder(w).Encode(s.task)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/workspace/config":
		if s.configFailure != nil {
			s.configFailure(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(config.VersionedDocument{Document: config.WorkspaceDocument{Repos: s.repos}})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks":
		_ = json.NewEncoder(w).Encode(append([]core.Task{}, s.holders...))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/"+s.task.ID+"/worktree-cleanup":
		var record terminalCleanupRecord
		if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
			s.t.Error(err)
		}
		s.mu.Lock()
		s.recorded = append(s.recorded, record)
		s.mu.Unlock()
		if s.status != http.StatusOK {
			http.Error(w, "worktree cleanup requires a claimed order", s.status)
			return
		}
		_ = json.NewEncoder(w).Encode(terminalCleanupReceipt{Completed: true, Recorded: true})
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// assertConfigReadFirst requires one configuration read before the first
// read of the branch's holders (component-git-delivery).
func (s *doneCleanupServer) assertConfigReadFirst(t *testing.T) {
	t.Helper()
	read, holders := slices.Index(s.paths, doneConfigRead), slices.Index(s.paths, doneHolderRead)
	if read < 0 || holders < 0 || read > holders {
		t.Fatalf("requests = %v, want %q before %q", s.paths, doneConfigRead, doneHolderRead)
	}
}

func runDone(t *testing.T, taskID string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := doneCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{taskID})
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

// conveyor done removes the worktree, then records the result on the user
// route only (DEC-95; component-git-delivery).
func TestDoneRecordsCleanupOnUserRouteOnly(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-recorded"
	destination, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "recorded", "")
	if err != nil {
		t.Fatal(err)
	}
	server := newDoneCleanupServer(t, fixture.origin, core.Task{ID: "recorded", Repo: "conveyor", Branch: branch, State: core.TaskMerged}, http.StatusOK)
	stdout, stderr, err := runDone(t, "recorded")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "worktree=removed branch=retained path="+destination) || strings.Contains(stderr, "not recorded") {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
	server.assertConfigReadFirst(t)
	if len(server.recorded) != 1 || server.recorded[0].Repository != "conveyor" || server.recorded[0].Branch != branch || server.recorded[0].Worktree != "removed" || server.recorded[0].BranchResult != "retained" || server.recorded[0].Path != destination {
		t.Fatalf("recorded = %+v", server.recorded)
	}
	for _, path := range server.paths {
		if strings.Contains(path, "/v1/worker/") {
			t.Fatalf("done called a worker route: %s", path)
		}
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if !gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
		t.Fatal("done deleted the task branch")
	}
}

// A refused recording leaves the local result and the exit status unchanged
// and prints one warning line.
func TestDoneRecordingRefusalWarnsWithoutFailing(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-refused"
	if _, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "refused", ""); err != nil {
		t.Fatal(err)
	}
	server := newDoneCleanupServer(t, fixture.origin, core.Task{ID: "refused", Repo: "conveyor", Branch: branch, State: core.TaskClosed}, http.StatusNotFound)
	stdout, stderr, err := runDone(t, "refused")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "worktree=removed") || strings.Count(stderr, "warning: worktree cleanup not recorded:") != 1 {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
	server.assertConfigReadFirst(t)
	if len(server.recorded) != 1 {
		t.Fatalf("recorded = %+v", server.recorded)
	}
}

// A branch that another open task holds is skipped, removes nothing, and is
// recorded as skipped (req-task-branch-assignment AC-3.5).
func TestDoneRecordsSkippedOccupiedBranch(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-shared"
	destination, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "shared", "")
	if err != nil {
		t.Fatal(err)
	}
	holder := core.Task{ID: "holder", Repo: "conveyor", Branch: branch, State: core.TaskRunning}
	server := newDoneCleanupServer(t, fixture.origin, core.Task{ID: "shared", Repo: "conveyor", Branch: branch, State: core.TaskMerged}, http.StatusOK, holder)
	stdout, _, err := runDone(t, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "worktree=skipped branch="+branch+" path=- other_task=holder") {
		t.Fatalf("stdout=%q", stdout)
	}
	server.assertConfigReadFirst(t)
	if len(server.recorded) != 1 || server.recorded[0].Worktree != "skipped" {
		t.Fatalf("recorded = %+v", server.recorded)
	}
	assertTaskWorktreeIntact(t, fixture, destination, branch)
}

// assertTaskWorktreeIntact requires the worktree directory, its registration
// in the primary checkout, and its branch.
func assertTaskWorktreeIntact(t *testing.T, fixture gitFixture, path, branch string) {
	t.Helper()
	assertBranch(t, path, branch)
	if listing := mustGitOutput(t, fixture.primary, "worktree", "list", "--porcelain"); !strings.Contains(listing, "worktree "+path+"\n") {
		t.Fatalf("worktree %s is not registered:\n%s", path, listing)
	}
	if !gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
		t.Fatalf("branch %s is missing", branch)
	}
}

// runDoneTracingGit runs conveyor done and returns its error with a log of
// the Git commands it started. The log is empty when it started none.
func runDoneTracingGit(t *testing.T, taskID string) (stdout, stderr, gitLog string, err error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git-trace.log")
	t.Setenv("GIT_TRACE", path)
	stdout, stderr, err = runDone(t, taskID)
	t.Setenv("GIT_TRACE", "")
	trace, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	return stdout, stderr, string(trace), err
}

// conveyor done refuses before it reads the branch's holders, removes a
// worktree, or records a cleanup, unless it runs in the primary checkout of
// the task's configured repository. A configuration failure refuses before
// any Git command (component-git-delivery).
func TestDoneRefusesUnverifiedRepository(t *testing.T) {
	const (
		branch   = "conveyor/task-guarded"
		assigned = "https://github.com/acme/conveyor.git"
		other    = "https://github.com/acme/other.git"
		mismatch = `repository identity mismatch: assigned "conveyor" (github.com/acme/conveyor), current `
	)
	origin := func(url string) func(*testing.T, gitFixture, string) {
		return func(t *testing.T, fixture gitFixture, _ string) {
			mustGit(t, fixture.primary, "remote", "set-url", "origin", url)
		}
	}
	repos := func(repos ...config.Repo) func(*doneCleanupServer) {
		return func(server *doneCleanupServer) { server.repos = repos }
	}
	configFailure := func(handler http.HandlerFunc) func(*doneCleanupServer) {
		return func(server *doneCleanupServer) { server.configFailure = handler }
	}
	for _, test := range []struct {
		name string
		// setup changes the fixture after the clean task worktree exists.
		setup    func(t *testing.T, fixture gitFixture, worktree string)
		server   func(*doneCleanupServer)
		occupied bool
		// want is the exact error, or its prefix when wantPrefix is set.
		want       string
		wantPrefix bool
		wantGit    bool
	}{
		{name: "wrong origin", setup: origin(other), want: mismatch + "repository is github.com/acme/other", wantGit: true},
		{name: "wrong origin on an occupied branch", setup: origin(other), occupied: true, want: mismatch + "repository is github.com/acme/other", wantGit: true},
		{
			name: "two origin identities",
			setup: func(t *testing.T, fixture gitFixture, _ string) {
				mustGit(t, fixture.primary, "remote", "set-url", "origin", assigned)
				mustGit(t, fixture.primary, "remote", "set-url", "--add", "origin", other)
			},
			want:    mismatch + `unavailable: current repository has ambiguous origin identities "github.com/acme/conveyor, github.com/acme/other"`,
			wantGit: true,
		},
		{name: "missing repository", setup: origin(assigned), server: repos(config.Repo{Name: "other", URL: other}), want: `assigned repository "conveyor" is missing from workspace configuration`},
		{name: "empty repository URL", setup: origin(assigned), server: repos(config.Repo{Name: "conveyor"}), want: `assigned repository "conveyor" is missing from workspace configuration`},
		{name: "blank repository URL", setup: origin(assigned), server: repos(config.Repo{Name: "conveyor", URL: " \t"}), want: `assigned repository "conveyor" is missing from workspace configuration`},
		{
			name:  "denied configuration read",
			setup: origin(assigned),
			server: configFailure(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "view_workspace is required", http.StatusForbidden)
			}),
			want: `load configured identity for repository "conveyor": 403 Forbidden: view_workspace is required`,
		},
		{
			name:       "disconnected configuration read",
			setup:      origin(assigned),
			server:     configFailure(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
			want:       `load configured identity for repository "conveyor": Get `,
			wantPrefix: true,
		},
		{
			name: "linked checkout",
			setup: func(t *testing.T, fixture gitFixture, worktree string) {
				mustGit(t, fixture.primary, "remote", "set-url", "origin", assigned)
				t.Chdir(worktree)
			},
			want:    "done must run inside the repository's primary checkout",
			wantGit: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGitFixture(t)
			worktree, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "guarded", "")
			if err != nil {
				t.Fatal(err)
			}
			test.setup(t, fixture, worktree)
			var holders []core.Task
			if test.occupied {
				holders = append(holders, core.Task{ID: "holder", Repo: "conveyor", Branch: branch, State: core.TaskRunning})
			}
			server := newDoneCleanupServer(t, assigned, core.Task{ID: "guarded", Repo: "conveyor", Branch: branch, State: core.TaskMerged}, http.StatusOK, holders...)
			if test.server != nil {
				test.server(server)
			}

			stdout, stderr, gitLog, err := runDoneTracingGit(t, "guarded")
			if err == nil || (err.Error() != test.want && !(test.wantPrefix && strings.HasPrefix(err.Error(), test.want))) {
				t.Errorf("error = %v\nwant    %s", err, test.want)
			}
			if strings.Contains(stdout+stderr, "worktree=") {
				t.Errorf("refusal printed a cleanup result: stdout=%q stderr=%q", stdout, stderr)
			}
			if want := []string{"GET /v1/tasks/guarded", doneConfigRead}; !slices.Equal(server.paths, want) {
				t.Errorf("requests = %v, want %v", server.paths, want)
			}
			if (gitLog != "") != test.wantGit {
				t.Errorf("Git ran = %t, want %t:\n%s", gitLog != "", test.wantGit, gitLog)
			}
			if _, err := os.Stat(worktree); err != nil {
				t.Fatalf("refusal removed the worktree: %v", err)
			}
			assertTaskWorktreeIntact(t, fixture, worktree, branch)
		})
	}
}

// An SSH origin satisfies the configured HTTPS URL of the same repository.
// The wrong SSH origin runs first as the control that shows the comparison
// ran (component-git-delivery).
func TestDoneAcceptsEquivalentOrigin(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-equivalent"
	worktree, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "equivalent", "")
	if err != nil {
		t.Fatal(err)
	}
	server := newDoneCleanupServer(t, "https://github.com/acme/conveyor.git", core.Task{ID: "equivalent", Repo: "conveyor", Branch: branch, State: core.TaskMerged}, http.StatusOK)

	mustGit(t, fixture.primary, "remote", "set-url", "origin", "git@github.com:acme/other.git")
	_, _, err = runDone(t, "equivalent")
	if want := `repository identity mismatch: assigned "conveyor" (github.com/acme/conveyor), current repository is github.com/acme/other`; err == nil || err.Error() != want {
		t.Fatalf("wrong SSH origin error = %v, want %s", err, want)
	}
	assertTaskWorktreeIntact(t, fixture, worktree, branch)
	if len(server.recorded) != 0 {
		t.Fatalf("refusal recorded %+v", server.recorded)
	}

	mustGit(t, fixture.primary, "remote", "set-url", "origin", "git@github.com:acme/conveyor.git")
	stdout, stderr, err := runDone(t, "equivalent")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "worktree=removed branch=retained path="+worktree) {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if !gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
		t.Fatal("done deleted the task branch")
	}
	want := []string{
		"GET /v1/tasks/equivalent", doneConfigRead,
		"GET /v1/tasks/equivalent", doneConfigRead, doneHolderRead,
		"POST /v1/tasks/equivalent/worktree-cleanup",
	}
	if !slices.Equal(server.paths, want) {
		t.Fatalf("requests = %v, want %v", server.paths, want)
	}
	if len(server.recorded) != 1 || server.recorded[0].Worktree != "removed" || server.recorded[0].BranchResult != "retained" || server.recorded[0].Path != worktree {
		t.Fatalf("recorded = %+v", server.recorded)
	}
}

// After an attach gives the task another branch, done removes the worktree of
// that branch only. The worktree of the earlier branch stays
// (component-git-delivery).
func TestB96AttachedDone(t *testing.T) {
	b96GitIsolate(t)
	fixture := newGitFixture(t)
	t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, b96GitMachine))
	task := b96GitTask("b96-attached")
	const current = "feature/b96-current"
	earlier := task.Branch
	server := newCheckoutTestServer(t, fixture.origin, task)
	stdout, _, err := b96GitExecute(t.Context(), "checkout", task.ID)
	if err != nil {
		t.Fatal(err)
	}
	earlierPath, currentPath := strings.TrimSpace(stdout), filepath.Join(fixture.tmp, "current")
	mustGit(t, fixture.primary, "worktree", "add", "-b", current, currentPath, "origin/main")

	t.Chdir(currentPath)
	stdout, _, err = b96GitExecute(t.Context(), "checkout", task.ID, "--attach")
	if err != nil || strings.TrimSpace(stdout) != currentPath {
		t.Fatalf("attach = %q, %v; want %s", stdout, err, currentPath)
	}
	if server.attachRequests != 1 || len(server.events) != 1 {
		t.Fatalf("attach requests = %d, events = %+v", server.attachRequests, server.events)
	}
	var attached struct{ Previous, Branch string }
	if err := json.Unmarshal(server.events[0].Payload, &attached); err != nil || attached.Previous != earlier || attached.Branch != current {
		t.Fatalf("attach event = %s, %v", server.events[0].Payload, err)
	}

	// The closed task carries the branch that the attach request recorded.
	closed := server.task
	closed.State = core.TaskClosed
	if closed.Branch != current {
		t.Fatalf("attached branch = %q, want %q", closed.Branch, current)
	}
	t.Chdir(fixture.primary)
	for path, branch := range map[string]string{earlierPath: earlier, currentPath: current} {
		assertTaskWorktreeIntact(t, fixture, path, branch)
		if status := mustGitOutput(t, path, "status", "--porcelain"); status != "" {
			t.Fatalf("worktree %s is not clean: %s", path, status)
		}
	}
	if listing := mustGitOutput(t, fixture.primary, "worktree", "list", "--porcelain"); strings.Contains(listing, "\nlocked") {
		t.Fatalf("a worktree is locked:\n%s", listing)
	}
	refs := b96GitRefs(t, fixture.primary)
	files, err := os.ReadFile(filepath.Join(earlierPath, "README.md"))
	if err != nil {
		t.Fatal(err)
	}

	newDoneCleanupServer(t, fixture.origin, closed, http.StatusOK)
	stdout, _, err = b96GitExecute(t.Context(), "done", task.ID)
	if err != nil || !strings.Contains(stdout, "worktree=removed branch=retained path="+currentPath) {
		t.Errorf("done = %q, %v", stdout, err)
	}
	listing := mustGitOutput(t, fixture.primary, "worktree", "list", "--porcelain")
	if _, err := os.Stat(currentPath); !os.IsNotExist(err) || strings.Contains(listing, "worktree "+currentPath+"\n") {
		t.Errorf("current worktree survived: %v\n%s", err, listing)
	}
	if data, err := os.ReadFile(filepath.Join(earlierPath, "README.md")); err != nil || !bytes.Equal(data, files) || !strings.Contains(listing, "worktree "+earlierPath+"\n") {
		t.Fatalf("earlier worktree lost: %v\n%s", err, listing)
	}
	assertTaskWorktreeIntact(t, fixture, earlierPath, earlier)
	if after := b96GitRefs(t, fixture.primary); !maps.Equal(after, refs) || after["refs/heads/"+earlier] == "" || after["refs/heads/"+current] == "" {
		t.Errorf("done changed refs: %v, want %v", after, refs)
	}
}
