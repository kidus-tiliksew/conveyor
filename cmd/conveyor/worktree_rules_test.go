package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	// b96GitWait bounds each wait for another process or goroutine.
	b96GitWait = 30 * time.Second
	// b96GitBlockEnv names a folder with two named pipes. The wrapper stops the
	// first fetch between them.
	b96GitBlockEnv  = "B96_GIT_BLOCK_FETCH"
	b96GitWriterEnv = "B96_GIT_WRITER_PATH"
	b96GitMachine   = "  mode: machine\n"
)

// b96GitIsolate removes the caller's Git, Conveyor, and proxy settings, so
// only the fixture's own configuration applies. Cleanup restores every
// environment value and command flag. The working directory and PATH are
// restored by the t.Chdir and t.Setenv calls that change them.
func b96GitIsolate(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		inherited := strings.HasPrefix(upper, "GIT_") || strings.HasPrefix(upper, "GCM_") || strings.HasPrefix(upper, "XDG_") ||
			strings.HasPrefix(upper, "CONVEYOR_") && !strings.HasPrefix(upper, "CONVEYOR_TEST_") ||
			strings.HasSuffix(upper, "_PROXY") || upper == "SSH_ASKPASS" || upper == "EMAIL"
		if inherited {
			b96GitUnset(t, name)
		}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	server, workspace, serverSet, workspaceSet := serverFlag, workspaceFlag, serverFlagExplicit, workspaceFlagExplicit
	t.Cleanup(func() {
		serverFlag, workspaceFlag, serverFlagExplicit, workspaceFlagExplicit = server, workspace, serverSet, workspaceSet
	})
}

// b96GitUnset removes one variable until the test ends.
func b96GitUnset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// b96GitCall is one Git command as the wrapper received it.
type b96GitCall struct {
	dir string
	// prompt is GIT_TERMINAL_PROMPT: "unset", or "set:" and its value.
	prompt string
	// command is the subcommand after Git's global options.
	command string
	args    []string
}

type b96GitWrapper struct{ real, log string }

