package localgit

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const (
	b96GitTask  = "conveyor/task-b96"
	b96GitOther = "conveyor/task-b96-other"
	b96GitClean = "conveyor/task-b96-clean"
	// b96GitForge makes the wrapper name the task branch for the worktree that
	// has the other branch checked out. Git itself keeps the two in step.
	b96GitForge = "B96_GIT_FORGE_LISTING"
)

// b96GitCall is one Git command as the wrapper received it.
type b96GitCall struct {
	dir  string
	args []string
}

func (c b96GitCall) is(args ...string) bool {
	return len(c.args) >= len(args) && reflect.DeepEqual(c.args[:len(args)], args)
}

type b96GitFixture struct {
	real, log                      string
	root, primary, linked, control string
}

// b96GitIsolate removes the caller's Git and proxy settings, so only the
// fixture's own configuration applies. t.Setenv restores each value.
func b96GitIsolate(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "GIT_") || strings.HasPrefix(upper, "XDG_") || strings.HasSuffix(upper, "_PROXY") || upper == "SSH_ASKPASS" || upper == "EMAIL" {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

// newB96GitFixture creates a primary checkout with a linked worktree on
// linkedBranch and a clean control worktree, then puts a logging Git first on
// PATH. An empty linkedBranch creates no linked worktree.
func newB96GitFixture(t *testing.T, linkedBranch string) *b96GitFixture {
	t.Helper()
	b96GitIsolate(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	if real, err = filepath.Abs(real); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &b96GitFixture{real: real, root: root, log: filepath.Join(t.TempDir(), "git.log")}
	f.primary, f.linked, f.control = filepath.Join(root, "primary"), filepath.Join(root, "linked"), filepath.Join(root, "control")
	f.git(t, root, "init", "-q", "-b", "main", f.primary)
	f.git(t, f.primary, "config", "user.name", "test")
	f.git(t, f.primary, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(f.primary, "README.md"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git(t, f.primary, "add", "README.md")
	f.git(t, f.primary, "commit", "-q", "-m", "initial")
	f.git(t, f.primary, "worktree", "add", "-q", "-b", b96GitClean, f.control)
	if linkedBranch != "" {
		f.git(t, f.primary, "worktree", "add", "-q", "-b", linkedBranch, f.linked)
	}

	bin := t.TempDir()
	script := `#!/bin/sh
printf '%s\0' "$PWD" "$#" "$@" >>'` + f.log + `' || exit 125
if [ -n "$` + b96GitForge + `" ] && [ "$*" = 'worktree list --porcelain' ]; then
	listing=$('` + real + `' "$@") || exit
	printf '%s\n\n' "$listing" | sed 's#^branch refs/heads/` + b96GitOther + `$#branch refs/heads/` + b96GitTask + `#'
	exit
fi
exec '` + real + `' "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

// git runs the real Git, so a fixture step or an observation is never logged.
func (f *b96GitFixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command(f.real, args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return string(output)
}

// calls returns the logged commands and starts a new log segment. A missing,
// empty, or cut log fails the test.
func (f *b96GitFixture) calls(t *testing.T) []b96GitCall {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatalf("read the Git log: %v", err)
	}
	if err := os.Remove(f.log); err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	var calls []b96GitCall
	for len(fields) > 0 {
		if len(fields) < 2 {
			t.Fatalf("Git log ends inside a record: %q", data)
		}
		count, err := strconv.Atoi(fields[1])
		if err != nil || len(fields) < 2+count {
			t.Fatalf("Git log record is malformed: %q", data)
		}
		calls = append(calls, b96GitCall{dir: fields[0], args: fields[2 : 2+count]})
		fields = fields[2+count:]
	}
	return calls
}

func b96GitRan(calls []b96GitCall, dir string, args ...string) bool {
	for _, call := range calls {
		if call.dir == dir && call.is(args...) {
			return true
		}
	}
	return false
}

// b96GitState is what a refusal must leave as it was.
type b96GitState struct {
	worktrees, refs string
	files           map[string]string
}

func (f *b96GitFixture) state(t *testing.T) b96GitState {
	t.Helper()
	state := b96GitState{
		worktrees: f.git(t, f.primary, "worktree", "list", "--porcelain"),
		refs:      f.git(t, f.primary, "for-each-ref", "--format=%(refname) %(objectname)"),
		files:     map[string]string{},
	}
	err := filepath.WalkDir(f.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			// Git refreshes files in its own directory when it only reads.
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			state.files[path] = "directory"
			return nil
		}
		data, err := os.ReadFile(path)
		state.files[path] = "file " + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (before b96GitState) assertUnchanged(t *testing.T, after b96GitState) {
	t.Helper()
	if after.worktrees != before.worktrees {
		t.Errorf("registrations changed:\n%s\nwant\n%s", after.worktrees, before.worktrees)
	}
	if after.refs != before.refs {
		t.Errorf("refs changed:\n%s\nwant\n%s", after.refs, before.refs)
	}
	if !maps.Equal(after.files, before.files) {
		t.Errorf("files changed: %q\nwant %q", after.files, before.files)
	}
}

// Done removes only a clean, unlocked, linked worktree that has the task's
// branch checked out. Every other registration keeps its worktree, and no
// registration is a successful no-op (component-git-delivery).
func TestB96Cleanup(t *testing.T) {
	for _, test := range []struct {
		name   string
		linked string
		setup  func(*testing.T, *b96GitFixture)
		// want is the refusal, or empty for the successful no-op.
		want string
		path func(*b96GitFixture) string
		// inspected states that the refusal comes from reading the worktree.
		inspected bool
	}{
		{
			name: "locked", linked: b96GitTask, want: "refusing to remove locked task worktree",
			setup: func(t *testing.T, f *b96GitFixture) {
				f.git(t, f.primary, "worktree", "lock", f.linked)
				if listing := f.git(t, f.primary, "worktree", "list", "--porcelain"); !strings.Contains(listing, "\nlocked") {
					t.Fatalf("worktree is not locked:\n%s", listing)
				}
			},
			path: func(f *b96GitFixture) string { return f.linked },
		},
		{
			name: "primary", want: "refusing to remove the primary checkout",
			setup: func(t *testing.T, f *b96GitFixture) { f.git(t, f.primary, "checkout", "-q", "-b", b96GitTask) },
			path:  func(f *b96GitFixture) string { return f.primary },
		},
		{
			name: "multiple", linked: b96GitTask, want: "registered in multiple worktrees",
			setup: func(t *testing.T, f *b96GitFixture) {
				f.git(t, f.primary, "worktree", "add", "-q", "--force", filepath.Join(f.root, "second"), b96GitTask)
				if listing := f.git(t, f.primary, "worktree", "list", "--porcelain"); strings.Count(listing, "branch refs/heads/"+b96GitTask+"\n") != 2 {
					t.Fatalf("the task branch is not registered twice:\n%s", listing)
				}
			},
			path: func(*b96GitFixture) string { return "-" },
		},
		{
			name: "other", linked: b96GitOther, want: "owns " + b96GitOther + " instead of " + b96GitTask, inspected: true,
			setup: func(t *testing.T, f *b96GitFixture) {
				f.git(t, f.primary, "branch", b96GitTask)
				t.Setenv(b96GitForge, "1")
				forged, err := commandOutput(context.Background(), f.primary, "git", "worktree", "list", "--porcelain")
				if err != nil {
					t.Fatal(err)
				}
				listing := f.git(t, f.primary, "worktree", "list", "--porcelain")
				if want := strings.Replace(listing, "branch refs/heads/"+b96GitOther+"\n", "branch refs/heads/"+b96GitTask+"\n", 1); forged != want || forged == listing {
					t.Fatalf("forged listing:\n%s\nwant\n%s", forged, want)
				}
				f.calls(t)
			},
			path: func(f *b96GitFixture) string { return f.linked },
		},
		{
			name: "operation", linked: b96GitTask, want: "Git operation MERGE_HEAD is in progress", inspected: true,
			setup: func(t *testing.T, f *b96GitFixture) {
				marker := strings.TrimSpace(f.git(t, f.linked, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD"))
				if err := os.WriteFile(marker, []byte(f.git(t, f.linked, "rev-parse", "HEAD")), 0o644); err != nil {
					t.Fatal(err)
				}
				if branch := strings.TrimSpace(f.git(t, f.linked, "symbolic-ref", "--short", "HEAD")); branch != b96GitTask {
					t.Fatalf("linked branch = %q", branch)
				}
				if status := f.git(t, f.linked, "status", "--porcelain"); status != "" {
					t.Fatalf("linked worktree is not clean: %s", status)
				}
			},
			path: func(f *b96GitFixture) string { return f.linked },
		},
		{
			name: "absent", linked: b96GitOther,
			setup: func(t *testing.T, f *b96GitFixture) { f.git(t, f.primary, "branch", b96GitTask) },
			path:  func(*b96GitFixture) string { return "-" },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newB96GitFixture(t, test.linked)
			test.setup(t, f)
			before := f.state(t)

			result, err := CleanupTaskWorktree(context.Background(), f.primary, b96GitTask)
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Errorf("cleanup error = %v, want %s", err, test.want)
			}
			if test.want == "" && err != nil {
				t.Errorf("cleanup without a registration failed: %v", err)
			}
			if want := (TaskWorktreeCleanupResult{Worktree: "skipped", Branch: "retained", Path: test.path(f)}); !reflect.DeepEqual(result, want) {
				if test.want == "" {
					t.Errorf("wrong no-registration result: %+v, want %+v", result, want)
				} else {
					t.Errorf("refusal result = %+v, want %+v", result, want)
				}
			}
			calls := f.calls(t)
			if !b96GitRan(calls, f.primary, "worktree", "list", "--porcelain") {
				t.Errorf("cleanup did not read the registrations: %q", calls)
			}
			if test.inspected != b96GitRan(calls, f.linked, "symbolic-ref", "--quiet", "--short", "HEAD") {
				t.Errorf("cleanup read the linked branch = %t, want %t: %q", !test.inspected, test.inspected, calls)
			}
			for _, call := range calls {
				if call.is("worktree", "remove") {
					t.Errorf("cleanup removed a worktree: %q", call)
				}
			}
			before.assertUnchanged(t, f.state(t))

			// The same wrapper and comparisons show a removal when one happens.
			result, err = CleanupTaskWorktree(context.Background(), f.primary, b96GitClean)
			if err != nil || result.Worktree != "removed" || result.Path != f.control {
				t.Fatalf("control cleanup = %+v, %v", result, err)
			}
			if calls := f.calls(t); !b96GitRan(calls, f.primary, "worktree", "remove", f.control) {
				t.Fatalf("control removal is not in the Git log: %q", calls)
			}
			after := f.state(t)
			if after.worktrees == before.worktrees || strings.Contains(after.worktrees, "worktree "+f.control+"\n") || maps.Equal(after.files, before.files) {
				t.Fatalf("control removal left the state unchanged:\n%s", after.worktrees)
			}
			if after.refs != before.refs {
				t.Fatalf("control removal changed refs:\n%s\nwant\n%s", after.refs, before.refs)
			}
		})
	}
}