// newB96GitWrapper puts a Git first on PATH that logs each command and then
// runs the real Git. Create repositories first, so the log holds less noise.
func newB96GitWrapper(t *testing.T) *b96GitWrapper {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	if real, err = filepath.Abs(real); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	w := &b96GitWrapper{real: real, log: filepath.Join(bin, "git.log")}
	script := `#!/bin/sh
command= value=
for argument; do
	if [ -n "$value" ]; then value=; continue; fi
	case $argument in
	-C | -c | --git-dir | --work-tree | --namespace | --config-env) value=1 ;;
	-*) ;;
	*) command=$argument; break ;;
	esac
done
prompt=unset
if [ -n "${GIT_TERMINAL_PROMPT+set}" ]; then prompt=set:$GIT_TERMINAL_PROMPT; fi
printf '%s\0' "$PWD" "$prompt" "$command" "$#" "$@" >>'` + w.log + `' || exit 125
if [ -n "$` + b96GitBlockEnv + `" ] && [ "$command" = fetch ] && mkdir "$` + b96GitBlockEnv + `/first" 2>/dev/null; then
	echo fetch >"$` + b96GitBlockEnv + `/ready"
	read -r answer <"$` + b96GitBlockEnv + `/continue"
fi
exec '` + real + `' "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return w
}

// reset starts a new log segment.
func (w *b96GitWrapper) reset(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(w.log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// calls reads the current log segment. A missing, empty, or cut log fails the
// test, so a check that finds no forbidden command has a log to read.
func (w *b96GitWrapper) calls(t *testing.T) []b96GitCall {
	t.Helper()
	data, err := os.ReadFile(w.log)
	if err != nil {
		t.Fatalf("read the Git log: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("the Git log is empty")
	}
	var calls []b96GitCall
	for fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"); len(fields) > 0; {
		if len(fields) < 4 {
			t.Fatalf("Git log ends inside a record: %q", data)
		}
		count, err := strconv.Atoi(fields[3])
		if err != nil || len(fields) < 4+count {
			t.Fatalf("Git log record is malformed: %q", data)
		}
		calls = append(calls, b96GitCall{dir: fields[0], prompt: fields[1], command: fields[2], args: fields[4 : 4+count]})
		fields = fields[4+count:]
	}
	return calls
}

// b96GitFind returns the calls whose subcommand and following arguments start
// with words.
func b96GitFind(calls []b96GitCall, words ...string) []b96GitCall {
	var found []b96GitCall
	for _, call := range calls {
		start := slices.Index(call.args, call.command)
		if start >= 0 && len(call.args)-start >= len(words) && slices.Equal(call.args[start:start+len(words)], words) {
			found = append(found, call)
		}
	}
	return found
}

// b96GitExecute runs one command through the complete conveyor command tree.
func b96GitExecute(ctx context.Context, args ...string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func b96GitTask(id string) core.Task {
	return core.Task{ID: id, Workspace: "demo", Repo: "conveyor", Branch: "conveyor/task-" + id, BaseBranch: "main", State: core.TaskRunning}
}

// b96GitRefs reads every ref of a repository without a filter.
func b96GitRefs(t *testing.T, dir string) map[string]string {
	t.Helper()
	refs := map[string]string{}
	for _, line := range strings.Split(mustGitOutput(t, dir, "for-each-ref", "--format=%(refname) %(objectname)"), "\n") {
		name, id, found := strings.Cut(line, " ")
		if !found {
			t.Fatalf("for-each-ref line = %q", line)
		}
		refs[name] = id
	}
	return refs
}

// b96GitRequest is one captured request with everything a client can send.
type b96GitRequest struct {
	method, uri, proto, host string
	header                   http.Header
	body                     string
	refused                  bool
}

func b96GitCapture(r *http.Request) (b96GitRequest, error) {
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	return b96GitRequest{method: r.Method, uri: r.RequestURI, proto: r.Proto, host: r.Host, header: r.Header.Clone(), body: string(body)}, err
}

func (r b96GitRequest) line() string { return r.method + " " + r.uri }

// b96GitRecorder stands before the checkout test server, records each request,
// and refuses one that does not carry exactly the configured credential.
type b96GitRecorder struct {
	url      string
	mu       sync.Mutex
	requests []b96GitRequest
}

func newB96GitRecorder(t *testing.T, origin string, task core.Task) *b96GitRecorder {
	t.Helper()
	next := newCheckoutTestServer(t, origin, task).server.Config.Handler
	recorder := &b96GitRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := b96GitCapture(r)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		request.refused = !slices.Equal(r.Header.Values("Authorization"), []string{"Bearer checkout-token"})
		recorder.mu.Lock()
		recorder.requests = append(recorder.requests, request)
		recorder.mu.Unlock()
		if request.refused {
			http.Error(w, "credential refused", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}))
	// The HTTP client repeats a read that fails on a reused connection, so
	// each request gets its own connection and is recorded once.
	server.Config.SetKeepAlivesEnabled(false)
	t.Cleanup(server.Close)
	recorder.url = server.URL
	t.Setenv("CONVEYOR_ADDR", server.URL)
	return recorder
}

// take returns the recorded requests and empties the record.
func (r *b96GitRecorder) take() []b96GitRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.requests
	r.requests = nil
	return taken
}

// b96GitAssertCheckoutReads requires the two authenticated reads of one checkout and
// no other request.
func b96GitAssertCheckoutReads(t *testing.T, requests []b96GitRequest, taskID string) {
	t.Helper()
	var lines []string
	for _, request := range requests {
		lines = append(lines, request.line())
		if !request.refused {
			continue
		}
		if strings.HasPrefix(request.uri, "/v1/workspace/config") {
			t.Errorf("config authorization refused: %s", request.line())
		} else {
			t.Errorf("task authorization refused: %s", request.line())
		}
	}
	if want := []string{"GET /v1/tasks/" + taskID, "GET /v1/workspace/config"}; !slices.Equal(lines, want) {
		t.Errorf("unexpected checkout reads: %q, want %q", lines, want)
	}
}

// Checkout reads the origin before it inspects anything else, so it never
// lists, fetches, or reads the status of another repository. Finding the
// repository root comes first, because the origin is read there
// (component-git-delivery; req-delegated-execution REQ-3).
func TestB96OriginFirst(t *testing.T) {
	const other = "https://github.com/acme/other.git"
	task := b96GitTask("b96-origin")
	for _, test := range []struct {
		name string
		run  func(t *testing.T, fixture gitFixture, repoURL string) (string, error)
	}{
		{"command", func(t *testing.T, _ gitFixture, repoURL string) (string, error) {
			newCheckoutTestServer(t, repoURL, task)
			stdout, _, err := b96GitExecute(t.Context(), "checkout", task.ID)
			return strings.TrimSpace(stdout), err
		}},
		// The command checks the origin itself before it calls this function, so
		// only a direct call shows the function's own order.
		{"function", func(t *testing.T, fixture gitFixture, repoURL string) (string, error) {
			placement := fixedWorktreePlacement(filepath.Join(fixture.tmp, ".conveyor", "worktrees"))
			return checkoutTaskWithPlacement(t.Context(), task.Branch, task.BaseBranch, task.Repo, repoURL, task.ID, "", placement, io.Discard)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b96GitIsolate(t)
			fixture := newGitFixture(t)
			t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, b96GitMachine))
			destination := filepath.Join(fixture.tmp, ".conveyor", "worktrees", "conveyor-task-"+task.ID)
			git := newB96GitWrapper(t)

			git.reset(t)
			path, err := test.run(t, fixture, other)
			if err == nil || !strings.Contains(err.Error(), "repository identity mismatch") || path != "" {
				t.Errorf("checkout of another repository = %q, %v", path, err)
			}
			calls := git.calls(t)
			for _, call := range calls {
				switch line := strings.Join(call.args, " "); {
				case call.command == "worktree":
					t.Errorf("worktree list before refusal: %q", call)
				case call.command == "fetch":
					t.Errorf("fetch before refusal: %q", call)
				case call.command == "status":
					t.Errorf("status before refusal: %q", call)
				case line != "rev-parse --show-toplevel" && line != "remote get-url --all origin":
					t.Errorf("another command before refusal: %q", call)
				case call.dir != fixture.primary:
					t.Errorf("command outside the checkout: %q", call)
				}
			}
			if len(b96GitFind(calls, "rev-parse", "--show-toplevel")) == 0 || len(b96GitFind(calls, "remote", "get-url")) == 0 {
				t.Errorf("refusal without the root and origin lookups: %q", calls)
			}
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Errorf("refusal created %s: %v", destination, err)
			}

			// The same wrapper logs all three commands once the origin matches.
			git.reset(t)
			if path, err = test.run(t, fixture, fixture.origin); err != nil || path != destination {
				t.Fatalf("checkout = %q, %v; want %q", path, err, destination)
			}
			calls = git.calls(t)
			for _, words := range [][]string{{"worktree", "list"}, {"fetch"}, {"status"}} {
				if len(b96GitFind(calls, words...)) == 0 {
					t.Errorf("matching checkout logged no git %s: %q", strings.Join(words, " "), calls)
				}
			}
			if !slices.ContainsFunc(b96GitFind(calls, "status"), func(call b96GitCall) bool { return call.args[0] == "--no-optional-locks" }) {
				t.Errorf("the log shows no status after a global option: %q", calls)
			}
		})
	}
}

// The fetches of a checkout write only refs/remotes/origin/*. The base moved
// on origin and the task branch did not, so only the base's remote-tracking ref
// changes (component-git-delivery).
func TestB96FetchScope(t *testing.T) {
	b96GitIsolate(t)
	fixture := newGitFixture(t)
	t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, b96GitMachine))
	task := b96GitTask("b96-fetch")
	taskHead := fixture.createRemoteBranch(t, task.Branch, "task.txt", "task\n")
	newCheckoutTestServer(t, fixture.origin, task)
	stdout, _, err := b96GitExecute(t.Context(), "checkout", task.ID)
	if err != nil {
		t.Fatal(err)
	}
	worktree := strings.TrimSpace(stdout)

	oldBase := mustGitOutput(t, fixture.primary, "rev-parse", "refs/remotes/origin/main")
	mustGit(t, fixture.primary, "tag", "b96-local-tag")
	mustGit(t, fixture.primary, "update-ref", "refs/b96/custom", "HEAD")
	newBase := fixture.advanceMain(t, "base.txt", "base\n")
	mustGit(t, fixture.seed, "tag", "b96-origin-tag")
	mustGit(t, fixture.seed, "push", "origin", "refs/tags/b96-origin-tag")

	before := b96GitRefs(t, fixture.primary)
	bare := b96GitRefs(t, fixture.origin)
	if head := mustGitOutput(t, worktree, "rev-parse", "HEAD"); head != taskHead || before["refs/heads/"+task.Branch] != taskHead || bare["refs/heads/"+task.Branch] != taskHead {
		t.Fatalf("task branch is not level: worktree %s, local %s, origin %s, want %s", head, before["refs/heads/"+task.Branch], bare["refs/heads/"+task.Branch], taskHead)
	}
	if parent := mustGitOutput(t, fixture.origin, "rev-parse", "refs/heads/main^"); parent != oldBase || before["refs/heads/main"] != oldBase || before["refs/remotes/origin/main"] != oldBase || bare["refs/heads/main"] != newBase || newBase == oldBase {
		t.Fatalf("base is not one commit behind origin: %v, origin %v", before, bare)
	}
	if bare["refs/tags/b96-origin-tag"] != newBase || before["refs/tags/b96-origin-tag"] != "" || before["refs/tags/b96-local-tag"] == "" || before["refs/b96/custom"] == "" {
		t.Fatalf("tags and custom ref are not seeded: %v, origin %v", before, bare)
	}

	git := newB96GitWrapper(t)
	git.reset(t)
	stdout, _, err = b96GitExecute(t.Context(), "checkout", task.ID)
	calls := git.calls(t)
	if err != nil || strings.TrimSpace(stdout) != worktree {
		t.Fatalf("reuse = %q, %v; want %s", stdout, err, worktree)
	}
	for _, branch := range []string{"main", task.Branch} {
		refspec := "refs/heads/" + branch + ":refs/remotes/origin/" + branch
		if !slices.ContainsFunc(b96GitFind(calls, "fetch"), func(call b96GitCall) bool {
			return call.dir == fixture.primary && call.args[len(call.args)-1] == refspec
		}) {
			t.Errorf("checkout did not fetch %s: %q", refspec, calls)
		}
	}

	after := b96GitRefs(t, fixture.primary)
	if after["refs/remotes/origin/main"] != newBase {
		t.Errorf("origin/main did not advance: %s, want %s", after["refs/remotes/origin/main"], newBase)
	}
	names := maps.Clone(before)
	maps.Copy(names, after)
	for name := range names {
		if before[name] != after[name] && !strings.HasPrefix(name, "refs/remotes/origin/") {
			t.Errorf("unexpected ref %s: %q became %q", name, before[name], after[name])
		}
	}
	if after["refs/remotes/origin/"+task.Branch] != taskHead {
		t.Errorf("origin task branch = %s, want %s", after["refs/remotes/origin/"+task.Branch], taskHead)
	}
	assertBranch(t, worktree, task.Branch)
	if head := mustGitOutput(t, worktree, "rev-parse", "HEAD"); head != taskHead {
		t.Errorf("task worktree moved to %s, want %s", head, taskHead)
	}
}

// Checkout reads the task and the workspace configuration once each, with the
// caller's credential (component-git-delivery).
func TestB96CallerReads(t *testing.T) {
	b96GitIsolate(t)
	fixture := newGitFixture(t)
	t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, b96GitMachine))
	task := b96GitTask("b96-reads")
	recorder := newB96GitRecorder(t, fixture.origin, task)

	for _, path := range []string{"/v1/tasks/" + task.ID, "/v1/workspace/config"} {
		for _, probe := range []struct {
			tokens []string
			status int
		}{
			{nil, http.StatusUnauthorized},
			{[]string{"Bearer another-token"}, http.StatusUnauthorized},
			{[]string{"Bearer checkout-token", "Bearer checkout-token"}, http.StatusUnauthorized},
			{[]string{"Bearer checkout-token"}, http.StatusOK},
		} {
			request, err := http.NewRequest(http.MethodGet, recorder.url+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, token := range probe.tokens {
				request.Header.Add("Authorization", token)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != probe.status {
				t.Fatalf("%s with %d credentials = %d, want %d", path, len(probe.tokens), response.StatusCode, probe.status)
			}
		}
	}
	if probes := recorder.take(); len(probes) != 8 {
		t.Fatalf("recorded %d probes, want 8", len(probes))
	}

	stdout, _, err := b96GitExecute(t.Context(), "checkout", task.ID)
	b96GitAssertCheckoutReads(t, recorder.take(), task.ID)
	if err != nil {
		t.Fatalf("checkout with the configured credential: %v", err)
	}
	assertBranch(t, strings.TrimSpace(stdout), task.Branch)
}

// b96GitDetachedBranches proves that HEAD is detached and returns the local
// branches with their commits.
func b96GitDetachedBranches(t *testing.T, primary string) map[string]string {
	t.Helper()
	command := exec.Command("git", "symbolic-ref", "--quiet", "HEAD")
	command.Dir = primary
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(output) != 0 {
		t.Errorf("primary HEAD is not detached: %v: %s", err, output)
	}
	branches := b96GitRefs(t, primary)
	maps.DeleteFunc(branches, func(name, _ string) bool { return !strings.HasPrefix(name, "refs/heads/") })
	return branches
}

// The writer lock is a file in the Git common directory, so Git never shows
// it as a change, and every worktree of the repository uses the same file
// (component-git-delivery).
func TestB96LockLocation(t *testing.T) {
	b96GitIsolate(t)
	fixture := newGitFixture(t)
	const branch = "conveyor/task-b96-lock"
	linked := filepath.Join(fixture.tmp, "linked")
	mustGit(t, fixture.primary, "worktree", "add", "-b", branch, linked, "origin/main")
	common, err := filepath.EvalSymlinks(mustGitOutput(t, linked, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(common, "conveyor-writers", fmt.Sprintf("%x", sha256.Sum256([]byte(branch))))
	var path string
	for _, root := range []string{fixture.primary, linked} {
		if path, err = worktreeWriterPath(t.Context(), root, branch, "conveyor", fixture.origin); err != nil {
			t.Fatal(err)
		}
		if path != want {
			t.Errorf("wrong lock directory from %s: %s, want %s", root, path, want)
		}
	}

	writer, err := acquireWorktreeWriter(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.close()
	if info, err := os.Stat(want + ".lock"); err != nil || !info.Mode().IsRegular() {
		t.Errorf("held lock file %s.lock: %v", want, err)
	}
	for _, root := range []string{fixture.primary, linked} {
		// A probe shows that this status reports a file Git can see.
		probe := filepath.Join(root, "b96-probe.lock")
		writeFile(t, probe, "")
		if status := mustGitOutput(t, root, "status", "--porcelain", "--untracked-files=all"); !strings.Contains(status, "?? b96-probe.lock") {
			t.Fatalf("status of %s does not show the probe: %q", root, status)
		}
		if err := os.Remove(probe); err != nil {
			t.Fatal(err)
		}
		if status := mustGitOutput(t, root, "status", "--porcelain", "--untracked-files=all"); status != "" {
			t.Errorf("lock visible to Git in %s: %q", root, status)
		}
	}
}

// b96GitWaitContext reports when a waiting writer reaches its retry, which is
// the first place acquireWorktreeWriter reads Done. No test waits for a time.
type b96GitWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func newB96GitWaitContext(t *testing.T) (*b96GitWaitContext, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), b96GitWait)
	t.Cleanup(cancel)
	return &b96GitWaitContext{Context: ctx, waiting: make(chan struct{})}, cancel
}

func (c *b96GitWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

type b96GitWriterResult struct {
	writer *worktreeWriter
	err    error
}

// b96GitContend starts a second writer on path and returns once it waits for the
// lock. It returns false when the writer got a result without waiting.
func b96GitContend(t *testing.T, path string) (<-chan b96GitWriterResult, context.CancelFunc, bool) {
	t.Helper()
	ctx, cancel := newB96GitWaitContext(t)
	results := make(chan b96GitWriterResult, 1)
	go func() {
		writer, err := acquireWorktreeWriter(ctx, path)
		results <- b96GitWriterResult{writer, err}
	}()
	select {
	case <-ctx.waiting:
		return results, cancel, true
	case result := <-results:
		result.writer.close()
		if result.err != nil {
			t.Errorf("second writer failed: %v", result.err)
		}
		return nil, cancel, false
	case <-time.After(b96GitWait):
		t.Fatal("second writer neither waited nor returned")
		return nil, cancel, false
	}
}

func b96GitWriterAnswer(t *testing.T, results <-chan b96GitWriterResult) b96GitWriterResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(b96GitWait):
		t.Fatal("waiting writer did not return")
		return b96GitWriterResult{}
	}
}

// A second writer of one branch waits until the first one closes, and stops
// when its context is cancelled (component-git-delivery).
func TestB96WriterWait(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "release"
		if cancelled {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "conveyor-writers", "branch")
			first, err := acquireWorktreeWriter(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer first.close()
			results, cancel, waited := b96GitContend(t, path)
			if !waited {
				t.Fatal("second writer entered early")
			}
			select {
			case result := <-results:
				result.writer.close()
				t.Fatalf("second writer entered early: %v", result.err)
			default:
			}
			if cancelled {
				cancel()
				if result := b96GitWriterAnswer(t, results); result.writer != nil || !errors.Is(result.err, context.Canceled) {
					result.writer.close()
					t.Errorf("wrong cancellation error: %v, want %v", result.err, context.Canceled)
				}
				if results, cancel, waited = b96GitContend(t, path); !waited {
					t.Fatal("cancellation released the first writer")
				}
				defer cancel()
			}
			first.close()
			result := b96GitWriterAnswer(t, results)
			if result.err != nil {
				t.Fatalf("second writer after release: %v", result.err)
			}
			result.writer.close()
		})
	}
}

// Checkout holds the writer lock of the task branch until it returns. The
// wrapper stops the first fetch, and a second writer must wait meanwhile
// (component-git-delivery).
func TestB96CheckoutLock(t *testing.T) {
	b96GitIsolate(t)
	fixture := newGitFixture(t)
	t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, b96GitMachine))
	task := b96GitTask("b96-held")
	newCheckoutTestServer(t, fixture.origin, task)
	path, err := worktreeWriterPath(t.Context(), fixture.primary, task.Branch, task.Repo, fixture.origin)
	if err != nil {
		t.Fatal(err)
	}

	block := t.TempDir()
	pipes := map[string]*os.File{}
	for _, name := range []string{"ready", "continue"} {
		if err := syscall.Mkfifo(filepath.Join(block, name), 0o600); err != nil {
			t.Fatal(err)
		}
		// An open read-write end keeps every open of the pipe from blocking.
		pipe, err := os.OpenFile(filepath.Join(block, name), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer pipe.Close()
		if err := pipe.SetDeadline(time.Now().Add(b96GitWait)); err != nil {
			t.Fatal(err)
		}
		pipes[name] = pipe
	}
	git := newB96GitWrapper(t)
	git.reset(t)
	t.Setenv(b96GitBlockEnv, block)

	type outcome struct {
		stdout string
		err    error
	}
	// Cancelling the command also ends a Git child that a failed test left
	// blocked, and the wait keeps the command inside the test.
	ctx, cancel := context.WithTimeout(t.Context(), b96GitWait)
	finished := make(chan outcome, 1)
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		stdout, _, err := b96GitExecute(ctx, "checkout", task.ID)
		finished <- outcome{strings.TrimSpace(stdout), err}
	}()

	ready := make([]byte, len("fetch\n"))
	if _, err := io.ReadFull(pipes["ready"], ready); err != nil || string(ready) != "fetch\n" {
		t.Fatalf("checkout did not reach its first fetch: %q, %v", ready, err)
	}
	results, stop, waited := b96GitContend(t, path)
	if !waited {
		t.Error("checkout released writer early")
	} else {
		stop()
		if result := b96GitWriterAnswer(t, results); result.writer != nil || !errors.Is(result.err, context.Canceled) {
			result.writer.close()
			t.Errorf("writer during checkout = %v, want %v", result.err, context.Canceled)
		}
	}
	select {
	case early := <-finished:
		t.Fatalf("checkout finished while its fetch was stopped: %+v", early)
	default:
	}
	if _, err := io.WriteString(pipes["continue"], "\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-finished:
		if result.err != nil {
			t.Fatalf("checkout after the stopped fetch: %v", result.err)
		}
		assertBranch(t, result.stdout, task.Branch)
	case <-time.After(b96GitWait):
		t.Fatal("checkout did not finish")
	}
	if len(b96GitFind(git.calls(t), "fetch")) == 0 {
		t.Error("the Git log shows no fetch")
	}
	again, err := acquireWorktreeWriter(ctx, path)
	if err != nil {
		t.Fatalf("writer after checkout: %v", err)
	}
	again.close()
}

// A process that exits while it holds the writer lock releases it, so a stopped
// checkout never blocks the next one (component-git-delivery).
func TestB96WriterExit(t *testing.T) {
	// A test process that calls os.Exit(0) counts as a failure, so the helper
	// exits with its own status.
	const helperExit = 7
	if path := os.Getenv(b96GitWriterEnv); path != "" {
		ready, proceed := os.NewFile(3, "ready"), os.NewFile(4, "exit")
		writer, err := acquireWorktreeWriter(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(ready, "held\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(proceed); err != nil {
			t.Fatal(err)
		}
		if writer.file == nil {
			t.Fatal("helper closed its writer")
		}
		os.Exit(helperExit)
	}

	path := filepath.Join(t.TempDir(), "conveyor-writers", "branch")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyRead.Close()
	exitRead, exitWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer exitWrite.Close()
	ctx, cancel := context.WithTimeout(t.Context(), b96GitWait)
	defer cancel()
	child := exec.CommandContext(ctx, executable, "-test.run=^TestB96WriterExit$", "-test.count=1")
	child.Env = append(os.Environ(), b96GitWriterEnv+"="+path)
	child.ExtraFiles = []*os.File{readyWrite, exitRead}
	var output bytes.Buffer
	child.Stdout, child.Stderr = &output, &output
	err = child.Start()
	readyWrite.Close()
	exitRead.Close()
	if err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = child.Wait()
		}
	}()
	// The pipe ends when the helper exits, also when it never got the lock.
	if err := readyRead.SetReadDeadline(time.Now().Add(b96GitWait)); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len("held\n"))
	if _, err := io.ReadFull(readyRead, ready); err != nil || string(ready) != "held\n" {
		t.Fatalf("helper did not report its lock: %q, %v", ready, err)
	}

	// An independent lock attempt, without acquireWorktreeWriter, shows that
	// the helper process holds the file.
	probe, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	probe.Close()
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("child never held branch lock: %v", err)
	}

	exitWrite.Close()
	err = child.Wait()
	waited = true
	if child.ProcessState.ExitCode() != helperExit {
		t.Fatalf("helper exit = %v, want status %d\n%s", err, helperExit, output.String())
	}
	writer, err := acquireWorktreeWriter(ctx, path)
	if err != nil {
		t.Fatalf("cannot reacquire after exit: %v", err)
	}
	writer.close()
}

// Checkout and done refuse a task worktree with uncommitted changes, say so,
// and leave it as it was (component-git-delivery).
func TestB96DirtyCLI(t *testing.T) {
	for _, name := range []string{"checkout", "done"} {
		t.Run(name, func(t *testing.T) {
			b96GitIsolate(t)
			fixture := newGitFixture(t)
			t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, b96GitMachine))
			task := b96GitTask("b96-dirty")
			newCheckoutTestServer(t, fixture.origin, task)
			stdout, _, err := b96GitExecute(t.Context(), "checkout", task.ID)
			if err != nil {
				t.Fatal(err)
			}
			worktree := strings.TrimSpace(stdout)
			var doneServer *doneCleanupServer
			if name == "done" {
				closed := task
				closed.State = core.TaskClosed
				doneServer = newDoneCleanupServer(t, fixture.origin, closed, http.StatusOK)
			}
			head := mustGitOutput(t, worktree, "rev-parse", "HEAD")
			readme := filepath.Join(worktree, "README.md")
			clean, err := os.ReadFile(readme)
			if err != nil {
				t.Fatal(err)
			}
			const dirty = "uncommitted work\n"
			writeFile(t, readme, dirty)
			if status := mustGitOutput(t, worktree, "status", "--porcelain"); status != "M README.md" {
				t.Fatalf("worktree status = %q", status)
			}

			git := newB96GitWrapper(t)
			git.reset(t)
			stdout, _, err = b96GitExecute(t.Context(), name, task.ID)
			calls := git.calls(t)
			if err == nil || !strings.Contains(err.Error(), "uncommitted or untracked changes") {
				t.Errorf("%s omitted uncommitted changes: %v", name, err)
			}
			if stdout != "" {
				t.Errorf("refusal printed %q", stdout)
			}
			if !slices.ContainsFunc(b96GitFind(calls, "status"), func(call b96GitCall) bool { return call.dir == worktree }) {
				t.Errorf("%s did not read the status of the task worktree: %q", name, calls)
			}
			if data, err := os.ReadFile(readme); err != nil || string(data) != dirty {
				t.Errorf("dirty bytes changed: %q, %v", data, err)
			}
			assertTaskWorktreeIntact(t, fixture, worktree, task.Branch)
			if after := mustGitOutput(t, worktree, "rev-parse", "HEAD"); after != head {
				t.Errorf("task branch moved to %s, want %s", after, head)
			}
			if doneServer != nil && len(doneServer.recorded) != 0 {
				t.Errorf("refusal recorded a cleanup: %+v", doneServer.recorded)
			}

			// The same command succeeds once the worktree is clean.
			writeFile(t, readme, string(clean))
			git.reset(t)
			stdout, _, err = b96GitExecute(t.Context(), name, task.ID)
			if err != nil {
				t.Fatalf("%s of the clean worktree: %v", name, err)
			}
			if name == "checkout" {
				if strings.TrimSpace(stdout) != worktree {
					t.Fatalf("clean checkout = %q, want %s", stdout, worktree)
				}
				return
			}
			if len(b96GitFind(git.calls(t), "worktree", "remove", worktree)) != 1 || !strings.Contains(stdout, "worktree=removed branch=retained path="+worktree) {
				t.Fatalf("clean done = %q", stdout)
			}
			if _, err := os.Stat(worktree); !os.IsNotExist(err) {
				t.Fatalf("clean done left the worktree: %v", err)
			}
		})
	}
}

// b96GitLeaks names each part of a request that holds one of the values, also
// when the value is percent-escaped.
func b96GitLeaks(request b96GitRequest, values ...string) []string {
	holds := func(texts ...string) bool {
		for _, text := range texts {
			forms := []string{text}
			if decoded, err := url.PathUnescape(text); err == nil {
				forms = append(forms, decoded)
			}
			if decoded, err := url.QueryUnescape(text); err == nil {
				forms = append(forms, decoded)
			}
			for _, form := range forms {
				for _, value := range values {
					// HTTP changes the case of header names.
					if strings.Contains(strings.ToLower(form), strings.ToLower(value)) {
						return true
					}
				}
			}
		}
		return false
	}
	path, query, _ := strings.Cut(request.uri, "?")
	headers := []string{request.host}
	for name, entries := range request.header {
		headers = append(append(headers, name), entries...)
	}
	queries := []string{query}
	// A malformed query still has its raw text checked.
	parsed, _ := url.ParseQuery(query)
	for name, entries := range parsed {
		queries = append(append(queries, name), entries...)
	}
	var leaks []string
	for _, part := range []struct {
		name  string
		texts []string
	}{
		{"request line", []string{request.method, path, request.proto}},
		{"query", queries},
		{"header", headers},
		{"body", []string{request.body}},
	} {
		if holds(part.texts...) {
			leaks = append(leaks, part.name)
		}
	}
	return leaks
}

// The worktree location stays on this machine. A checkout that uses it sends
// it in no part of a request (component-git-delivery).
func TestB96PrivateLocation(t *testing.T) {
	b96GitIsolate(t)
	fixture := newGitFixture(t)
	const leaf = "b96-private-location"
	root := filepath.Join(fixture.tmp, leaf)

	// Each detector finds the location in its own part, escaped or not.
	escaped := ""
	for _, character := range []byte(root) {
		escaped += fmt.Sprintf("%%%02X", character)
	}
	for _, test := range []struct {
		name, want string
		change     func(*http.Request)
	}{
		{"nothing", "", func(*http.Request) {}},
		{"method", "request line", func(r *http.Request) { r.Method = leaf }},
		{"path", "request line", func(r *http.Request) { r.RequestURI = "/v1/tasks/" + root }},
		{"escaped path", "request line", func(r *http.Request) { r.RequestURI = "/v1/tasks/" + escaped }},
		{"protocol", "request line", func(r *http.Request) { r.Proto = leaf }},
		{"query value", "query", func(r *http.Request) { r.RequestURI = "/v1/tasks?root=" + escaped }},
		{"query name", "query", func(r *http.Request) { r.RequestURI = "/v1/tasks?" + escaped + "=1" }},
		{"malformed query", "query", func(r *http.Request) { r.RequestURI = "/v1/tasks?%zz;" + root }},
		{"host", "header", func(r *http.Request) { r.Host = leaf + ".test" }},
		{"header name", "header", func(r *http.Request) { r.Header.Set("X-"+leaf, "1") }},
		{"header value", "header", func(r *http.Request) { r.Header.Set("X-Probe", root) }},
		{"escaped header value", "header", func(r *http.Request) { r.Header.Set("X-Probe", escaped) }},
		{"body", "body", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`{"root":"` + root + `"}`)) }},
		{"escaped body", "body", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("root=" + escaped)) }},
	} {
		synthetic := httptest.NewRequest(http.MethodGet, "/v1/tasks/b96-private", nil)
		test.change(synthetic)
		captured, err := b96GitCapture(synthetic)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(b96GitLeaks(captured, root, leaf), ", "); got != test.want {
			t.Fatalf("detector for %s found %q, want %q", test.name, got, test.want)
		}
	}

	configPath := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err := writeWorktreeLocation(configPath, config.WorktreeLocation{Mode: config.WorktreeLocationMachine, Root: root}); err != nil {
		t.Fatal(err)
	}
	task := b96GitTask("b96-private")
	recorder := newB96GitRecorder(t, fixture.origin, task)
	stdout, _, err := b96GitExecute(t.Context(), "checkout", task.ID, "--config", configPath)
	if want := filepath.Join(root, "conveyor-task-"+task.ID); err != nil || strings.TrimSpace(stdout) != want {
		t.Errorf("checkout = %q, %v; want %s", stdout, err, want)
	}
	requests := recorder.take()
	b96GitAssertCheckoutReads(t, requests, task.ID)
	for _, request := range requests {
		for _, part := range b96GitLeaks(request, root, leaf) {
			t.Errorf("location leaked in %s of %s request", part, request.method)
		}
	}
}
