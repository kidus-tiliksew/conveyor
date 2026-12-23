package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type gitFixture struct {
	tmp     string
	origin  string
	primary string
	seed    string
}

func TestCheckoutRepositoryIdentityAppliesBeforeMutationAndPathOverride(t *testing.T) {
	fixture := newGitFixture(t)
	destination := filepath.Join(fixture.tmp, "operator-selected")
	otherRepository := filepath.Join(fixture.tmp, "other-origin.git")

	_, err := checkoutTask(context.Background(), "conveyor/task-mismatch", "main", "assigned-repo", otherRepository, "mismatch", destination)
	if err == nil || !strings.Contains(err.Error(), "repository identity mismatch") ||
		!strings.Contains(err.Error(), "assigned-repo") || !strings.Contains(err.Error(), "current repository") {
		t.Fatalf("checkout error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-mismatch") {
		t.Fatal("task branch created before repository identity rejection")
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("explicit destination created before repository identity rejection: %v", statErr)
	}
}

func TestCheckoutAcceptsEquivalentConfiguredOriginForms(t *testing.T) {
	fixture := newGitFixture(t)
	destination := filepath.Join(fixture.tmp, "equivalent-origin")

	got, err := checkoutTask(context.Background(), "conveyor/task-equivalent", "main", "conveyor", "file://"+fixture.origin, "equivalent", destination)
	if err != nil {
		t.Fatal(err)
	}
	if got != destination {
		t.Fatalf("destination = %q, want %q", got, destination)
	}
}

func TestCheckoutCreatesMissingBranchFromFreshBaseWithoutTouchingPrimary(t *testing.T) {
	fixture := newGitFixture(t)
	t.Setenv("HOME", fixture.tmp)
	primaryHead := mustGitOutput(t, fixture.primary, "rev-parse", "HEAD")
	fixture.advanceMain(t, "fresh-base.txt", "fresh base\n")

	got, err := checkoutTask(context.Background(), "conveyor/task-missing", "main", "conveyor", fixture.origin, "missing", "")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(fixture.tmp, ".conveyor", "worktrees", "conveyor-task-missing")
	if got != want {
		t.Fatalf("destination = %q, want %q", got, want)
	}
	assertFile(t, filepath.Join(got, "fresh-base.txt"))
	assertBranch(t, got, "conveyor/task-missing")
	if taskHead := mustGitOutput(t, got, "rev-parse", "HEAD"); taskHead != mustGitOutput(t, fixture.primary, "rev-parse", "origin/main") {
		t.Fatalf("task HEAD = %s, origin/main = %s", taskHead, mustGitOutput(t, fixture.primary, "rev-parse", "origin/main"))
	}
	assertPrimaryUntouched(t, fixture.primary, primaryHead)
}

func TestCheckoutReusesExistingLocalBranchWithoutReset(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-local"
	localHead := fixture.createLocalBranch(t, branch, "local-only.txt", "preserve me\n")
	destination := filepath.Join(fixture.tmp, "local-task")

	got, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "local", destination)
	if err != nil {
		t.Fatal(err)
	}
	if got != destination {
		t.Fatalf("destination = %q", got)
	}
	assertFile(t, filepath.Join(destination, "local-only.txt"))
	if head := mustGitOutput(t, destination, "rev-parse", "HEAD"); head != localHead {
		t.Fatalf("local task commit was reset: got %s want %s", head, localHead)
	}
}

func TestCheckoutTracksExistingRemoteBranch(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-remote"
	remoteHead := fixture.createRemoteBranch(t, branch, "remote-only.txt", "remote work\n")
	destination := filepath.Join(fixture.tmp, "override-path")

	got, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "remote", destination)
	if err != nil {
		t.Fatal(err)
	}
	if got != destination {
		t.Fatalf("destination = %q", got)
	}
	assertFile(t, filepath.Join(destination, "remote-only.txt"))
	if head := mustGitOutput(t, destination, "rev-parse", "HEAD"); head != remoteHead {
		t.Fatalf("remote task HEAD = %s, got %s", remoteHead, head)
	}
	if upstream := mustGitOutput(t, destination, "rev-parse", "--abbrev-ref", "@{upstream}"); upstream != "origin/"+branch {
		t.Fatalf("upstream = %q", upstream)
	}
}

func TestCheckoutFastForwardsAncestrySafeLocalBranch(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-fast-forward"
	mustGit(t, fixture.primary, "branch", branch, "origin/main")
	remoteHead := fixture.createRemoteBranch(t, branch, "remote-ahead.txt", "ahead\n")
	destination := filepath.Join(fixture.tmp, "fast-forward")

	if _, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "fast-forward", destination); err != nil {
		t.Fatal(err)
	}
	if head := mustGitOutput(t, destination, "rev-parse", "HEAD"); head != remoteHead {
		t.Fatalf("task branch did not fast-forward: got %s want %s", head, remoteHead)
	}
}

func TestCheckoutReusesOriginalRegisteredWorktreeAcrossRounds(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-review-round"
	first, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "review-round", "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(first, "round-one.txt"), "round one\n")
	mustGit(t, first, "add", "round-one.txt")
	mustGit(t, first, "commit", "-m", "round one")
	firstHead := mustGitOutput(t, first, "rev-parse", "HEAD")

	second, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "review-round", filepath.Join(fixture.tmp, "ignored-override"))
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("review round created a second worktree: first %q second %q", first, second)
	}
	if head := mustGitOutput(t, second, "rev-parse", "HEAD"); head != firstHead {
		t.Fatalf("review round lost existing commit: got %s want %s", head, firstHead)
	}
}

func TestCheckoutReusesRegisteredWorktreeAtFormerSiblingLocation(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-legacy-location"
	legacyPath := filepath.Join(fixture.tmp, "conveyor-worktrees", "conveyor-task-legacy-location")
	mustGit(t, fixture.primary, "worktree", "add", "-b", branch, legacyPath, "origin/main")

	got, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "legacy-location", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != legacyPath {
		t.Fatalf("registered legacy worktree = %q, want %q", got, legacyPath)
	}
	if _, err := os.Stat(filepath.Join(fixture.tmp, ".conveyor", "worktrees", "conveyor-task-legacy-location")); !os.IsNotExist(err) {
		t.Fatalf("checkout created a replacement worktree under the new root: %v", err)
	}
	cleanup, err := removeTaskWorktree(context.Background(), branch, core.TaskMerged)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup.Worktree != "removed" || cleanup.Path != legacyPath {
		t.Fatalf("legacy cleanup result = %+v", cleanup)
	}
}

func TestCheckoutSupportsConcurrentTaskWorktreesAndPathOverride(t *testing.T) {
	fixture := newGitFixture(t)
	root := filepath.Join(fixture.tmp, "configured-worktrees")
	primaryHead := mustGitOutput(t, fixture.primary, "rev-parse", "HEAD")
	first, err := checkoutTaskAtRoot(context.Background(), "conveyor/task-one", "main", "conveyor", fixture.origin, "one", "", root)
	if err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(fixture.tmp, "custom-two")
	second, err := checkoutTaskAtRoot(context.Background(), "conveyor/task-two", "main", "conveyor", fixture.origin, "two", override, "relative-root-is-ignored")
	if err != nil {
		t.Fatal(err)
	}
	if first != filepath.Join(root, "conveyor-task-one") || second != override {
		t.Fatalf("worktree paths = %q and %q", first, second)
	}
	assertBranch(t, first, "conveyor/task-one")
	assertBranch(t, second, "conveyor/task-two")
	assertPrimaryUntouched(t, fixture.primary, primaryHead)
}

func TestCheckoutRejectsUnsafeImplicitContainerComponents(t *testing.T) {
	for _, test := range []struct {
		name   string
		repo   string
		taskID string
		want   string
	}{
		{name: "repository separator", repo: "../outside", taskID: "safe", want: "repository name"},
		{name: "repository backslash", repo: `..\outside`, taskID: "safe", want: "repository name"},
		{name: "repository traversal", repo: "..", taskID: "safe", want: "repository name"},
		{name: "task separator", repo: "conveyor", taskID: "../outside", want: "task ID"},
		{name: "task backslash", repo: "conveyor", taskID: `..\outside`, want: "task ID"},
		{name: "task traversal", repo: "conveyor", taskID: "..", want: "task ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGitFixture(t)
			branch := "conveyor/task-unsafe-" + strings.ReplaceAll(test.name, " ", "-")
			_, err := checkoutTask(context.Background(), branch, "main", test.repo, fixture.origin, test.taskID, "")
			if err == nil || !strings.Contains(err.Error(), "refusing implicit checkout destination") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("checkout error = %v", err)
			}
			if gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
				t.Fatal("task branch created after unsafe implicit destination failure")
			}
		})
	}
}

func TestCheckoutRejectsImplicitDestinationResolvedOutsideContainer(t *testing.T) {
	fixture := newGitFixture(t)
	target := filepath.Join(fixture.tmp, "nested", "outside")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	container := filepath.Join(fixture.tmp, "conveyor-worktrees")
	if err := os.Mkdir(container, 0o755); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(container, "conveyor-task-symlink")
	if err := os.Symlink(target, destination); err != nil {
		t.Fatal(err)
	}

	_, err := checkoutTaskAtRoot(context.Background(), "conveyor/task-symlink", "main", "conveyor", fixture.origin, "symlink", "", container)
	if err == nil || !strings.Contains(err.Error(), "resolved path is not inside canonical container") {
		t.Fatalf("checkout error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-symlink") {
		t.Fatal("task branch created after resolved sibling failure")
	}
}

func TestCheckoutRejectsSymlinkedImplicitContainer(t *testing.T) {
	fixture := newGitFixture(t)
	outside := filepath.Join(fixture.tmp, "outside-container")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	container := filepath.Join(fixture.tmp, "configured-worktrees")
	if err := os.Symlink(outside, container); err != nil {
		t.Fatal(err)
	}

	_, err := checkoutTaskAtRoot(context.Background(), "conveyor/task-container-symlink", "main", "conveyor", fixture.origin, "container-symlink", "", container)
	if err == nil || !strings.Contains(err.Error(), "worktree root") || !strings.Contains(err.Error(), "canonical path") {
		t.Fatalf("checkout error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-container-symlink") {
		t.Fatal("task branch created after symlinked container rejection")
	}
}

func TestCheckoutRejectsSymlinkedDefaultWorktreeRoot(t *testing.T) {
	fixture := newGitFixture(t)
	outside := filepath.Join(fixture.tmp, "outside-default-root")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	conveyorHome := filepath.Join(fixture.tmp, ".conveyor")
	if err := os.Mkdir(conveyorHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(conveyorHome, "worktrees")); err != nil {
		t.Fatal(err)
	}

	_, err := checkoutTask(context.Background(), "conveyor/task-default-root-symlink", "main", "conveyor", fixture.origin, "default-root-symlink", "")
	if err == nil || !strings.Contains(err.Error(), "worktree root") || !strings.Contains(err.Error(), "canonical path") {
		t.Fatalf("checkout error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-default-root-symlink") {
		t.Fatal("task branch created after symlinked default root rejection")
	}
}

func TestCheckoutRejectsRelativeConfiguredWorktreeRoot(t *testing.T) {
	fixture := newGitFixture(t)
	_, err := checkoutTaskAtRoot(context.Background(), "conveyor/task-relative-root", "main", "conveyor", fixture.origin, "relative-root", "", "relative/worktrees")
	if err == nil || !strings.Contains(err.Error(), "worktree root") || !strings.Contains(err.Error(), "not absolute") {
		t.Fatalf("checkout error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-relative-root") {
		t.Fatal("task branch created after relative worktree root rejection")
	}
}

func TestCheckoutPathOverrideBypassesImplicitContainerGuard(t *testing.T) {
	fixture := newGitFixture(t)
	destination := filepath.Join(fixture.tmp, "operator-selected")
	got, err := checkoutTask(context.Background(), "conveyor/task-path-override", "main", "../malformed", fixture.origin, "../malformed", destination)
	if err != nil {
		t.Fatal(err)
	}
	if got != destination {
		t.Fatalf("destination = %q, want %q", got, destination)
	}
}

func TestCheckoutFailsSafelyForDirtyInProgressAndExistingPaths(t *testing.T) {
	t.Run("dirty primary", func(t *testing.T) {
		fixture := newGitFixture(t)
		writeFile(t, filepath.Join(fixture.primary, "README.md"), "do not touch\n")
		before := capturePrimary(t, fixture.primary)
		destination := filepath.Join(fixture.tmp, "dirty-task")
		var warnings strings.Builder
		got, err := checkoutTaskWithPlacement(context.Background(), "conveyor/task-dirty", "main", "conveyor", fixture.origin, "dirty", destination, worktreePlacement{}, &warnings)
		if err != nil || got != destination {
			t.Fatalf("checkout = %q, %v; want %q", got, err, destination)
		}
		assertBranch(t, destination, "conveyor/task-dirty")
		if want := "warning: primary checkout " + fixture.primary + " has uncommitted changes\n"; warnings.String() != want {
			t.Fatalf("warnings = %q, want %q", warnings.String(), want)
		}
		before.assertUnchanged(t)
	})

	t.Run("in-progress operation", func(t *testing.T) {
		fixture := newGitFixture(t)
		marker := mustGitOutput(t, fixture.primary, "rev-parse", "--git-path", "sequencer")
		if !filepath.IsAbs(marker) {
			marker = filepath.Join(fixture.primary, marker)
		}
		if err := os.MkdirAll(marker, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := checkoutTask(context.Background(), "conveyor/task-operation", "main", "conveyor", fixture.origin, "operation", filepath.Join(fixture.tmp, "operation-task"))
		if err == nil || !strings.Contains(err.Error(), "Git operation sequencer is in progress") {
			t.Fatalf("checkout error = %v", err)
		}
	})

	t.Run("unregistered destination", func(t *testing.T) {
		fixture := newGitFixture(t)
		destination := filepath.Join(fixture.tmp, "occupied")
		if err := os.Mkdir(destination, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := checkoutTask(context.Background(), "conveyor/task-occupied", "main", "conveyor", fixture.origin, "occupied", destination)
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("checkout error = %v", err)
		}
	})
}

func TestCheckoutIgnoresHarnessScratchButRejectsOtherExhaust(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	ignore, err := os.ReadFile(filepath.Join(filepath.Dir(currentFile), "..", "..", ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}

	fixture := newGitFixture(t)
	writeFile(t, filepath.Join(fixture.primary, ".gitignore"), string(ignore))
	mustGit(t, fixture.primary, "add", ".gitignore")
	mustGit(t, fixture.primary, "commit", "-m", "test fixture ignores")
	mustGit(t, fixture.primary, "push", "origin", "main")

	if err := os.Mkdir(filepath.Join(fixture.primary, ".codex-go-cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fixture.primary, ".codex-go-cache", "entry"), "ignored\n")
	branch := "conveyor/task-ignored-harness-scratch"
	destination, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "ignored-harness-scratch", "")
	if err != nil {
		t.Fatalf("ignored primary scratch blocked checkout: %v", err)
	}

	if err := os.Mkdir(filepath.Join(destination, ".codex-go-cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(destination, ".codex-go-cache", "entry"), "ignored\n")
	if _, err = checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "ignored-harness-scratch", ""); err != nil {
		t.Fatalf("ignored task-worktree scratch blocked checkout: %v", err)
	}

	if err := os.Mkdir(filepath.Join(destination, "unignored-exhaust"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(destination, "unignored-exhaust", "entry"), "visible\n")
	if _, err = checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "ignored-harness-scratch", ""); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("unignored task-worktree exhaust was accepted: %v", err)
	}
}

func TestCheckoutRejectsDivergentLocalAndRemoteTaskBranches(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-diverged"
	localHead := fixture.createLocalBranch(t, branch, "local.txt", "local\n")
	fixture.createRemoteBranch(t, branch, "remote.txt", "remote\n")
	destination := filepath.Join(fixture.tmp, "diverged")

	_, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "diverged", destination)
	if err == nil || !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("checkout error = %v", err)
	}
	if head := mustGitOutput(t, fixture.primary, "rev-parse", branch); head != localHead {
		t.Fatalf("divergent local branch changed: got %s want %s", head, localHead)
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("destination created for divergent branch: %v", statErr)
	}
}

func TestCheckoutRejectsDirtyRegisteredTaskWorktree(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-dirty-target"
	destination, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "dirty-target", "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(destination, "uncommitted.txt"), "keep\n")
	_, err = checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "dirty-target", "")
	if err == nil || !strings.Contains(err.Error(), "task worktree") || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("checkout error = %v", err)
	}
	assertFile(t, filepath.Join(destination, "uncommitted.txt"))
}

func TestCheckoutRejectsAssignedBranchInSharedPrimaryCheckout(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-primary"
	mustGit(t, fixture.primary, "checkout", "-b", branch, "origin/main")
	primaryHead := mustGitOutput(t, fixture.primary, "rev-parse", "HEAD")

	_, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "primary", "")
	if err == nil || !strings.Contains(err.Error(), "shared primary checkout") {
		t.Fatalf("checkout error = %v", err)
	}
	assertBranch(t, fixture.primary, branch)
	if head := mustGitOutput(t, fixture.primary, "rev-parse", "HEAD"); head != primaryHead {
		t.Fatalf("primary task branch changed: got %s want %s", head, primaryHead)
	}
}

// A dirty primary that holds the task branch is refused before any fetch or
// worktree creation, and its branch, HEAD, and files stay as they were.
func TestCheckoutRefusesTaskBranchHeldByDirtyPrimary(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-dirty-primary-branch"
	mustGit(t, fixture.primary, "checkout", "-b", branch, "origin/main")
	primaryHead := mustGitOutput(t, fixture.primary, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(fixture.primary, "README.md"), "operator edit\n")
	writeFile(t, filepath.Join(fixture.primary, "notes.txt"), "operator notes\n")
	status := mustGitOutput(t, fixture.primary, "status", "--porcelain", "--untracked-files=normal")
	destination := filepath.Join(fixture.tmp, "dirty-primary-branch")

	_, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "dirty-primary-branch", destination)
	if err == nil || !strings.Contains(err.Error(), "primary checkout") {
		t.Fatalf("checkout error = %v", err)
	}
	assertBranch(t, fixture.primary, branch)
	if head := mustGitOutput(t, fixture.primary, "rev-parse", "HEAD"); head != primaryHead {
		t.Fatalf("primary HEAD changed: got %s want %s", head, primaryHead)
	}
	if got := mustGitOutput(t, fixture.primary, "status", "--porcelain", "--untracked-files=normal"); got != status {
		t.Fatalf("primary status changed: got %q want %q", got, status)
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("destination created for a branch held by the primary: %v", statErr)
	}
	if worktrees := mustGitOutput(t, fixture.primary, "worktree", "list", "--porcelain"); strings.Count(worktrees, "worktree ") != 1 {
		t.Fatalf("worktree registered for a branch held by the primary:\n%s", worktrees)
	}
}

// A conflicted merge leaves the primary both dirty and mid-operation. The
// in-progress refusal is checked first and names the operation. The
// uncommitted files alone would only cause a warning (DEC-284).
func TestCheckoutNamesInProgressMergeInDirtyPrimary(t *testing.T) {
	fixture := newGitFixture(t)
	mustGit(t, fixture.primary, "checkout", "-b", "side")
	writeFile(t, filepath.Join(fixture.primary, "README.md"), "side\n")
	mustGit(t, fixture.primary, "commit", "-am", "side")
	mustGit(t, fixture.primary, "checkout", "main")
	writeFile(t, filepath.Join(fixture.primary, "README.md"), "main edit\n")
	mustGit(t, fixture.primary, "commit", "-am", "main edit")
	merge := exec.Command("git", "merge", "side")
	merge.Dir = fixture.primary
	if out, err := merge.CombinedOutput(); err == nil {
		t.Fatalf("merge unexpectedly succeeded: %s", out)
	}
	conflicted, err := os.ReadFile(filepath.Join(fixture.primary, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	branch := "conveyor/task-merge-in-progress"
	destination := filepath.Join(fixture.tmp, "merge-in-progress")

	_, err = checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "merge-in-progress", destination)
	if err == nil || !strings.Contains(err.Error(), "Git operation MERGE_HEAD is in progress") {
		t.Fatalf("checkout error = %v", err)
	}
	if !gitRefExists(context.Background(), fixture.primary, "MERGE_HEAD") {
		t.Fatal("primary merge state was cleared")
	}
	if after, err := os.ReadFile(filepath.Join(fixture.primary, "README.md")); err != nil || string(after) != string(conflicted) {
		t.Fatalf("primary conflicted file changed: %q (%v)", after, err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
		t.Fatal("task branch created during an in-progress primary merge")
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("destination created during an in-progress primary merge: %v", statErr)
	}
}

func TestCheckoutAdoptsExplicitDedicatedClone(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-dedicated-clone"
	dedicated := filepath.Join(fixture.tmp, "dedicated-clone")
	mustGit(t, fixture.primary, "worktree", "add", "-b", branch, dedicated, "origin/main")

	got, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "dedicated-clone", dedicated)
	if err != nil {
		t.Fatal(err)
	}
	if got != dedicated {
		t.Fatalf("dedicated clone path = %q, want %q", got, dedicated)
	}
}

func TestCheckoutRefusesPrimaryCheckoutAsDestination(t *testing.T) {
	fixture := newGitFixture(t)
	_, err := checkoutTask(context.Background(), "conveyor/task-primary-dest", "main", "conveyor", fixture.origin, "primary-dest", fixture.primary)
	if err == nil || !strings.Contains(err.Error(), "primary checkout") {
		t.Fatalf("checkout error = %v", err)
	}
}

func TestCheckoutReusesAssignedWorktreeWithDirtyPrimary(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-reuse-dirty-primary"
	path, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "reuse-dirty-primary", "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fixture.primary, "unrelated.txt"), "primary dirt\n")
	got, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "reuse-dirty-primary", "")
	if err != nil {
		t.Fatalf("reuse with dirty primary: %v", err)
	}
	if got != path {
		t.Fatalf("reuse path = %q want %q", got, path)
	}
}

func TestCheckoutReusesAssignedWorktreeBlockedByPrimarySequencer(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-reuse-sequencer"
	if _, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "reuse-sequencer", ""); err != nil {
		t.Fatal(err)
	}
	marker := mustGitOutput(t, fixture.primary, "rev-parse", "--git-path", "sequencer")
	if !filepath.IsAbs(marker) {
		marker = filepath.Join(fixture.primary, marker)
	}
	if err := os.MkdirAll(marker, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "reuse-sequencer", "")
	if err == nil || !strings.Contains(err.Error(), "Git operation sequencer is in progress") {
		t.Fatalf("checkout error = %v", err)
	}
}

func TestCheckoutCustomAssignmentUsesDistinctImplicitDestination(t *testing.T) {
	fixture := newGitFixture(t)
	taskID := "custom-dest"
	previous, err := checkoutTask(context.Background(), "conveyor/task-custom-dest", "main", "conveyor", fixture.origin, taskID, "")
	if err != nil {
		t.Fatal(err)
	}
	custom, err := checkoutTask(context.Background(), "feature/adopt", "main", "conveyor", fixture.origin, taskID, "")
	if err != nil {
		t.Fatal(err)
	}
	wantCustom := filepath.Join(filepath.Dir(previous), "conveyor-task-custom-dest-feature-adopt")
	if custom != wantCustom {
		t.Fatalf("custom dest = %q want %q", custom, wantCustom)
	}
	if custom == previous {
		t.Fatal("custom assignment reused previous-name worktree")
	}
	if _, err := os.Stat(previous); err != nil {
		t.Fatalf("previous-name worktree was removed: %v", err)
	}
	if !gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-custom-dest") {
		t.Fatal("previous-name branch was deleted")
	}
}

func TestCheckoutRefusesDestinationOccupiedByOtherBranch(t *testing.T) {
	fixture := newGitFixture(t)
	occupied := filepath.Join(fixture.tmp, "occupied-dest")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "other/branch", occupied, "origin/main")
	_, err := checkoutTask(context.Background(), "conveyor/task-collision", "main", "conveyor", fixture.origin, "collision", occupied)
	if err == nil || !strings.Contains(err.Error(), "already a registered worktree") || !strings.Contains(err.Error(), "other/branch") {
		t.Fatalf("checkout error = %v", err)
	}
}

func TestImplicitCheckoutDestinationKeepsDefaultAndSanitizesCustom(t *testing.T) {
	root := filepath.Join(t.TempDir(), "worktrees")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := implicitCheckoutDestination(root, "conveyor", "task-1", "conveyor/task-task-1")
	if err != nil || got != filepath.Join(root, "conveyor-task-task-1") {
		t.Fatalf("default dest = %q err=%v", got, err)
	}
	got, err = implicitCheckoutDestination(root, "conveyor", "task-1", "feature/adopt")
	if err != nil || got != filepath.Join(root, "conveyor-task-task-1-feature-adopt") {
		t.Fatalf("custom dest = %q err=%v", got, err)
	}
}
func TestOtherOpenTaskHoldingBranch(t *testing.T) {
	tasks := []core.Task{
		{ID: "self", Repo: "conveyor", Branch: "feature/x", State: core.TaskQueued},
		{ID: "done", Repo: "conveyor", Branch: "feature/x", State: core.TaskMerged},
		{ID: "other-repo", Repo: "other", Branch: "feature/x", State: core.TaskQueued},
		{ID: "open", Repo: "conveyor", Branch: "feature/x", State: core.TaskQueued},
	}
	other, occupied := otherOpenTaskHoldingBranch(tasks, "self", "conveyor", "feature/x")
	if !occupied || other != "open" {
		t.Fatalf("occupancy = %q %v", other, occupied)
	}
	if other, occupied := otherOpenTaskHoldingBranch(tasks, "self", "conveyor", "feature/missing"); occupied || other != "" {
		t.Fatalf("missing branch occupancy = %q %v", other, occupied)
	}
}

func TestMaybeAttachOperatorCheckoutFromNonPrimaryThenAdopt(t *testing.T) {
	fixture := newGitFixture(t)
	path := filepath.Join(fixture.tmp, "operator-tree")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "feature/adopt", path, "origin/main")
	t.Chdir(path)

	var posts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tasks/task-1/branch" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["branch"] != "feature/adopt" {
			t.Fatalf("branch = %q", body["branch"])
		}
		posts++
		_ = json.NewEncoder(w).Encode(core.Task{ID: "task-1", Branch: "feature/adopt"})
	}))
	defer server.Close()

	assigned := "conveyor/task-task-1"
	got, err := maybeAttachOperatorCheckout(context.Background(), &client{base: server.URL, token: "secret-token", workspace: "demo"}, "task-1", assigned, "conveyor", fixture.origin)
	if err != nil || got != "feature/adopt" || posts != 1 {
		t.Fatalf("attach = %q posts=%d err=%v", got, posts, err)
	}
	adopted, err := checkoutTask(context.Background(), got, "main", "conveyor", fixture.origin, "task-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if adopted != path {
		t.Fatalf("adopted = %q want %q", adopted, path)
	}
	previousName := filepath.Join(fixture.tmp, ".conveyor", "worktrees", "conveyor-task-task-1")
	if _, err := os.Stat(previousName); !os.IsNotExist(err) {
		t.Fatalf("created previous-name worktree: %v", err)
	}
}

func TestMaybeAttachOperatorCheckoutRefusesPrimary(t *testing.T) {
	fixture := newGitFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected attach request %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	c := &client{base: server.URL, token: "secret-token", workspace: "demo"}
	assigned := "conveyor/task-primary-refuse"
	got, err := maybeAttachOperatorCheckout(context.Background(), c, "primary-refuse", assigned, "conveyor", fixture.origin)
	if err == nil || !strings.Contains(err.Error(), "primary checkout") || got != assigned {
		t.Fatalf("primary attach = %q err=%v", got, err)
	}
}

func TestMaybeAttachOperatorCheckoutSkipsMatchingHead(t *testing.T) {
	fixture := newGitFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected attach request %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	c := &client{base: server.URL, token: "secret-token", workspace: "demo"}
	assigned := "conveyor/task-head-eq"
	path := filepath.Join(fixture.tmp, "matching-head")
	mustGit(t, fixture.primary, "worktree", "add", "-b", assigned, path, "origin/main")
	t.Chdir(path)
	got, err := maybeAttachOperatorCheckout(context.Background(), c, "head-eq", assigned, "conveyor", fixture.origin)
	if err != nil || got != assigned {
		t.Fatalf("matching HEAD skip = %q err=%v", got, err)
	}
}

// conveyor checkout reads the assignment from the task with the caller's
// credential and ignores every launcher variable: it takes and releases the
// writer lock, creates the worktree under the configured location, makes no
// checkpoint commit, and sends no write request (req-delegated-execution
// REQ-3; DEC-97(1); component-attempt-checkpoints).
func TestCheckoutTakesWriterLockWithoutLauncherEnvironment(t *testing.T) {
	fixture := newGitFixture(t)
	outsideRoot := filepath.Join(t.TempDir(), "launcher-root")
	for key, value := range map[string]string{
		"CONVEYOR_TASK_ID":                 "env-task",
		"CONVEYOR_TASK_BRANCH":             "conveyor/task-stale-task",
		"CONVEYOR_TASK_BASE_BRANCH":        "stale-base",
		"CONVEYOR_TASK_REPO":               "stale-repo",
		"CONVEYOR_TASK_REPO_URL":           "https://example.invalid/stale.git",
		"CONVEYOR_PREDECESSOR":             `{"task_id":"env-task","branch":"conveyor/task-env-task"}`,
		"CONVEYOR_PREVIOUS_WORK_ORDER_ID":  "env-task-implement-1",
		"CONVEYOR_PREVIOUS_ATTEMPT_ID":     "attempt-previous",
		"CONVEYOR_CURRENT_ATTEMPT_ID":      "attempt-current",
		"CONVEYOR_PREVIOUS_ATTEMPT_REASON": "stale failure",
		"CONVEYOR_WORK_ORDER_ID":           "env-task-implement-1",
		"CONVEYOR_SESSION_ID":              "session-current",
		"CONVEYOR_WORKTREE_ROOT":           outsideRoot,
		"CONVEYOR_WRITER_GENERATION":       "stale-generation",
		"CONVEYOR_WRITER_PATH":             filepath.Join(outsideRoot, "stale-writer.json"),
	} {
		t.Setenv(key, value)
	}
	var writes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes = append(writes, r.Method+" "+r.URL.Path)
			http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/v1/tasks/env-task":
			_ = json.NewEncoder(w).Encode(core.Task{ID: "env-task", Workspace: "demo", Repo: "conveyor", Branch: "conveyor/task-env-task", BaseBranch: "main", State: core.TaskRunning})
		case "/v1/workspace/config":
			_ = json.NewEncoder(w).Encode(config.VersionedDocument{Document: config.WorkspaceDocument{Repos: []config.Repo{{Name: "conveyor", URL: fixture.origin}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "checkout-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	root := filepath.Join(fixture.tmp, "configured-root")
	t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, "  mode: machine\n  root: "+root+"\n"))

	cmd := checkoutCmd()
	cmd.SetArgs([]string{"env-task"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(root, "conveyor-task-env-task")
	assertBranch(t, worktree, "conveyor/task-env-task")
	if head, base := mustGitOutput(t, worktree, "rev-parse", "HEAD"), mustGitOutput(t, fixture.primary, "rev-parse", "origin/main"); head != base {
		t.Fatalf("checkout HEAD = %s, want the fresh base %s with no checkpoint commit", head, base)
	}
	if _, err := os.Stat(outsideRoot); !os.IsNotExist(err) {
		t.Fatalf("launcher worktree root was used: %v", err)
	}
	if len(writes) != 0 {
		t.Fatalf("checkout sent writes %v", writes)
	}
	writerPath, err := worktreeWriterPath(context.Background(), fixture.primary, "conveyor/task-env-task", "conveyor", fixture.origin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lock, err := acquireWorktreeWriter(ctx, writerPath)
	if err != nil {
		t.Fatalf("writer lock still held after checkout: %v", err)
	}
	lock.close()
}

func TestMaybeAttachOperatorCheckoutRefusalsPreserveAssignment(t *testing.T) {
	fixture := newGitFixture(t)
	assigned := "conveyor/task-refuse"
	path := filepath.Join(fixture.tmp, "refuse-tree")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "feature/refuse", path, "origin/main")

	t.Run("identity", func(t *testing.T) {
		t.Chdir(path)
		other := filepath.Join(fixture.tmp, "other-origin.git")
		mustGit(t, "", "init", "--bare", "--initial-branch=main", other)
		got, err := maybeAttachOperatorCheckout(context.Background(), &client{token: "secret-token"}, "refuse", assigned, "conveyor", other)
		if err == nil || !strings.Contains(err.Error(), "repository identity mismatch") || got != assigned {
			t.Fatalf("identity = %q err=%v", got, err)
		}
	})
	t.Run("dirty", func(t *testing.T) {
		t.Chdir(path)
		writeFile(t, filepath.Join(path, "dirty.txt"), "keep\n")
		t.Cleanup(func() { _ = os.Remove(filepath.Join(path, "dirty.txt")) })
		got, err := maybeAttachOperatorCheckout(context.Background(), &client{token: "secret-token"}, "refuse", assigned, "conveyor", fixture.origin)
		if err == nil || !strings.Contains(err.Error(), "uncommitted") || got != assigned {
			t.Fatalf("dirty = %q err=%v", got, err)
		}
	})
	t.Run("detached", func(t *testing.T) {
		t.Chdir(path)
		mustGit(t, path, "checkout", "--detach")
		t.Cleanup(func() { mustGit(t, path, "checkout", "feature/refuse") })
		got, err := maybeAttachOperatorCheckout(context.Background(), &client{token: "secret-token"}, "refuse", assigned, "conveyor", fixture.origin)
		if err == nil || !strings.Contains(err.Error(), "detached HEAD") || got != assigned {
			t.Fatalf("detached = %q err=%v", got, err)
		}
	})
	t.Run("missing branch", func(t *testing.T) {
		unborn := filepath.Join(fixture.tmp, "unborn-tree")
		mustGit(t, fixture.primary, "worktree", "add", "--orphan", "-b", "feature/unborn", unborn)
		t.Chdir(unborn)
		got, err := maybeAttachOperatorCheckout(context.Background(), &client{token: "secret-token"}, "refuse", assigned, "conveyor", fixture.origin)
		if err == nil || !strings.Contains(err.Error(), "does not exist") || got != assigned {
			t.Fatalf("missing branch = %q err=%v", got, err)
		}
	})
	t.Run("in-progress operation", func(t *testing.T) {
		t.Chdir(path)
		mergeHead := mustGitOutput(t, path, "rev-parse", "--git-path", "MERGE_HEAD")
		if !filepath.IsAbs(mergeHead) {
			mergeHead = filepath.Join(path, mergeHead)
		}
		writeFile(t, mergeHead, mustGitOutput(t, path, "rev-parse", "HEAD")+"\n")
		t.Cleanup(func() { _ = os.Remove(mergeHead) })
		got, err := maybeAttachOperatorCheckout(context.Background(), &client{token: "secret-token"}, "refuse", assigned, "conveyor", fixture.origin)
		if err == nil || !strings.Contains(err.Error(), "in progress") || got != assigned {
			t.Fatalf("in-progress operation = %q err=%v", got, err)
		}
	})
	t.Run("server refusal", func(t *testing.T) {
		t.Chdir(path)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "pull_request_recorded", "message": "pull request recorded"})
		}))
		defer server.Close()
		got, err := maybeAttachOperatorCheckout(context.Background(), &client{base: server.URL, token: "secret-token", workspace: "demo"}, "refuse", assigned, "conveyor", fixture.origin)
		if err == nil || !strings.Contains(err.Error(), "pull_request_recorded") || got != assigned {
			t.Fatalf("server = %q err=%v", got, err)
		}
	})
}

func TestDoneCleansOnlyClosedTasksAndRetainsBranches(t *testing.T) {
	fixture := newGitFixture(t)
	branch := "conveyor/task-cleanup"
	destination, err := checkoutTask(context.Background(), branch, "main", "conveyor", fixture.origin, "cleanup", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := removeTaskWorktree(context.Background(), branch, core.TaskRunning); err == nil || !strings.Contains(err.Error(), "merged or closed") {
		t.Fatalf("active cleanup error = %v", err)
	}
	leaked := exec.Command("sh", "-c", "exec sleep 30")
	leaked.Dir = destination
	if err := leaked.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = leaked.Process.Kill()
		_ = leaked.Wait()
	})
	result, err := removeTaskWorktree(context.Background(), branch, core.TaskMerged)
	if err != nil {
		t.Fatal(err)
	}
	if result.Worktree != "removed" || result.Branch != "retained" || result.Path != destination {
		t.Fatalf("cleanup result = %+v", result)
	}
	warnings := strings.Join(result.ProcessWarnings, "\n")
	if !strings.Contains(warnings, strconv.Itoa(leaked.Process.Pid)) || !strings.Contains(warnings, destination) {
		t.Fatalf("cleanup warnings do not identify process %d at %s: %q", leaked.Process.Pid, destination, warnings)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if !gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
		t.Fatal("cleanup deleted the task branch")
	}
	result, err = removeTaskWorktree(context.Background(), branch, core.TaskMerged)
	if err != nil {
		t.Fatal(err)
	}
	if result.Worktree != "skipped" || result.Branch != "retained" {
		t.Fatalf("idempotent cleanup result = %+v", result)
	}
}

func TestDoneRefusesDirtyWorktreeAndHandlesMissingDirectory(t *testing.T) {
	fixture := newGitFixture(t)
	dirtyBranch := "conveyor/task-dirty-cleanup"
	dirtyPath, err := checkoutTask(context.Background(), dirtyBranch, "main", "conveyor", fixture.origin, "dirty-cleanup", "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dirtyPath, "dirty.txt"), "keep\n")
	if _, err := removeTaskWorktree(context.Background(), dirtyBranch, core.TaskClosed); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("dirty cleanup error = %v", err)
	}
	assertFile(t, filepath.Join(dirtyPath, "dirty.txt"))

	missingBranch := "conveyor/task-missing-directory"
	missingPath, err := checkoutTask(context.Background(), missingBranch, "main", "conveyor", fixture.origin, "missing-directory", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(missingPath); err != nil {
		t.Fatal(err)
	}
	result, err := removeTaskWorktree(context.Background(), missingBranch, core.TaskClosed)
	if err != nil {
		t.Fatal(err)
	}
	if result.Worktree != "pruned" || result.Branch != "retained" {
		t.Fatalf("missing-directory cleanup result = %+v", result)
	}
}

// checkoutTask checks out under the fixture's machine-mode worktree location,
// $HOME/.conveyor/worktrees; newGitFixture redirects HOME.
func checkoutTask(ctx context.Context, branch, base, repo, repoURL, taskID, destination string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return checkoutTaskAtRoot(ctx, branch, base, repo, repoURL, taskID, destination, config.DefaultWorktreeRoot(home))
}

func newGitFixture(t *testing.T) gitFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmp)
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	primary := filepath.Join(tmp, "primary")
	mustGit(t, "", "init", "--bare", "--initial-branch=main", origin)
	mustGit(t, "", "init", "-b", "main", seed)
	configureGitUser(t, seed)
	writeFile(t, filepath.Join(seed, "README.md"), "main\n")
	mustGit(t, seed, "add", ".")
	mustGit(t, seed, "commit", "-m", "initial")
	mustGit(t, seed, "remote", "add", "origin", origin)
	mustGit(t, seed, "push", "-u", "origin", "main")
	mustGit(t, "", "clone", origin, primary)
	configureGitUser(t, primary)
	t.Chdir(primary)
	return gitFixture{tmp: tmp, origin: origin, primary: primary, seed: seed}
}

func (f gitFixture) advanceMain(t *testing.T, name, contents string) string {
	t.Helper()
	writeFile(t, filepath.Join(f.seed, name), contents)
	mustGit(t, f.seed, "add", name)
	mustGit(t, f.seed, "commit", "-m", "advance main")
	mustGit(t, f.seed, "push", "origin", "main")
	return mustGitOutput(t, f.seed, "rev-parse", "HEAD")
}

func (f gitFixture) createLocalBranch(t *testing.T, branch, name, contents string) string {
	t.Helper()
	path := filepath.Join(f.tmp, strings.ReplaceAll(branch, "/", "-")+"-local")
	mustGit(t, f.primary, "fetch", "origin", "main")
	mustGit(t, f.primary, "worktree", "add", "-b", branch, path, "origin/main")
	writeFile(t, filepath.Join(path, name), contents)
	mustGit(t, path, "add", name)
	mustGit(t, path, "commit", "-m", "local task commit")
	head := mustGitOutput(t, path, "rev-parse", "HEAD")
	mustGit(t, f.primary, "worktree", "remove", path)
	return head
}

func (f gitFixture) createRemoteBranch(t *testing.T, branch, name, contents string) string {
	t.Helper()
	path := filepath.Join(f.tmp, strings.ReplaceAll(branch, "/", "-")+"-remote")
	mustGit(t, "", "clone", f.origin, path)
	configureGitUser(t, path)
	mustGit(t, path, "checkout", "-b", branch, "origin/main")
	writeFile(t, filepath.Join(path, name), contents)
	mustGit(t, path, "add", name)
	mustGit(t, path, "commit", "-m", "remote task commit")
	mustGit(t, path, "push", "-u", "origin", branch)
	return mustGitOutput(t, path, "rev-parse", "HEAD")
}

func configureGitUser(t *testing.T, dir string) {
	t.Helper()
	mustGit(t, dir, "config", "user.name", "test")
	mustGit(t, dir, "config", "user.email", "test@example.com")
}

func assertPrimaryUntouched(t *testing.T, primary, wantHead string) {
	t.Helper()
	assertBranch(t, primary, "main")
	if head := mustGitOutput(t, primary, "rev-parse", "HEAD"); head != wantHead {
		t.Fatalf("primary HEAD changed: got %s want %s", head, wantHead)
	}
	if status := mustGitOutput(t, primary, "status", "--porcelain"); status != "" {
		t.Fatalf("primary files changed: %s", status)
	}
}

func assertBranch(t *testing.T, dir, want string) {
	t.Helper()
	if got := mustGitOutput(t, dir, "branch", "--show-current"); got != want {
		t.Fatalf("branch = %q, want %q", got, want)
	}
}

func assertFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected file %s: %v", path, err)
	}
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	_ = mustGitOutput(t, dir, args...)
}

// worktreeLocationTestConfig writes a valid local execution document from the
// example with its worktree_location block replaced by location (or removed
// when location is empty).
func worktreeLocationTestConfig(t *testing.T, location string) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	example, err := os.ReadFile(filepath.Join(filepath.Dir(source), "..", "..", "conveyor.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	skipping := false
	for _, line := range strings.Split(string(example), "\n") {
		if strings.HasPrefix(line, "worktree_location:") {
			skipping = true
			continue
		}
		if skipping && (strings.HasPrefix(line, " ") || line == "") {
			continue
		}
		skipping = false
		kept = append(kept, line)
	}
	document := strings.Join(kept, "\n")
	if location != "" {
		document += "\nworktree_location:\n" + location
	}
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func stubCheckoutTerminals(t *testing.T, stdin, stdout bool) {
	t.Helper()
	previous := streamIsTerminal
	streamIsTerminal = func(file *os.File) bool {
		switch file {
		case os.Stdin:
			return stdin
		case os.Stdout:
			return stdout
		}
		return false
	}
	t.Cleanup(func() { streamIsTerminal = previous })
}

func stubWorktreeLocationPrompt(t *testing.T, prompt func(repositoryPath, machinePath string) (config.WorktreeLocation, error)) {
	t.Helper()
	previous := promptWorktreeLocation
	promptWorktreeLocation = func(_ io.Reader, _ io.Writer, repositoryPath, machinePath string) (config.WorktreeLocation, error) {
		return prompt(repositoryPath, machinePath)
	}
	t.Cleanup(func() { promptWorktreeLocation = previous })
}

func checkoutWithLocationConfig(t *testing.T, fixture gitFixture, configPath, taskID, destination string) (string, error) {
	t.Helper()
	placement, err := checkoutWorktreePlacement(configPath)
	if err != nil {
		return "", err
	}
	return checkoutTaskWithPlacement(context.Background(), "conveyor/task-"+taskID, "main", "conveyor", fixture.origin, taskID, destination, placement, io.Discard)
}

func TestCheckoutWorktreeLocationNonInteractiveRefusesAndCreatesNothing(t *testing.T) {
	fixture := newGitFixture(t)
	stubCheckoutTerminals(t, false, false)
	stubWorktreeLocationPrompt(t, func(string, string) (config.WorktreeLocation, error) {
		t.Fatal("non-interactive checkout prompted")
		return config.WorktreeLocation{}, nil
	})
	configPath := filepath.Join(fixture.tmp, "missing", "conveyor.yaml")
	_, err := checkoutWithLocationConfig(t, fixture, configPath, "unconfigured", "")
	if err == nil {
		t.Fatal("checkout without a worktree location succeeded")
	}
	for _, want := range []string{"no worktree location is configured", "repository (", "machine (", "conveyor config set worktree_location repository --config " + configPath, "conveyor config set worktree_location machine --config " + configPath} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-unconfigured") {
		t.Fatal("task branch created without a worktree location")
	}
	for _, path := range []string{filepath.Join(fixture.tmp, ".conveyor", "worktrees"), filepath.Join(fixture.primary, "_worktrees"), configPath} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("%s exists after refused checkout: %v", path, statErr)
		}
	}
}

func TestCheckoutWorktreeLocationOneTerminalStreamDoesNotPrompt(t *testing.T) {
	for _, streams := range [][2]bool{{true, false}, {false, true}} {
		fixture := newGitFixture(t)
		stubCheckoutTerminals(t, streams[0], streams[1])
		stubWorktreeLocationPrompt(t, func(string, string) (config.WorktreeLocation, error) {
			t.Fatalf("checkout prompted with stdin terminal=%v stdout terminal=%v", streams[0], streams[1])
			return config.WorktreeLocation{}, nil
		})
		_, err := checkoutWithLocationConfig(t, fixture, worktreeLocationTestConfig(t, ""), "one-stream", "")
		if err == nil || !strings.Contains(err.Error(), "no worktree location is configured") {
			t.Fatalf("stdin=%v stdout=%v error = %v", streams[0], streams[1], err)
		}
	}
}

func TestCheckoutWorktreeLocationInteractivePromptPersistsChoice(t *testing.T) {
	fixture := newGitFixture(t)
	stubCheckoutTerminals(t, true, true)
	var shownRepository, shownMachine string
	prompts := 0
	stubWorktreeLocationPrompt(t, func(repositoryPath, machinePath string) (config.WorktreeLocation, error) {
		prompts++
		shownRepository, shownMachine = repositoryPath, machinePath
		return config.WorktreeLocation{Mode: config.WorktreeLocationRepository}, nil
	})
	configPath := worktreeLocationTestConfig(t, "")
	got, err := checkoutWithLocationConfig(t, fixture, configPath, "interactive", "")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(fixture.primary, "_worktrees", "conveyor-task-interactive")
	if got != want || shownRepository != want || shownMachine != filepath.Join(fixture.tmp, ".conveyor", "worktrees", "conveyor-task-interactive") {
		t.Fatalf("path=%q shown repository=%q machine=%q, want %q", got, shownRepository, shownMachine, want)
	}
	loaded, err := config.LoadClient(configPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if location, ok := loaded.ConfiguredWorktreeLocation(); !ok || location != (config.WorktreeLocation{Mode: config.WorktreeLocationRepository, Dir: "_worktrees"}) {
		t.Fatalf("persisted location = %+v, %v", location, ok)
	}
	if _, err = checkoutWithLocationConfig(t, fixture, configPath, "second", ""); err != nil {
		t.Fatal(err)
	}
	if prompts != 1 {
		t.Fatalf("prompted %d times, want once", prompts)
	}
}

func TestCheckoutWorktreeLocationRepositoryModeExcludesBeforeCleanlinessCheck(t *testing.T) {
	fixture := newGitFixture(t)
	configPath := worktreeLocationTestConfig(t, "  mode: repository\n")
	// Checkout adds the local exclude entry before it reads the primary's
	// condition, so a leftover container does not count as untracked files.
	if err := os.MkdirAll(filepath.Join(fixture.primary, "_worktrees", "leftover"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fixture.primary, "_worktrees", "leftover", "notes.txt"), "left\n")
	got, err := checkoutWithLocationConfig(t, fixture, configPath, "repo-mode", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(fixture.primary, "_worktrees", "conveyor-task-repo-mode"); got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if _, err = checkoutWithLocationConfig(t, fixture, configPath, "repo-mode-two", ""); err != nil {
		t.Fatal(err)
	}
	exclude, err := os.ReadFile(filepath.Join(fixture.primary, ".git", "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(exclude), "_worktrees/\n"); count != 1 {
		t.Fatalf("exclude entry count = %d in %q", count, exclude)
	}
	if status := mustGitOutput(t, fixture.primary, "status", "--porcelain", "--untracked-files=normal"); status != "" {
		t.Fatalf("primary status after in-repository checkouts = %q", status)
	}
}

func TestCheckoutWorktreeLocationNamesMissingExcludeEntry(t *testing.T) {
	fixture := newGitFixture(t)
	configPath := worktreeLocationTestConfig(t, "  mode: repository\n")
	if _, err := checkoutWithLocationConfig(t, fixture, configPath, "named-first", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.primary, ".git", "info", "exclude"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := checkoutWithLocationConfig(t, fixture, configPath, "named-second", filepath.Join(fixture.tmp, "explicit"))
	if err == nil || !strings.Contains(err.Error(), "in-repository worktree directory _worktrees/ is not excluded") || !strings.Contains(err.Error(), "conveyor checkout named-second") {
		t.Fatalf("error = %v", err)
	}
}

func TestCheckoutWorktreeLocationRefusesTrackedDirectory(t *testing.T) {
	fixture := newGitFixture(t)
	if err := os.MkdirAll(filepath.Join(fixture.primary, "_worktrees"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fixture.primary, "_worktrees", "tracked.txt"), "tracked\n")
	mustGit(t, fixture.primary, "add", "_worktrees/tracked.txt")
	mustGit(t, fixture.primary, "commit", "-m", "track the container")
	_, err := checkoutWithLocationConfig(t, fixture, worktreeLocationTestConfig(t, "  mode: repository\n"), "tracked", "")
	if err == nil || !strings.Contains(err.Error(), "holds tracked files") {
		t.Fatalf("error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-tracked") {
		t.Fatal("task branch created for a tracked container")
	}
}

func TestCheckoutWorktreeLocationRefusesEscapingSymlink(t *testing.T) {
	fixture := newGitFixture(t)
	outside := filepath.Join(fixture.tmp, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(fixture.primary, "_worktrees")); err != nil {
		t.Fatal(err)
	}
	_, err := checkoutWithLocationConfig(t, fixture, worktreeLocationTestConfig(t, "  mode: repository\n"), "escape", "")
	if err == nil || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("error = %v", err)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-escape") {
		t.Fatal("task branch created through an escaping container")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("worktree created outside the repository: %v", entries)
	}
}

func TestCheckoutWorktreeLocationMachineRootAndPathPrecedence(t *testing.T) {
	fixture := newGitFixture(t)
	root := filepath.Join(fixture.tmp, "machine-trees")
	configPath := worktreeLocationTestConfig(t, "  mode: machine\n  root: "+root+"\n")
	got, err := checkoutWithLocationConfig(t, fixture, configPath, "machine", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "conveyor-task-machine"); got != want {
		t.Fatalf("machine path = %q, want %q", got, want)
	}
	explicit := filepath.Join(fixture.tmp, "explicit-path")
	if got, err = checkoutWithLocationConfig(t, fixture, configPath, "explicit", explicit); err != nil || got != explicit {
		t.Fatalf("--path = %q, %v; want %q", got, err, explicit)
	}
	// A launcher's forwarded container is no longer read (DEC-97(1)).
	t.Setenv("CONVEYOR_WORKTREE_ROOT", filepath.Join(fixture.tmp, "forwarded"))
	if got, err = checkoutWithLocationConfig(t, fixture, configPath, "forwarded", ""); err != nil || filepath.Dir(got) == filepath.Join(fixture.tmp, "forwarded") {
		t.Fatalf("forwarded path = %q, %v; want the configured location", got, err)
	}
}

func TestCheckoutWorktreeLocationReusesRegisteredWorktreeWithoutLocation(t *testing.T) {
	fixture := newGitFixture(t)
	first, err := checkoutTaskAtRoot(context.Background(), "conveyor/task-reuse-unconfigured", "main", "conveyor", fixture.origin, "reuse-unconfigured", "", filepath.Join(fixture.tmp, "earlier-root"))
	if err != nil {
		t.Fatal(err)
	}
	stubCheckoutTerminals(t, false, false)
	got, err := checkoutWithLocationConfig(t, fixture, worktreeLocationTestConfig(t, ""), "reuse-unconfigured", "")
	if err != nil || got != first {
		t.Fatalf("reuse = %q, %v; want %q", got, err, first)
	}
}

// conveyor run, conveyor worker, and conveyor setup are retired with the
// launcher, and conveyor config keeps no execution setup acts (DEC-97(1);
// DEC-104(2); component-runtime).
func TestRetiredLauncherCommandsAreUnknown(t *testing.T) {
	root := newRootCmd()
	for _, command := range root.Commands() {
		switch command.Name() {
		case "run", "worker", "setup":
			t.Errorf("root command tree still registers %q", command.Name())
		}
	}
	var help strings.Builder
	root.SetOut(&help)
	root.SetArgs([]string{"--help"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(help.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && (fields[0] == "run" || fields[0] == "worker" || fields[0] == "setup") {
			t.Errorf("conveyor --help lists %q", line)
		}
	}
	for _, args := range [][]string{{"run", "261101-abc123"}, {"worker", "start"}, {"setup", "list"}} {
		cmd := newRootCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), `unknown command "`+args[0]+`"`) {
			t.Errorf("conveyor %s: err = %v, want unknown command", strings.Join(args, " "), err)
		}
	}
	configPath := filepath.Join(t.TempDir(), "conveyor.yaml")
	for _, args := range [][]string{
		{"config", "set", "--config", configPath, "execution.implement.model", "gpt-5.6"},
		{"config", "init-execution", "--config", configPath},
	} {
		cmd := newRootCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("conveyor %s succeeded", strings.Join(args, " "))
		}
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("a refused config act wrote %s: %v", configPath, err)
	}
}

type checkoutTestServer struct {
	server         *httptest.Server
	task           core.Task
	attachRequests int
	events         []core.Event
	attachErr      func(w http.ResponseWriter, r *http.Request)
}

func newCheckoutTestServer(t *testing.T, origin string, task core.Task) *checkoutTestServer {
	t.Helper()
	ts := &checkoutTestServer{task: task}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/"+ts.task.ID:
			_ = json.NewEncoder(w).Encode(ts.task)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/workspace/config":
			_ = json.NewEncoder(w).Encode(config.VersionedDocument{
				Document: config.WorkspaceDocument{
					Repos: []config.Repo{{Name: ts.task.Repo, URL: origin}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/"+ts.task.ID+"/branch":
			ts.attachRequests++
			if ts.attachErr != nil {
				ts.attachErr(w, r)
				return
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode attach body: %v", err)
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			previous := ts.task.Branch
			ts.task.Branch = body["branch"]
			ts.events = append(ts.events, core.Event{
				TaskID:  ts.task.ID,
				Kind:    "task.branch_attached",
				Payload: core.JSONPayload(map[string]string{"previous": previous, "branch": ts.task.Branch}),
			})
			_ = json.NewEncoder(w).Encode(ts.task)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.server.Close)
	t.Setenv("CONVEYOR_ADDR", ts.server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "checkout-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	return ts
}

func runCheckoutCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := runCheckoutCmdStreams(t, args...)
	return strings.TrimSpace(stdout), err
}

// runCheckoutCmdStreams returns the exact standard output and standard error of
// the command. main prints the returned error itself, so standard error holds
// only the warnings.
func runCheckoutCmdStreams(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr strings.Builder
	cmd := checkoutCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

// primaryState is what checkout must never change in the primary checkout.
type primaryState struct {
	dir   string
	index string
	head  string
	files map[string]string
}

func capturePrimary(t *testing.T, primary string) primaryState {
	t.Helper()
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// The raw HEAD and index bytes also show a write that git status would hide.
	state := primaryState{
		dir:   primary,
		index: read(filepath.Join(primary, ".git", "index")),
		head:  read(filepath.Join(primary, ".git", "HEAD")) + mustGitOutput(t, primary, "rev-parse", "HEAD"),
		files: map[string]string{},
	}
	entries, err := os.ReadDir(primary)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			state.files[entry.Name()] = "directory"
			continue
		}
		state.files[entry.Name()] = read(filepath.Join(primary, entry.Name()))
	}
	return state
}

func (before primaryState) assertUnchanged(t *testing.T) {
	t.Helper()
	after := capturePrimary(t, before.dir)
	if after.index != before.index {
		t.Error("primary index changed")
	}
	if after.head != before.head {
		t.Errorf("primary HEAD changed: got %q want %q", after.head, before.head)
	}
	if !maps.Equal(after.files, before.files) {
		t.Errorf("primary files changed: got %q want %q", after.files, before.files)
	}
}

// startCheckoutCommand prepares one task for `conveyor checkout` and returns
// its branch.
func startCheckoutCommand(t *testing.T, fixture gitFixture, taskID, location string) string {
	t.Helper()
	t.Setenv("CONVEYOR_CONFIG", worktreeLocationTestConfig(t, location))
	branch := "conveyor/task-" + taskID
	newCheckoutTestServer(t, fixture.origin, core.Task{ID: taskID, Workspace: "demo", Repo: "conveyor", Branch: branch, BaseBranch: "main", State: core.TaskRunning})
	return branch
}

func missingEntryError(folder, taskID string) string {
	return "primary checkout is unsafe: in-repository worktree directory " + folder + "/ is not excluded from Git; run `conveyor checkout " + taskID + "` to add " + folder + "/ to .git/info/exclude. If checkout uses another folder, add " + folder + "/ to .git/info/exclude yourself before retrying."
}

// Unrelated changes and a detached HEAD in the primary never stop a new task
// worktree, and each condition gets its own warning line (DEC-284).
func TestCheckoutWarnsAboutUnrelatedPrimaryConditions(t *testing.T) {
	unstaged := func(t *testing.T, f gitFixture) {
		writeFile(t, filepath.Join(f.primary, "README.md"), "operator edit\n")
	}
	staged := func(t *testing.T, f gitFixture) {
		writeFile(t, filepath.Join(f.primary, "staged.txt"), "staged\n")
		mustGit(t, f.primary, "add", "staged.txt")
	}
	renamed := func(t *testing.T, f gitFixture) { mustGit(t, f.primary, "mv", "README.md", "RENAMED.md") }
	untracked := func(t *testing.T, f gitFixture) {
		writeFile(t, filepath.Join(f.primary, "notes.txt"), "operator notes\n")
	}
	detached := func(t *testing.T, f gitFixture) { mustGit(t, f.primary, "checkout", "--detach") }
	const changes, files, head = "uncommitted changes", "untracked files", "a detached HEAD"
	for _, test := range []struct {
		name  string
		apply []func(*testing.T, gitFixture)
		want  []string
	}{
		{name: "clean"},
		{"unstaged edit", []func(*testing.T, gitFixture){unstaged}, []string{changes}},
		{"staged change", []func(*testing.T, gitFixture){staged}, []string{changes}},
		{"staged rename", []func(*testing.T, gitFixture){renamed}, []string{changes}},
		{"staged and unstaged", []func(*testing.T, gitFixture){staged, unstaged}, []string{changes}},
		{"untracked file", []func(*testing.T, gitFixture){untracked}, []string{files}},
		{"detached HEAD", []func(*testing.T, gitFixture){detached}, []string{head}},
		{"all three", []func(*testing.T, gitFixture){detached, untracked, staged}, []string{changes, files, head}},
	} {
		for _, explicit := range []bool{false, true} {
			t.Run(test.name+" explicit="+strconv.FormatBool(explicit), func(t *testing.T) {
				fixture := newGitFixture(t)
				branch := startCheckoutCommand(t, fixture, "conditions", "  mode: machine\n")
				for _, apply := range test.apply {
					apply(t, fixture)
				}
				before := capturePrimary(t, fixture.primary)
				var branches map[string]string
				if test.name == "detached HEAD" {
					branches = b96GitDetachedBranches(t, fixture.primary)
					if branches["refs/heads/main"] == "" || branches["refs/heads/"+branch] != "" {
						t.Fatalf("local branches before checkout = %v", branches)
					}
				}
				destination, args := filepath.Join(fixture.tmp, ".conveyor", "worktrees", "conveyor-task-conditions"), []string{"conditions"}
				if explicit {
					destination = filepath.Join(fixture.tmp, "explicit")
					args = append(args, "--path", destination)
				}
				stdout, stderr, err := runCheckoutCmdStreams(t, args...)
				if err != nil {
					t.Fatalf("checkout error = %v", err)
				}
				var want strings.Builder
				for _, condition := range test.want {
					want.WriteString("warning: primary checkout " + fixture.primary + " has " + condition + "\n")
				}
				if stdout != destination+"\n" || stderr != want.String() {
					t.Fatalf("stdout = %q, stderr = %q; want %q and %q", stdout, stderr, destination+"\n", want.String())
				}
				assertBranch(t, destination, branch)
				before.assertUnchanged(t)
				if test.name == "detached HEAD" {
					after := b96GitDetachedBranches(t, fixture.primary)
					for name, commit := range branches {
						if after[name] != commit {
							t.Errorf("pre-existing branch changed: %s is %q, want %q", name, after[name], commit)
						}
					}
					if after["refs/heads/"+branch] == "" {
						t.Errorf("checkout created no local branch %s: %v", branch, after)
					}
				}
			})
		}
	}
}

// A refusal prints no warning, no path, and creates nothing, even when the
// primary also has unrelated changes.
func TestCheckoutRefusalsStaySilentAboutUnrelatedConditions(t *testing.T) {
	outside := func(f gitFixture) string { return filepath.Join(f.tmp, "refused") }
	for _, test := range []struct {
		name        string
		apply       func(*testing.T, gitFixture)
		destination func(gitFixture) string
		want        func(gitFixture) string
	}{
		{"operation in progress", func(t *testing.T, f gitFixture) {
			writeFile(t, filepath.Join(f.primary, ".git", "MERGE_HEAD"), mustGitOutput(t, f.primary, "rev-parse", "HEAD")+"\n")
		}, outside, func(gitFixture) string {
			return "primary checkout is unsafe: Git operation MERGE_HEAD is in progress"
		}},
		{"task branch in primary", func(t *testing.T, f gitFixture) {
			mustGit(t, f.primary, "checkout", "-b", "conveyor/task-refused")
		}, outside, func(f gitFixture) string {
			return "task branch conveyor/task-refused is checked out in the shared primary checkout " + f.primary
		}},
		{"primary as destination", nil, func(f gitFixture) string { return f.primary }, func(f gitFixture) string {
			return "refusing to use the primary checkout " + f.primary + " as the task worktree"
		}},
		{"missing local entry", nil, func(f gitFixture) string { return filepath.Join(f.primary, "direct") }, func(gitFixture) string {
			return missingEntryError("direct", "refused")
		}},
		{"unreadable index", func(t *testing.T, f gitFixture) {
			writeFile(t, filepath.Join(f.primary, ".git", "index"), "not an index")
		}, outside, func(f gitFixture) string {
			return "read primary checkout " + f.primary + ": git --no-optional-locks status"
		}},
		{"unreadable HEAD", func(t *testing.T, f gitFixture) {
			mustGit(t, f.primary, "symbolic-ref", "HEAD", "refs/heads/unborn")
		}, outside, func(f gitFixture) string { return "read HEAD of primary checkout " + f.primary + ": git rev-parse" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGitFixture(t)
			branch := startCheckoutCommand(t, fixture, "refused", "  mode: machine\n")
			writeFile(t, filepath.Join(fixture.primary, "README.md"), "operator edit\n")
			writeFile(t, filepath.Join(fixture.primary, "notes.txt"), "operator notes\n")
			if test.apply != nil {
				test.apply(t, fixture)
			}
			fixture.advanceMain(t, "fresh-base.txt", "fresh base\n")
			refs := mustGitOutput(t, fixture.primary, "for-each-ref")
			destination, want := test.destination(fixture), test.want(fixture)
			stdout, stderr, err := runCheckoutCmdStreams(t, "--path", destination, "refused")
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("checkout error = %v, want %q", err, want)
			}
			if stdout != "" || stderr != "" {
				t.Fatalf("refusal printed stdout %q and stderr %q", stdout, stderr)
			}
			if after := mustGitOutput(t, fixture.primary, "for-each-ref"); after != refs {
				t.Fatalf("refusal for %s changed refs: got %q want %q", branch, after, refs)
			}
			if _, statErr := os.Stat(destination); destination != fixture.primary && !os.IsNotExist(statErr) {
				t.Fatalf("destination created after refusal: %v", statErr)
			}
		})
	}
}

// Reuse reads neither the primary's unrelated conditions nor its local exclude
// entries.
func TestCheckoutReuseStaysSilentAboutPrimaryConditions(t *testing.T) {
	fixture := newGitFixture(t)
	branch := startCheckoutCommand(t, fixture, "reuse-silent", "  mode: machine\n")
	assigned := filepath.Join(fixture.primary, ".trees", "assigned")
	mustGit(t, fixture.primary, "worktree", "add", "-b", branch, assigned, "origin/main")
	writeFile(t, filepath.Join(fixture.primary, "README.md"), "operator edit\n")
	mustGit(t, fixture.primary, "checkout", "--detach")
	for _, args := range [][]string{{"reuse-silent"}, {"reuse-silent", "--path", fixture.primary}} {
		if stdout, stderr, err := runCheckoutCmdStreams(t, args...); err != nil || stdout != assigned+"\n" || stderr != "" {
			t.Fatalf("reuse %v = %q, %q, %v; want only %q", args, stdout, stderr, err, assigned)
		}
	}
}

func TestParsePorcelainStatusReadsRecords(t *testing.T) {
	for _, test := range []struct {
		status                 string
		uncommitted, untracked bool
		fails                  bool
	}{
		{status: ""},
		{status: " M a\x00", uncommitted: true},
		{status: "?? a b\x00", untracked: true},
		{status: "A  a\x00?? b\x00", uncommitted: true, untracked: true},
		// A rename or copy source is a path, never a record of its own.
		{status: "R  new\x00?? old\x00", uncommitted: true},
		{status: " C new\x00?? old\x00?? c\x00", uncommitted: true, untracked: true},
		{status: "UU a\x00", uncommitted: true},
		{status: "?? a\n M b\x00", untracked: true},
		{status: " M a", fails: true},
		{status: "M\x00", fails: true},
		{status: "   a\x00", fails: true},
		{status: "ZZ a\x00", fails: true},
		{status: "R  new\x00", fails: true},
		{status: "warning: text\x00", fails: true},
	} {
		uncommitted, untracked, err := parsePorcelainStatus(test.status)
		if (err != nil) != test.fails || uncommitted != test.uncommitted || untracked != test.untracked {
			t.Errorf("parsePorcelainStatus(%q) = %v, %v, %v", test.status, uncommitted, untracked, err)
		}
	}
}

// Every worktree nested in the primary needs a local exclude entry before
// checkout creates another worktree, whatever else hides its folder (DEC-284).
func TestCheckoutRefusesNestedWorktreeWithoutLocalExcludeEntry(t *testing.T) {
	hideTracked := func(t *testing.T, f gitFixture) {
		writeFile(t, filepath.Join(f.primary, ".gitignore"), ".trees/\n")
		mustGit(t, f.primary, "add", ".gitignore")
		mustGit(t, f.primary, "commit", "-m", "ignore the folder")
	}
	hideGlobally := func(t *testing.T, f gitFixture) {
		writeFile(t, filepath.Join(f.tmp, "global-excludes"), ".trees/\n.claude/\n")
		mustGit(t, f.primary, "config", "--global", "core.excludesFile", filepath.Join(f.tmp, "global-excludes"))
	}
	for _, test := range []struct {
		name     string
		apply    func(*testing.T, gitFixture)
		nested   string
		exclude  string
		implicit bool
		dirty    bool
		folder   string
	}{
		{name: "dirty primary", nested: ".trees/earlier", dirty: true, folder: ".trees"},
		{name: "clean primary", apply: hideGlobally, nested: ".trees/earlier", folder: ".trees"},
		{name: "hidden by tracked gitignore", apply: hideTracked, nested: ".trees/earlier", folder: ".trees"},
		{name: "worktree of another tool", apply: hideGlobally, nested: ".claude/worktrees/x", folder: ".claude"},
		{name: "entry only for a sibling", nested: ".trees/b/earlier", exclude: ".trees/a/\n", dirty: true, folder: ".trees"},
		{name: "entry only for a name prefix", nested: ".trees/earlier", exclude: ".tree/\n", dirty: true, folder: ".trees"},
		{name: "implicit placement elsewhere", nested: ".trees/earlier", implicit: true, dirty: true, folder: ".trees"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGitFixture(t)
			branch := startCheckoutCommand(t, fixture, "nested", "  mode: repository\n")
			if test.apply != nil {
				test.apply(t, fixture)
			}
			mustGit(t, fixture.primary, "worktree", "add", "-b", "earlier", filepath.Join(fixture.primary, test.nested), "origin/main")
			mustGit(t, fixture.primary, "worktree", "lock", filepath.Join(fixture.primary, test.nested))
			excludePath := filepath.Join(fixture.primary, ".git", "info", "exclude")
			writeFile(t, excludePath, test.exclude)
			if status := mustGitOutput(t, fixture.primary, "status", "--porcelain"); (status != "") != test.dirty {
				t.Fatalf("primary status = %q, want dirty=%v", status, test.dirty)
			}
			before := capturePrimary(t, fixture.primary)
			destination, args := filepath.Join(fixture.tmp, "outside"), []string{"nested"}
			if test.implicit {
				destination = filepath.Join(fixture.primary, "_worktrees", "conveyor-task-nested")
			} else {
				args = append(args, "--path", destination)
			}
			stdout, stderr, err := runCheckoutCmdStreams(t, args...)
			if err == nil || err.Error() != missingEntryError(test.folder, "nested") {
				t.Fatalf("checkout error = %v, want %q", err, missingEntryError(test.folder, "nested"))
			}
			if stdout != "" || stderr != "" {
				t.Fatalf("refusal printed stdout %q and stderr %q", stdout, stderr)
			}
			if gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
				t.Fatal("task branch created without the local entry")
			}
			if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
				t.Fatalf("destination created without the local entry: %v", statErr)
			}
			before.assertUnchanged(t)
		})
	}
}

// A registered worktree with a newline in its folder name is checked like any
// other: Git can stage it too.
func TestCheckoutChecksRegisteredWorktreeWithNewlineInItsName(t *testing.T) {
	for _, name := range []string{"first\nsecond", "last\n"} {
		t.Run(strconv.Quote(name), func(t *testing.T) {
			fixture := newGitFixture(t)
			branch := startCheckoutCommand(t, fixture, "newline", "  mode: machine\n")
			nested := filepath.Join(fixture.primary, ".trees", name)
			mustGit(t, fixture.primary, "worktree", "add", "-b", "earlier", nested, "origin/main")
			destination := filepath.Join(fixture.tmp, "outside")
			stdout, stderr, err := runCheckoutCmdStreams(t, "newline", "--path", destination)
			if err == nil || err.Error() != missingEntryError(".trees", "newline") || stdout != "" || stderr != "" {
				t.Fatalf("checkout = %q, %q, %v; want only error %q", stdout, stderr, err, missingEntryError(".trees", "newline"))
			}
			if gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
				t.Fatal("task branch created without the local entry")
			}
			if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
				t.Fatalf("destination created without the local entry: %v", statErr)
			}
			writeFile(t, filepath.Join(fixture.primary, ".git", "info", "exclude"), ".trees/\n")
			if stdout, stderr, err := runCheckoutCmdStreams(t, "newline", "--path", destination); err != nil || stdout != destination+"\n" || stderr != "" {
				t.Fatalf("checkout with the entry = %q, %q, %v", stdout, stderr, err)
			}
		})
	}
}

// Git before 2.36 has no -z option for the worktree listing. Its usage error
// selects the reading by line, and every other failure stays an error.
func TestListRegisteredWorktreesReadsOlderGitByLine(t *testing.T) {
	fixture := newGitFixture(t)
	mustGit(t, fixture.primary, "worktree", "add", "-b", "earlier", filepath.Join(fixture.tmp, "earlier"), "origin/main")
	mustGit(t, fixture.primary, "worktree", "lock", "--reason", "kept", filepath.Join(fixture.tmp, "earlier"))
	want, err := listRegisteredWorktrees(context.Background(), fixture.primary)
	if err != nil || len(want) != 2 || want[1] != (registeredWorktree{Path: filepath.Join(fixture.tmp, "earlier"), Branch: "refs/heads/earlier", Locked: true}) {
		t.Fatalf("worktrees = %+v, %v", want, err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	standIn := filepath.Join(fixture.tmp, "bin")
	if err := os.Mkdir(standIn, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", standIn+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, status := range []int{gitUsageExitCode, 128} {
		script := "#!/bin/sh\ncase \" $* \" in *\" -z \"*) echo refused >&2; exit " + strconv.Itoa(status) + ";; esac\nexec '" + git + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(standIn, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := listRegisteredWorktrees(context.Background(), fixture.primary)
		if status == gitUsageExitCode && (err != nil || !slices.Equal(got, want)) {
			t.Fatalf("worktrees from an older Git = %+v, %v; want %+v", got, err, want)
		}
		if status != gitUsageExitCode && (err == nil || !strings.Contains(err.Error(), "refused")) {
			t.Fatalf("worktrees after exit status %d = %+v, %v; want the error", status, got, err)
		}
	}
}

// An older Git cannot list a path with a newline safely, so checkout stops
// before it reads the listing by line. It stops as well when it cannot read
// where a registered worktree is (DEC-284).
func TestCheckoutOnOlderGitStopsWhenAWorktreePathIsNotReadableByLine(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	const nextStep = " has a line break in its path, which this Git version cannot list safely; use Git 2.36 or later, or move that "
	for _, test := range []struct {
		name string
		// apply returns the primary checkout's path and the expected error.
		apply func(*testing.T, gitFixture) (string, string)
	}{
		{"newline in a registered worktree", func(t *testing.T, f gitFixture) (string, string) {
			mustGit(t, f.primary, "worktree", "add", "-b", "earlier", filepath.Join(f.primary, ".trees", "first\nsecond"), "origin/main")
			return f.primary, "registered worktree " + filepath.Join(f.primary, ".trees", `first\nsecond`) + nextStep + "worktree to a folder name without a line break"
		}},
		{"newline in the primary checkout", func(t *testing.T, f gitFixture) (string, string) {
			moved := filepath.Join(f.tmp, "pri\nmary")
			if err := os.Rename(f.primary, moved); err != nil {
				t.Fatal(err)
			}
			return moved, "primary checkout " + filepath.Join(f.tmp, `pri\nmary`) + nextStep + "checkout to a folder name without a line break"
		}},
		{"registration without its path", func(t *testing.T, f gitFixture) (string, string) {
			mustGit(t, f.primary, "worktree", "add", "-b", "earlier", filepath.Join(f.tmp, "earlier"), "origin/main")
			gitdir := filepath.Join(f.primary, ".git", "worktrees", "earlier", "gitdir")
			if err := os.Remove(gitdir); err != nil {
				t.Fatal(err)
			}
			return f.primary, "read the path of a registered worktree: open " + gitdir + ": no such file or directory"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGitFixture(t)
			branch := startCheckoutCommand(t, fixture, "older", "  mode: machine\n")
			primary, want := test.apply(t, fixture)
			t.Chdir(primary)
			standIn := filepath.Join(fixture.tmp, "bin")
			if err := os.Mkdir(standIn, 0o755); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\ncase \"$*\" in 'worktree list '*' -z') echo refused >&2; exit 129;; esac\nexec '" + git + "' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(standIn, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", standIn+string(os.PathListSeparator)+os.Getenv("PATH"))
			destination := filepath.Join(fixture.tmp, "outside")
			stdout, stderr, err := runCheckoutCmdStreams(t, "older", "--path", destination)
			if err == nil || err.Error() != want || stdout != "" || stderr != "" {
				t.Errorf("checkout = %q, %q, %v; want only error %q", stdout, stderr, err, want)
			}
			if gitRefExists(context.Background(), primary, "refs/heads/"+branch) {
				t.Error("task branch created on an unreadable listing")
			}
			if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
				t.Errorf("destination created on an unreadable listing: %v", statErr)
			}
		})
	}
}

// A control character in a name must not split a message or reach the terminal.
func TestCheckoutMessagesKeepControlCharactersOnOneLine(t *testing.T) {
	fixture := newGitFixture(t)
	startCheckoutCommand(t, fixture, "control", "  mode: machine\n")
	_, stderr, err := runCheckoutCmdStreams(t, "control", "--path", filepath.Join(fixture.primary, "one\ntwo\x1b[31m"))
	if want := missingEntryError(`one\ntwo\x1b[31m`, "control"); err == nil || err.Error() != want || stderr != "" {
		t.Fatalf("refusal = %v, stderr %q; want %q", err, stderr, want)
	}
	moved := filepath.Join(fixture.tmp, "pri\nmary")
	if err := os.Rename(fixture.primary, moved); err != nil {
		t.Fatal(err)
	}
	t.Chdir(moved)
	mustGit(t, moved, "checkout", "--detach")
	destination := filepath.Join(fixture.tmp, "outside")
	stdout, stderr, err := runCheckoutCmdStreams(t, "control", "--path", destination)
	if want := "warning: primary checkout " + filepath.Join(fixture.tmp, `pri\nmary`) + " has a detached HEAD\n"; err != nil || stdout != destination+"\n" || stderr != want {
		t.Fatalf("checkout = %q, %q, %v; want warning %q", stdout, stderr, err, want)
	}
}

// The first explicit destination in an in-repository folder needs the entry
// too. Checkout never creates the missing parent folder.
func TestCheckoutFirstInRepositoryPathNeedsLocalExcludeEntry(t *testing.T) {
	fixture := newGitFixture(t)
	branch := startCheckoutCommand(t, fixture, "first", "  mode: machine\n")
	folder := filepath.Join(fixture.primary, ".trees")
	destination := filepath.Join(folder, "task-a")
	refused := func(want string) {
		t.Helper()
		stdout, stderr, err := runCheckoutCmdStreams(t, "--path", destination, "first")
		if err == nil || !strings.HasPrefix(err.Error(), want) || stdout != "" || stderr != "" {
			t.Fatalf("checkout = %q, %q, %v; want error %q", stdout, stderr, err, want)
		}
		if gitRefExists(context.Background(), fixture.primary, "refs/heads/"+branch) {
			t.Fatal("task branch created after refusal")
		}
	}

	refused(missingEntryError(".trees", "first"))
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("checkout created the parent folder: %v", err)
	}
	writeFile(t, filepath.Join(fixture.primary, ".git", "info", "exclude"), ".trees/\n")
	refused("resolve worktree parent " + folder)
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fixture.primary, ".git", "info", "exclude"), "")
	refused(missingEntryError(".trees", "first"))
	writeFile(t, filepath.Join(fixture.primary, ".git", "info", "exclude"), ".trees/\n")
	if stdout, stderr, err := runCheckoutCmdStreams(t, "--path", destination, "first"); err != nil || stdout != destination+"\n" || stderr != "" {
		t.Fatalf("checkout with the entry = %q, %q, %v", stdout, stderr, err)
	}
	assertBranch(t, destination, branch)
}

// A configured folder without a worktree, and a registered worktree whose
// folder is gone, hold nothing that Git could stage.
func TestCheckoutIgnoresFoldersWithoutNestedWorktree(t *testing.T) {
	fixture := newGitFixture(t)
	startCheckoutCommand(t, fixture, "unused", "  mode: repository\n  dir: trees\n")
	gone := filepath.Join(fixture.primary, ".gone", "earlier")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "earlier", gone, "origin/main")
	if err := os.RemoveAll(filepath.Dir(gone)); err != nil {
		t.Fatal(err)
	}
	excludePath := filepath.Join(fixture.primary, ".git", "info", "exclude")
	writeFile(t, excludePath, "")
	destination := filepath.Join(fixture.tmp, "outside")
	if stdout, stderr, err := runCheckoutCmdStreams(t, "--path", destination, "unused"); err != nil || stdout != destination+"\n" || stderr != "" {
		t.Fatalf("checkout = %q, %q, %v", stdout, stderr, err)
	}
	if exclude, err := os.ReadFile(excludePath); err != nil || len(exclude) != 0 {
		t.Fatalf("explicit checkout edited the exclude file: %q, %v", exclude, err)
	}
}

// Implicit placement adds one local entry for its container. Later checkouts
// find it there, for a nested machine root as well.
func TestCheckoutImplicitPlacementInstallsLocalEntryOnce(t *testing.T) {
	for _, test := range []struct {
		name, folder string
		location     func(gitFixture) string
	}{
		{"tracked gitignore", "_worktrees", func(gitFixture) string { return "  mode: repository\n" }},
		{"nested machine root", "a/b", func(f gitFixture) string {
			return "  mode: machine\n  root: " + filepath.Join(f.primary, "a", "b") + "\n"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newGitFixture(t)
			ignore := test.folder + "/\n"
			writeFile(t, filepath.Join(fixture.primary, ".gitignore"), ignore)
			mustGit(t, fixture.primary, "add", ".gitignore")
			mustGit(t, fixture.primary, "commit", "-m", "ignore the folder")
			writeFile(t, filepath.Join(fixture.primary, ".git", "info", "exclude"), "")
			for _, taskID := range []string{"once-one", "once-two"} {
				startCheckoutCommand(t, fixture, taskID, test.location(fixture))
				want := filepath.Join(fixture.primary, filepath.FromSlash(test.folder), "conveyor-task-"+taskID)
				if stdout, stderr, err := runCheckoutCmdStreams(t, taskID); err != nil || stdout != want+"\n" || stderr != "" {
					t.Fatalf("checkout %s = %q, %q, %v; want %q", taskID, stdout, stderr, err, want)
				}
				if exclude, err := os.ReadFile(filepath.Join(fixture.primary, ".git", "info", "exclude")); err != nil || string(exclude) != ignore {
					t.Fatalf("exclude after %s = %q, %v; want one %q", taskID, exclude, err, ignore)
				}
			}
			if data, err := os.ReadFile(filepath.Join(fixture.primary, ".gitignore")); err != nil || string(data) != ignore {
				t.Fatalf(".gitignore changed: %q, %v", data, err)
			}
		})
	}
}

func TestCheckoutFromSiblingWorktreeCreatesTaskWorktreeUnderPrimary(t *testing.T) {
	fixture := newGitFixture(t)
	configPath := worktreeLocationTestConfig(t, "  mode: repository\n")
	t.Setenv("CONVEYOR_CONFIG", configPath)

	cratePath := filepath.Join(fixture.primary, "_worktrees", "crate-123")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "crate/123", cratePath, "origin/main")

	taskID := "sibling-task"
	assigned := "conveyor/task-" + taskID
	ts := newCheckoutTestServer(t, fixture.origin, core.Task{
		ID:         taskID,
		Workspace:  "demo",
		Repo:       "conveyor",
		Branch:     assigned,
		BaseBranch: "main",
		State:      core.TaskRunning,
	})

	// Plain checkout from clean crate sibling creates the task worktree under primary.
	t.Chdir(cratePath)
	out, err := runCheckoutCmd(t, taskID)
	if err != nil {
		t.Fatalf("checkout from sibling worktree: %v", err)
	}
	wantPath := filepath.Join(fixture.primary, "_worktrees", "conveyor-task-"+taskID)
	if ts.attachRequests != 0 {
		t.Fatalf("attach requests = %d, want 0", ts.attachRequests)
	}
	if ts.task.Branch != assigned {
		t.Fatalf("task branch = %q, want %q", ts.task.Branch, assigned)
	}
	for _, ev := range ts.events {
		if ev.Kind == "task.branch_attached" {
			t.Fatalf("unexpected task.branch_attached event: %+v", ev)
		}
	}
	if out != wantPath {
		t.Fatalf("stdout = %q, want %q", out, wantPath)
	}
	assertBranch(t, wantPath, assigned)
	assertBranch(t, cratePath, "crate/123")
	if diff := mustGitOutput(t, fixture.primary, "diff", "--name-only"); diff != "" {
		t.Fatalf("primary tracked files changed: %q", diff)
	}

	// Repeating checkout inside the task worktree reuses it without extra registration or writes.
	t.Chdir(wantPath)
	reusedInTask, err := runCheckoutCmd(t, taskID)
	if err != nil {
		t.Fatalf("repeat checkout inside task worktree: %v", err)
	}
	if reusedInTask != wantPath {
		t.Fatalf("repeat inside task worktree = %q, want %q", reusedInTask, wantPath)
	}

	// Repeating checkout from the sibling worktree (even when dirty or detached) reuses the same path.
	t.Chdir(cratePath)
	writeFile(t, filepath.Join(cratePath, "scratch.txt"), "dirty sibling\n")
	reusedFromDirtySibling, err := runCheckoutCmd(t, taskID)
	if err != nil {
		t.Fatalf("repeat checkout from dirty sibling worktree: %v", err)
	}
	if reusedFromDirtySibling != wantPath {
		t.Fatalf("repeat from dirty sibling = %q, want %q", reusedFromDirtySibling, wantPath)
	}
	if err := os.Remove(filepath.Join(cratePath, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	mustGit(t, cratePath, "checkout", "--detach")
	reusedFromDetachedSibling, err := runCheckoutCmd(t, taskID)
	if err != nil {
		t.Fatalf("repeat checkout from detached sibling worktree: %v", err)
	}
	if reusedFromDetachedSibling != wantPath {
		t.Fatalf("repeat from detached sibling = %q, want %q", reusedFromDetachedSibling, wantPath)
	}
	mustGit(t, cratePath, "checkout", "crate/123")

	worktrees, err := listRegisteredWorktrees(context.Background(), fixture.primary)
	if err != nil {
		t.Fatal(err)
	}
	matches := 0
	for _, entry := range worktrees {
		if entry.Branch == "refs/heads/"+assigned {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("registered worktrees for %s = %d, want 1", assigned, matches)
	}
	if ts.attachRequests != 0 || len(ts.events) != 0 {
		t.Fatalf("attach requests = %d events = %d, want 0", ts.attachRequests, len(ts.events))
	}

	// Creating a new worktree for a custom assignment from a dirty sibling resolves the custom branch.
	customTaskID := "custom-sibling"
	customBranch := "feature/custom-assigned"
	customTS := newCheckoutTestServer(t, fixture.origin, core.Task{
		ID:         customTaskID,
		Workspace:  "demo",
		Repo:       "conveyor",
		Branch:     customBranch,
		BaseBranch: "main",
		State:      core.TaskRunning,
	})
	writeFile(t, filepath.Join(cratePath, "dirty.txt"), "unrelated\n")
	t.Chdir(cratePath)
	customPath, err := runCheckoutCmd(t, customTaskID)
	if err != nil {
		t.Fatalf("custom checkout from dirty sibling: %v", err)
	}
	wantCustomPath := filepath.Join(fixture.primary, "_worktrees", "conveyor-task-"+customTaskID+"-feature-custom-assigned")
	if customPath != wantCustomPath {
		t.Fatalf("custom path = %q, want %q", customPath, wantCustomPath)
	}
	assertBranch(t, customPath, customBranch)
	if customTS.attachRequests != 0 || customTS.task.Branch != customBranch {
		t.Fatalf("custom attach requests = %d branch = %q", customTS.attachRequests, customTS.task.Branch)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/conveyor/task-"+customTaskID) {
		t.Fatal("custom checkout created default branch ref")
	}
}

func TestCheckoutExplicitAttachFlagAndRefusals(t *testing.T) {
	fixture := newGitFixture(t)
	configPath := worktreeLocationTestConfig(t, "  mode: repository\n")
	t.Setenv("CONVEYOR_CONFIG", configPath)

	adoptPath := filepath.Join(fixture.tmp, "operator-adopt")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "feature/adopt-cmd", adoptPath, "origin/main")

	taskID := "attach-cmd"
	initialBranch := "conveyor/task-" + taskID
	ts := newCheckoutTestServer(t, fixture.origin, core.Task{
		ID:         taskID,
		Workspace:  "demo",
		Repo:       "conveyor",
		Branch:     initialBranch,
		BaseBranch: "main",
		State:      core.TaskRunning,
	})

	// Explicit --attach with an unresolvable --path refuses before mutating assignment.
	t.Chdir(adoptPath)
	if got, err := runCheckoutCmd(t, "--attach", "--path", "missing/child", taskID); err == nil || got != "" || ts.attachRequests != 0 || len(ts.events) != 0 || ts.task.Branch != initialBranch {
		t.Fatalf("missing destination parent refusal: out=%q err=%v reqs=%d events=%d branch=%q", got, err, ts.attachRequests, len(ts.events), ts.task.Branch)
	}

	// Explicit --attach from a clean linked branch attaches once and adopts the worktree.
	t.Chdir(adoptPath)
	out, err := runCheckoutCmd(t, "--attach", taskID)
	if err != nil {
		t.Fatalf("checkout --attach: %v", err)
	}
	if out != adoptPath {
		t.Fatalf("stdout = %q, want %q", out, adoptPath)
	}
	if ts.attachRequests != 1 || ts.task.Branch != "feature/adopt-cmd" || len(ts.events) != 1 || ts.events[0].Kind != "task.branch_attached" {
		t.Fatalf("attach state: requests=%d branch=%q events=%+v", ts.attachRequests, ts.task.Branch, ts.events)
	}
	if _, statErr := os.Stat(filepath.Join(fixture.primary, "_worktrees", "conveyor-task-"+taskID)); !os.IsNotExist(statErr) {
		t.Fatalf("unexpected default-name worktree created: %v", statErr)
	}

	// Repeating --attach when HEAD already matches the assignment sends no mutation.
	outAgain, err := runCheckoutCmd(t, "--attach", taskID)
	if err != nil {
		t.Fatalf("repeat checkout --attach on matching HEAD: %v", err)
	}
	if outAgain != adoptPath {
		t.Fatalf("repeat stdout = %q, want %q", outAgain, adoptPath)
	}
	if ts.attachRequests != 1 || len(ts.events) != 1 {
		t.Fatalf("matching HEAD sent mutation: requests=%d events=%d", ts.attachRequests, len(ts.events))
	}

	// Refusal cases leave assignment unchanged and print no path.
	refuseID := "attach-refuse"
	refuseBranch := "conveyor/task-" + refuseID
	refusePath := filepath.Join(fixture.tmp, "attach-refuse-tree")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "feature/refuse-cmd", refusePath, "origin/main")

	t.Run("primary checkout", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(fixture.primary)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "primary checkout") || got != "" || rts.attachRequests != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("primary refusal: out=%q err=%v reqs=%d branch=%q", got, err, rts.attachRequests, rts.task.Branch)
		}
	})

	t.Run("detached head", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(refusePath)
		mustGit(t, refusePath, "checkout", "--detach")
		t.Cleanup(func() { mustGit(t, refusePath, "checkout", "feature/refuse-cmd") })
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "detached HEAD") || got != "" || rts.attachRequests != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("detached refusal: out=%q err=%v reqs=%d branch=%q", got, err, rts.attachRequests, rts.task.Branch)
		}
	})

	t.Run("missing branch", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		unborn := filepath.Join(fixture.tmp, "attach-unborn-cmd")
		mustGit(t, fixture.primary, "worktree", "add", "--orphan", "-b", "feature/unborn-cmd", unborn)
		t.Chdir(unborn)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "does not exist") || got != "" || rts.attachRequests != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("missing branch refusal: out=%q err=%v reqs=%d branch=%q", got, err, rts.attachRequests, rts.task.Branch)
		}
	})

	t.Run("dirty tree", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(refusePath)
		writeFile(t, filepath.Join(refusePath, "dirty.txt"), "dirty\n")
		t.Cleanup(func() { _ = os.Remove(filepath.Join(refusePath, "dirty.txt")) })
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "uncommitted") || got != "" || rts.attachRequests != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("dirty refusal: out=%q err=%v reqs=%d branch=%q", got, err, rts.attachRequests, rts.task.Branch)
		}
	})

	t.Run("in-progress operation", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(refusePath)
		mergeHead := mustGitOutput(t, refusePath, "rev-parse", "--git-path", "MERGE_HEAD")
		if !filepath.IsAbs(mergeHead) {
			mergeHead = filepath.Join(refusePath, mergeHead)
		}
		writeFile(t, mergeHead, mustGitOutput(t, refusePath, "rev-parse", "HEAD")+"\n")
		t.Cleanup(func() { _ = os.Remove(mergeHead) })
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "in progress") || got != "" || rts.attachRequests != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("busy refusal: out=%q err=%v reqs=%d branch=%q", got, err, rts.attachRequests, rts.task.Branch)
		}
	})

	t.Run("wrong origin", func(t *testing.T) {
		otherOrigin := filepath.Join(fixture.tmp, "wrong-origin-cmd.git")
		mustGit(t, "", "init", "--bare", "--initial-branch=main", otherOrigin)
		rts := newCheckoutTestServer(t, otherOrigin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(refusePath)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "repository identity mismatch") || got != "" || rts.attachRequests != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("wrong origin refusal: out=%q err=%v reqs=%d branch=%q", got, err, rts.attachRequests, rts.task.Branch)
		}
	})

	t.Run("mismatched primary origin", func(t *testing.T) {
		mismatchFixture := newGitFixture(t)
		localCfg := worktreeLocationTestConfig(t, "  mode: repository\n")
		t.Setenv("CONVEYOR_CONFIG", localCfg)
		otherOrigin := filepath.Join(mismatchFixture.tmp, "other-primary-attach.git")
		mustGit(t, "", "init", "--bare", "--initial-branch=main", otherOrigin)
		linked := filepath.Join(mismatchFixture.primary, "_worktrees", "crate-attach-mismatch")
		mustGit(t, mismatchFixture.primary, "worktree", "add", "-b", "crate/attach-mismatch", linked, "origin/main")
		mustGit(t, mismatchFixture.primary, "config", "extensions.worktreeConfig", "true")
		mustGit(t, linked, "config", "--worktree", "remote.origin.url", mismatchFixture.origin)
		mustGit(t, mismatchFixture.primary, "remote", "set-url", "origin", otherOrigin)
		rts := newCheckoutTestServer(t, mismatchFixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(linked)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "repository identity mismatch") || got != "" || rts.attachRequests != 0 || len(rts.events) != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("mismatched primary origin attach refusal: out=%q err=%v reqs=%d events=%d branch=%q", got, err, rts.attachRequests, len(rts.events), rts.task.Branch)
		}
		writersDir := filepath.Join(mismatchFixture.primary, ".git", "conveyor-writers")
		if entries, statErr := os.ReadDir(writersDir); statErr == nil && len(entries) > 0 {
			t.Fatalf("writer lock created despite mismatched primary origin on --attach: %v", entries)
		} else if statErr != nil && !os.IsNotExist(statErr) {
			t.Fatalf("read writers dir: %v", statErr)
		}
	})

	t.Run("busy primary", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		primaryMergeHead := mustGitOutput(t, fixture.primary, "rev-parse", "--git-path", "MERGE_HEAD")
		if !filepath.IsAbs(primaryMergeHead) {
			primaryMergeHead = filepath.Join(fixture.primary, primaryMergeHead)
		}
		writeFile(t, primaryMergeHead, mustGitOutput(t, fixture.primary, "rev-parse", "HEAD")+"\n")
		t.Cleanup(func() { _ = os.Remove(primaryMergeHead) })
		t.Chdir(refusePath)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "primary checkout is unsafe") || got != "" || rts.attachRequests != 0 || len(rts.events) != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("busy primary attach refusal: out=%q err=%v reqs=%d events=%d branch=%q", got, err, rts.attachRequests, len(rts.events), rts.task.Branch)
		}
	})

	t.Run("locked worktree", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		mustGit(t, fixture.primary, "worktree", "lock", refusePath)
		t.Cleanup(func() { mustGit(t, fixture.primary, "worktree", "unlock", refusePath) })
		t.Chdir(refusePath)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "unavailable worktree") || got != "" || rts.attachRequests != 0 || len(rts.events) != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("locked worktree attach refusal: out=%q err=%v reqs=%d events=%d branch=%q", got, err, rts.attachRequests, len(rts.events), rts.task.Branch)
		}
	})

	t.Run("diverged history", func(t *testing.T) {
		divergedBranch := "feature/diverged-attach-cmd"
		divergedPath := filepath.Join(fixture.tmp, "diverged-attach-tree")
		mustGit(t, fixture.primary, "worktree", "add", "-b", divergedBranch, divergedPath, "origin/main")
		mustGit(t, divergedPath, "push", "-u", "origin", divergedBranch)

		remoteClone := filepath.Join(fixture.tmp, "diverged-remote-clone")
		mustGit(t, "", "clone", fixture.origin, remoteClone)
		mustGit(t, remoteClone, "config", "user.name", "Test")
		mustGit(t, remoteClone, "config", "user.email", "test@example.com")
		mustGit(t, remoteClone, "checkout", divergedBranch)
		writeFile(t, filepath.Join(remoteClone, "remote.txt"), "remote tip\n")
		mustGit(t, remoteClone, "add", "remote.txt")
		mustGit(t, remoteClone, "commit", "-m", "remote tip")
		mustGit(t, remoteClone, "push", "origin", divergedBranch)

		writeFile(t, filepath.Join(divergedPath, "local.txt"), "local tip\n")
		mustGit(t, divergedPath, "add", "local.txt")
		mustGit(t, divergedPath, "commit", "-m", "local tip")

		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		t.Chdir(divergedPath)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "diverged between the local clone and origin") || got != "" || rts.attachRequests != 0 || len(rts.events) != 0 || rts.task.Branch != refuseBranch {
			t.Fatalf("diverged history attach refusal: out=%q err=%v reqs=%d events=%d branch=%q", got, err, rts.attachRequests, len(rts.events), rts.task.Branch)
		}
	})

	t.Run("server refusal", func(t *testing.T) {
		rts := newCheckoutTestServer(t, fixture.origin, core.Task{ID: refuseID, Workspace: "demo", Repo: "conveyor", Branch: refuseBranch, BaseBranch: "main", State: core.TaskRunning})
		rts.attachErr = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "pull_request_recorded", "message": "pull request recorded"})
		}
		t.Chdir(refusePath)
		got, err := runCheckoutCmd(t, "--attach", refuseID)
		if err == nil || !strings.Contains(err.Error(), "pull_request_recorded") || got != "" || rts.task.Branch != refuseBranch || len(rts.events) != 0 {
			t.Fatalf("server refusal: out=%q err=%v branch=%q events=%+v", got, err, rts.task.Branch, rts.events)
		}
	})
}

func TestCheckoutFromSiblingRefusesMismatchedPrimaryOrigin(t *testing.T) {
	fixture := newGitFixture(t)
	configPath := worktreeLocationTestConfig(t, "  mode: repository\n")
	t.Setenv("CONVEYOR_CONFIG", configPath)

	otherOrigin := filepath.Join(fixture.tmp, "other-primary-origin.git")
	mustGit(t, "", "init", "--bare", "--initial-branch=main", otherOrigin)

	cratePath := filepath.Join(fixture.primary, "_worktrees", "crate-mismatch")
	mustGit(t, fixture.primary, "worktree", "add", "-b", "crate/mismatch", cratePath, "origin/main")
	mustGit(t, fixture.primary, "config", "extensions.worktreeConfig", "true")
	mustGit(t, cratePath, "config", "--worktree", "remote.origin.url", fixture.origin)
	mustGit(t, fixture.primary, "remote", "set-url", "origin", otherOrigin)

	taskID := "primary-origin-mismatch"
	assigned := "conveyor/task-" + taskID
	ts := newCheckoutTestServer(t, fixture.origin, core.Task{
		ID:         taskID,
		Workspace:  "demo",
		Repo:       "conveyor",
		Branch:     assigned,
		BaseBranch: "main",
		State:      core.TaskRunning,
	})

	t.Chdir(cratePath)
	got, err := runCheckoutCmd(t, taskID)
	if err == nil || !strings.Contains(err.Error(), "repository identity mismatch") || got != "" {
		t.Fatalf("mismatched primary origin: out=%q err=%v", got, err)
	}
	if ts.attachRequests != 0 || ts.task.Branch != assigned {
		t.Fatalf("attach requests=%d branch=%q", ts.attachRequests, ts.task.Branch)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/heads/"+assigned) {
		t.Fatal("task branch created despite mismatched primary origin")
	}
	writersDir := filepath.Join(fixture.primary, ".git", "conveyor-writers")
	if entries, statErr := os.ReadDir(writersDir); statErr == nil && len(entries) > 0 {
		t.Fatalf("writer lock created despite mismatched primary origin: %v", entries)
	} else if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatalf("read writers dir: %v", statErr)
	}
}

func TestCheckoutAttachWithSameNameTagAndBranch(t *testing.T) {
	fixture := newGitFixture(t)
	configPath := worktreeLocationTestConfig(t, "  mode: repository\n")
	t.Setenv("CONVEYOR_CONFIG", configPath)

	branch := "release"
	releasePath := filepath.Join(fixture.tmp, "release-tree")
	mustGit(t, fixture.primary, "worktree", "add", "-b", branch, releasePath, "origin/main")
	canonicalReleasePath, err := canonicalWorktreePath(releasePath)
	if err != nil {
		t.Fatalf("canonicalWorktreePath: %v", err)
	}

	// Push a new commit on origin/main tagged with the same name as the branch.
	// Without --no-tags, fetching origin/main would auto-follow refs/tags/release
	// into the local repository.
	remoteClone := filepath.Join(fixture.tmp, "remote-tag-clone")
	mustGit(t, "", "clone", fixture.origin, remoteClone)
	mustGit(t, remoteClone, "config", "user.name", "Test")
	mustGit(t, remoteClone, "config", "user.email", "test@example.com")
	mustGit(t, remoteClone, "checkout", "main")
	writeFile(t, filepath.Join(remoteClone, "tagged.txt"), "tagged base\n")
	mustGit(t, remoteClone, "add", "tagged.txt")
	mustGit(t, remoteClone, "commit", "-m", "tagged base commit")
	mustGit(t, remoteClone, "tag", branch)
	mustGit(t, remoteClone, "push", "origin", "main", "refs/tags/"+branch)

	taskID := "attach-same-name-remote-tag"
	ts := newCheckoutTestServer(t, fixture.origin, core.Task{
		ID:         taskID,
		Workspace:  "demo",
		Repo:       "conveyor",
		Branch:     "conveyor/task-" + taskID,
		BaseBranch: "main",
		State:      core.TaskRunning,
	})
	t.Chdir(releasePath)
	got, err := runCheckoutCmd(t, "--attach", taskID)
	if err != nil {
		t.Fatalf("checkout --attach with remote same-name tag: %v", err)
	}
	if got != canonicalReleasePath {
		t.Fatalf("stdout = %q, want %q", got, canonicalReleasePath)
	}
	if ts.attachRequests != 1 || ts.task.Branch != branch || len(ts.events) != 1 || ts.events[0].Kind != "task.branch_attached" {
		t.Fatalf("attach state after remote tag: reqs=%d branch=%q events=%+v", ts.attachRequests, ts.task.Branch, ts.events)
	}
	if gitRefExists(context.Background(), fixture.primary, "refs/tags/"+branch) {
		t.Fatalf("checkout fetch auto-followed remote tag refs/tags/%s", branch)
	}

	repeat, err := runCheckoutCmd(t, "--attach", taskID)
	if err != nil {
		t.Fatalf("repeat checkout --attach with remote same-name tag: %v", err)
	}
	if repeat != canonicalReleasePath || ts.attachRequests != 1 || len(ts.events) != 1 {
		t.Fatalf("repeat attach state: out=%q reqs=%d events=%+v", repeat, ts.attachRequests, ts.events)
	}

	// With a pre-existing local tag of the same name, git symbolic-ref --short
	// outputs heads/release; checkout --attach and reuse must still read release.
	mustGit(t, fixture.primary, "tag", branch, "origin/main")

	localTagTaskID := "attach-same-name-local-tag"
	lts := newCheckoutTestServer(t, fixture.origin, core.Task{
		ID:         localTagTaskID,
		Workspace:  "demo",
		Repo:       "conveyor",
		Branch:     "conveyor/task-" + localTagTaskID,
		BaseBranch: "main",
		State:      core.TaskRunning,
	})
	t.Chdir(releasePath)
	gotLocal, err := runCheckoutCmd(t, "--attach", localTagTaskID)
	if err != nil {
		t.Fatalf("checkout --attach with pre-existing local same-name tag: %v", err)
	}
	if gotLocal != canonicalReleasePath {
		t.Fatalf("local tag stdout = %q, want %q", gotLocal, canonicalReleasePath)
	}
	if lts.attachRequests != 1 || lts.task.Branch != branch || len(lts.events) != 1 || lts.events[0].Kind != "task.branch_attached" {
		t.Fatalf("attach state with local tag: reqs=%d branch=%q events=%+v", lts.attachRequests, lts.task.Branch, lts.events)
	}

	repeatLocal, err := runCheckoutCmd(t, "--attach", localTagTaskID)
	if err != nil {
		t.Fatalf("repeat checkout --attach with local same-name tag: %v", err)
	}
	if repeatLocal != canonicalReleasePath || lts.attachRequests != 1 || len(lts.events) != 1 {
		t.Fatalf("repeat local tag attach state: out=%q reqs=%d events=%+v", repeatLocal, lts.attachRequests, lts.events)
	}

	// Plain checkout from the primary checkout must also reuse the linked worktree
	// when both refs/heads/release and refs/tags/release exist locally.
	t.Chdir(fixture.primary)
	reusedFromPrimary, err := runCheckoutCmd(t, localTagTaskID)
	if err != nil {
		t.Fatalf("plain checkout reuse with local same-name tag: %v", err)
	}
	if reusedFromPrimary != canonicalReleasePath || lts.attachRequests != 1 || len(lts.events) != 1 {
		t.Fatalf("plain reuse state: out=%q reqs=%d events=%+v", reusedFromPrimary, lts.attachRequests, lts.events)
	}
}

// recordedCLIServer keeps every request line that a command sent, and fails a
// request that lacks the workspace or the credential.
type recordedCLIServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
}

func newRecordedCLIServer(t *testing.T, serve http.HandlerFunc) *recordedCLIServer {
	t.Helper()
	recorded := &recordedCLIServer{}
	recorded.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		line := r.Method + " " + r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		if r.Header.Get("X-Workspace-ID") != "demo" || r.Header.Get("Authorization") != "Bearer token" {
			line += " without the demo workspace or the credential"
		}
		recorded.mu.Lock()
		recorded.requests = append(recorded.requests, line)
		recorded.mu.Unlock()
		serve(w, r)
	}))
	t.Cleanup(recorded.Close)
	previous := workspaceFlag
	workspaceFlag = "demo"
	t.Cleanup(func() { workspaceFlag = previous })
	t.Setenv("CONVEYOR_ADDR", recorded.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "token")
	return recorded
}

// take returns the requests since the last call.
func (s *recordedCLIServer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := s.requests
	s.requests = nil
	return taken
}

var errRefusedWrite = errors.New("write refused")

// refusingWriter fails every write, as a closed pipe does.
type refusingWriter struct{}

func (refusingWriter) Write([]byte) (int, error) { return 0, errRefusedWrite }

func runTaskSplit(args ...string) (stdout, stderr string, err error) {
	root := taskRoot()
	var out, errOut strings.Builder
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"task"}, args...))
	err = root.Execute()
	return out.String(), errOut.String(), err
}

func TestTaskEventPageCLI(t *testing.T) {
	// The server's order: time first, then event ID. Rows two and three share
	// one time across the first page boundary, and the IDs do not rise overall.
	rows := []string{
		`{"id":40,"task_id":"task/1 a","kind":"task.created","actor_id":"user:ada","actor_role":"user","payload":{"n": 1},"at":"2026-12-22T09:00:00.100Z"}`,
		`{"id":7,"task_id":"task/1 a","kind":"job.created","actor_id":"dispatcher","actor_role":"system","payload":{},"at":"2026-12-22T09:00:01.500Z"}`,
		`{"id":9,"task_id":"task/1 a","kind":"work_order.usage_reported","actor_id":"agent:one","actor_role":"agent","actor_owner_user_id":"usr_ada","payload":{ "tokens_in": 9007199254740993, "nested": {"deep": [9007199254740995, "a  b"]} },"at":"2026-12-22T09:00:01.500Z"}`,
		`{"id":8,"task_id":"task/1 a","kind":"task.note","actor_id":"user:ada","actor_role":"user","payload":null,"at":"2026-12-22T09:00:02Z"}`,
	}
	header := []string{"AT", "KIND", "ACTOR_ID", "ACTOR_ROLE", "ACTOR_OWNER_USER_ID", "PAYLOAD"}
	want := [][]string{
		{"2026-12-22T09:00:00.100Z", "task.created", "user:ada", "user", "", `{"n":1}`},
		{"2026-12-22T09:00:01.500Z", "job.created", "dispatcher", "system", "", `{}`},
		{"2026-12-22T09:00:01.500Z", "work_order.usage_reported", "agent:one", "agent", "usr_ada", `{"tokens_in":9007199254740993,"nested":{"deep":[9007199254740995,"a  b"]}}`},
		{"2026-12-22T09:00:02Z", "task.note", "user:ada", "user", "", `null`},
	}
	total := "4"
	server := newRecordedCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
		limit, offset := 100, 0
		if raw := r.URL.Query().Get("limit"); raw != "" {
			limit, _ = strconv.Atoi(raw)
			if limit < 1 || limit > 200 {
				http.Error(w, "limit must be between 1 and 200", http.StatusBadRequest)
				return
			}
		}
		if raw := r.URL.Query().Get("offset"); raw != "" {
			var err error
			if offset, err = strconv.Atoi(raw); err != nil || offset < 0 || offset > 2147483647 {
				http.Error(w, "offset must be between 0 and 2147483647", http.StatusBadRequest)
				return
			}
		}
		start := min(offset, len(rows))
		if total != "" {
			w.Header().Set("X-Conveyor-Total", total)
		}
		_, _ = io.WriteString(w, "["+strings.Join(rows[start:min(start+limit, len(rows))], ",")+"]")
	})
	const route = "GET /v1/tasks/task%2F1%20a/events"
	// columns cuts each printed line at the positions of the header names, so
	// a blank owner stays a blank column.
	columns := func(output string) [][]string {
		t.Helper()
		lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
		if got := strings.Fields(lines[0]); !slices.Equal(got, header) {
			t.Fatalf("header = %q, want %q", got, header)
		}
		parsed := [][]string{}
		for _, line := range lines[1:] {
			var row []string
			for i, name := range header {
				start, end := strings.Index(lines[0], name), len(line)
				if i+1 < len(header) {
					end = strings.Index(lines[0], header[i+1])
				}
				row = append(row, strings.TrimRight(line[start:end], " "))
			}
			parsed = append(parsed, row)
		}
		return parsed
	}
	page := func(wantRequest, wantRange string, wantRows [][]string, flags ...string) [][]string {
		t.Helper()
		stdout, stderr, err := runTaskSplit(append([]string{"events", "task/1 a"}, flags...)...)
		if got := server.take(); !slices.Equal(got, []string{wantRequest}) {
			t.Errorf("%q sent %q, want %q", flags, got, wantRequest)
		}
		if err != nil {
			t.Fatalf("%q: %v", flags, err)
		}
		got := columns(stdout)
		if !slices.EqualFunc(got, wantRows, slices.Equal[[]string]) {
			t.Fatalf("%q rows\n got %q\nwant %q", flags, got, wantRows)
		}
		if stderr != wantRange {
			t.Fatalf("%q range = %q, want %q", flags, stderr, wantRange)
		}
		return got
	}

	page(route, "", want)
	first := page(route+"?limit=2", "showing events 1-2 of 4; use --limit and --offset for more\n", want[:2], "--limit", "2")
	second := page(route+"?limit=2&offset=2", "showing events 3-4 of 4; use --limit and --offset for more\n", want[2:], "--limit", "2", "--offset", "2")
	if joined := append(first, second...); !slices.EqualFunc(joined, want, slices.Equal[[]string]) {
		t.Fatalf("the two pages join to %q, want %q", joined, want)
	}
	page(route+"?limit=2&offset=0", "showing events 1-2 of 4; use --limit and --offset for more\n", want[:2], "--limit", "2", "--offset", "0")
	page(route+"?limit=2&offset=9", "showing events 9-9 of 4; use --limit and --offset for more\n", nil, "--limit", "2", "--offset", "9")

	for _, refusal := range []struct {
		args, requests []string
		message        string
	}{
		{[]string{"task/1 a", "--offset", "0"}, nil, "--offset requires --limit"},
		{[]string{"task/1 a", "--offset", "3"}, nil, "--offset requires --limit"},
		{nil, nil, "accepts 1 arg(s), received 0"},
		{[]string{"task/1 a", "other"}, nil, "accepts 1 arg(s), received 2"},
		{[]string{"task/1 a", "--state", "queued"}, nil, "unknown flag: --state"},
		{[]string{"task/1 a", "--limit", "0"}, []string{route + "?limit=0"}, "400 Bad Request: limit must be between 1 and 200"},
		{[]string{"task/1 a", "--limit", "201"}, []string{route + "?limit=201"}, "400 Bad Request: limit must be between 1 and 200"},
		{[]string{"task/1 a", "--limit", "2", "--offset=-1"}, []string{route + "?limit=2&offset=-1"}, "400 Bad Request: offset must be between 0 and 2147483647"},
	} {
		stdout, _, err := runTaskSplit(append([]string{"events"}, refusal.args...)...)
		if got := server.take(); !slices.Equal(got, refusal.requests) {
			t.Fatalf("%q sent %q, want %q", refusal.args, got, refusal.requests)
		}
		if err == nil || err.Error() != refusal.message {
			t.Fatalf("%q error = %v, want %q", refusal.args, err, refusal.message)
		}
		if stdout != "" {
			t.Fatalf("%q printed %q beside its error", refusal.args, stdout)
		}
	}

	// The same server with no total prints the rows and no range.
	total = ""
	page(route+"?limit=2", "", want[:2], "--limit", "2")
	total = "many"
	stdout, _, err := runTaskSplit("events", "task/1 a")
	if got := server.take(); !slices.Equal(got, []string{route}) {
		t.Fatalf("bad total sent %q", got)
	}
	if err == nil || err.Error() != `invalid X-Conveyor-Total "many"` || stdout != "" {
		t.Fatalf("bad total: error = %v, output = %q", err, stdout)
	}
}

func TestTaskShowUsageByOrigin(t *testing.T) {
	const (
		mixed  = `{"provider":{"tokens_in":11,"tokens_out":3,"cache_read_tokens":0,"cache_write_tokens":0},"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":0}}`
		single = `{"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":0}}`
	)
	cost := func(value float64) *float64 { return &value }
	job := func(id, runner string, in, out, cacheRead, cacheWrite int64, price *float64) core.Job {
		return core.Job{ID: id, TaskID: "task-1", Runner: runner, TokensIn: in, TokensOut: out, CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite, CostUSD: price}
	}
	// Each order carries figures that differ from its job's, so a total that
	// reads an order's figures shows.
	order := func(id string, selfReported bool) core.WorkOrder {
		return core.WorkOrder{ID: id, TaskID: "task-1", JobID: id, SelfReported: selfReported, UsageReported: true, TokensIn: 800001, TokensOut: 800002, CostUSD: 800003}
	}
	triage := job("triage", "in-process", 11, 3, 0, 0, nil)
	counted := job("implement/1 a", "external", 23, 7, 5, 2, cost(0))
	const countedRead = "GET /v1/work-orders/implement%2F1%20a"

	type answers struct {
		jobs   []core.Job
		orders map[string]core.WorkOrder
		// fail replaces the answer of the order read.
		fail http.HandlerFunc
	}
	// serve pages the jobs one at a time, so a total needs every page.
	serve := func(t *testing.T, a *answers) *recordedCLIServer {
		return newRecordedCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch id, isOrder := strings.CutPrefix(r.URL.Path, "/v1/work-orders/"); {
			case isOrder && a.fail != nil:
				a.fail(w, r)
			case isOrder:
				stored, ok := a.orders[id]
				if !ok {
					http.Error(w, "work order not found", http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(stored)
			case r.URL.Path == "/v1/tasks/task-1":
				_ = json.NewEncoder(w).Encode(core.Task{ID: "task-1", Title: "Usage", PlanState: core.PlanCompleted})
			case r.URL.Path == "/v1/tasks/task-1/jobs":
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				w.Header().Set("X-Conveyor-Total", strconv.Itoa(len(a.jobs)))
				_ = json.NewEncoder(w).Encode(a.jobs[min(offset, len(a.jobs)):min(offset+1, len(a.jobs))])
			default:
				http.NotFound(w, r)
			}
		})
	}
	orderReads := func(requests []string) []string {
		var reads []string
		for _, request := range requests {
			if strings.Contains(request, "/v1/work-orders") {
				reads = append(reads, request)
			}
		}
		return reads
	}
	check := func(t *testing.T, server *recordedCLIServer, jobs []core.Job, reads []string, want string) {
		t.Helper()
		stdout, stderr, err := runTaskSplit("show", "task-1")
		requests := server.take()
		if len(requests) == 0 || requests[0] != "GET /v1/tasks/task-1" {
			t.Fatalf("requests = %q, want the task read first", requests)
		}
		if got := orderReads(requests); !slices.Equal(got, reads) {
			t.Errorf("order reads = %q, want %q", got, reads)
		}
		if err != nil {
			t.Fatalf("task show: %v", err)
		}
		if stderr != "Plan state: completed\n" {
			t.Fatalf("standard error = %q", stderr)
		}
		var shown struct {
			Task  core.Task       `json:"task"`
			Jobs  []core.Job      `json:"jobs"`
			Usage json.RawMessage `json:"usage"`
		}
		if err = json.Unmarshal([]byte(stdout), &shown); err != nil {
			t.Fatalf("output %q: %v", stdout, err)
		}
		if shown.Task.ID != "task-1" || shown.Task.Title != "Usage" || len(shown.Jobs) != len(jobs) {
			t.Fatalf("task = %+v with %d jobs, want %d", shown.Task, len(shown.Jobs), len(jobs))
		}
		for i := range jobs {
			if shown.Jobs[i].ID != jobs[i].ID || shown.Jobs[i].TokensIn != jobs[i].TokensIn {
				t.Fatalf("job %d = %+v, want %+v", i, shown.Jobs[i], jobs[i])
			}
		}
		var usage bytes.Buffer
		if len(shown.Usage) > 0 {
			if err = json.Compact(&usage, shown.Usage); err != nil {
				t.Fatal(err)
			}
		}
		if usage.String() != want {
			t.Fatalf("usage\n got %s\nwant %s", usage.String(), want)
		}
	}

	wrong := func(id string, change func(*core.WorkOrder)) core.WorkOrder {
		answer := order(id, true)
		change(&answer)
		return answer
	}
	for _, tc := range []struct {
		name   string
		jobs   []core.Job
		orders map[string]core.WorkOrder
		reads  []string
		want   string
	}{
		{"mixed", []core.Job{triage, counted}, map[string]core.WorkOrder{counted.ID: order(counted.ID, true)}, []string{countedRead}, mixed},
		{"single", []core.Job{counted}, map[string]core.WorkOrder{counted.ID: order(counted.ID, true)}, []string{countedRead}, single},
		{"provider only", []core.Job{triage}, nil, nil, `{"provider":{"tokens_in":11,"tokens_out":3,"cache_read_tokens":0,"cache_write_tokens":0}}`},
		{"no jobs", nil, nil, nil, `{}`},
		{
			"external zeros with a zero report", []core.Job{job("implement-1", "external", 0, 0, 0, 0, nil), job("review-1", "external", 0, 0, 0, 0, nil)},
			map[string]core.WorkOrder{"implement-1": order("implement-1", true)}, nil, `{}`,
		},
		{
			"a paid cache job beside a stored zero cost", []core.Job{job("cache", "external", 0, 0, 5, 0, cost(1)), job("zero", "external", 0, 0, 0, 0, cost(0))},
			map[string]core.WorkOrder{"cache": order("cache", true), "zero": order("zero", true)},
			[]string{"GET /v1/work-orders/cache", "GET /v1/work-orders/zero"},
			`{"self_reported":{"tokens_in":0,"tokens_out":0,"cache_read_tokens":5,"cache_write_tokens":0,"cost_usd":1}}`,
		},
		{
			"cache reads alone with no cost", []core.Job{job("cache-read", "external", 0, 0, 5, 0, nil)},
			map[string]core.WorkOrder{"cache-read": order("cache-read", true)},
			[]string{"GET /v1/work-orders/cache-read"},
			`{"self_reported":{"tokens_in":0,"tokens_out":0,"cache_read_tokens":5,"cache_write_tokens":0}}`,
		},
		{
			"cache writes alone with no cost", []core.Job{job("cache-write", "external", 0, 0, 0, 2, nil)},
			map[string]core.WorkOrder{"cache-write": order("cache-write", true)},
			[]string{"GET /v1/work-orders/cache-write"},
			`{"self_reported":{"tokens_in":0,"tokens_out":0,"cache_read_tokens":0,"cache_write_tokens":2}}`,
		},
		{
			"a stored zero cost alone", []core.Job{job("zero-cost", "external", 0, 0, 0, 0, cost(0))},
			map[string]core.WorkOrder{"zero-cost": order("zero-cost", true)},
			[]string{"GET /v1/work-orders/zero-cost"},
			`{"self_reported":{"tokens_in":0,"tokens_out":0,"cache_read_tokens":0,"cache_write_tokens":0,"cost_usd":0}}`,
		},
		{
			"counts past 64 bits in two jobs", []core.Job{job("implement-1", "external", 1<<62, 1<<62, 1<<62, 1<<62, nil), job("review-1", "external", 1<<62, 1<<62, 1<<62, 1<<62, nil)},
			map[string]core.WorkOrder{"implement-1": order("implement-1", true), "review-1": order("review-1", true)},
			[]string{"GET /v1/work-orders/implement-1", "GET /v1/work-orders/review-1"},
			`{"self_reported":{"tokens_in":9223372036854775808,"tokens_out":9223372036854775808,"cache_read_tokens":9223372036854775808,"cache_write_tokens":9223372036854775808}}`,
		},
		{
			"costs past a float in two jobs", []core.Job{job("implement-1", "external", 1, 0, 0, 0, cost(1e308)), job("review-1", "external", 2, 0, 0, 0, cost(1e308))},
			map[string]core.WorkOrder{"implement-1": order("implement-1", true), "review-1": order("review-1", true)},
			[]string{"GET /v1/work-orders/implement-1", "GET /v1/work-orders/review-1"},
			`{"self_reported":{"tokens_in":3,"tokens_out":0,"cache_read_tokens":0,"cache_write_tokens":0,"cost_usd":2e+308}}`,
		},
		{
			"every total past its limit in three jobs", []core.Job{job("implement-1", "external", math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64, cost(1e308)), job("review-1", "external", math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64, cost(1e308)), job("review-2", "external", math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64, cost(1e308))},
			map[string]core.WorkOrder{"implement-1": order("implement-1", true), "review-1": order("review-1", true), "review-2": order("review-2", true)},
			[]string{"GET /v1/work-orders/implement-1", "GET /v1/work-orders/review-1", "GET /v1/work-orders/review-2"},
			`{"self_reported":{"tokens_in":27670116110564327421,"tokens_out":27670116110564327421,"cache_read_tokens":27670116110564327421,"cache_write_tokens":27670116110564327421,"cost_usd":3e+308}}`,
		},
		{
			"ordinary counts and costs keep their text", []core.Job{job("implement-1", "external", 20, 5, 4, 1, cost(0.1)), job("review-1", "external", 3, 2, 1, 1, cost(0.2))},
			map[string]core.WorkOrder{"implement-1": order("implement-1", true), "review-1": order("review-1", true)},
			[]string{"GET /v1/work-orders/implement-1", "GET /v1/work-orders/review-1"},
			`{"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":0.30000000000000004}}`,
		},
		{
			"a paid job beside one that never ran", []core.Job{job("implement-1", "external", 23, 7, 5, 2, cost(1)), job("review-1", "external", 0, 0, 0, 0, nil)},
			map[string]core.WorkOrder{"implement-1": order("implement-1", true)}, []string{"GET /v1/work-orders/implement-1"},
			`{"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2}}`,
		},
		{
			"jobs with no known source beside a counted one",
			[]core.Job{
				job("old-worker", "worker", 700001, 0, 0, 0, nil), job("fallback", "external", 700002, 0, 0, 0, nil), job("missing", "external", 700003, 0, 0, 0, nil),
				job("wrong-job", "external", 700004, 0, 0, 0, nil), job("wrong-task", "external", 700005, 0, 0, 0, nil), job("wrong-order", "external", 700006, 0, 0, 0, nil), counted,
			},
			map[string]core.WorkOrder{
				"old-worker": order("old-worker", true), "fallback": order("fallback", false), counted.ID: order(counted.ID, true),
				"wrong-job":   wrong("wrong-job", func(o *core.WorkOrder) { o.JobID = "elsewhere" }),
				"wrong-task":  wrong("wrong-task", func(o *core.WorkOrder) { o.TaskID = "task-2" }),
				"wrong-order": wrong("missing", func(*core.WorkOrder) {}),
			},
			[]string{
				"GET /v1/work-orders/fallback", "GET /v1/work-orders/missing", "GET /v1/work-orders/wrong-job",
				"GET /v1/work-orders/wrong-task", "GET /v1/work-orders/wrong-order", countedRead,
			},
			single,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, serve(t, &answers{jobs: tc.jobs, orders: tc.orders}), tc.jobs, tc.reads, tc.want)
		})
	}

	t.Run("output that cannot be written", func(t *testing.T) {
		server := serve(t, &answers{jobs: []core.Job{triage, counted}, orders: map[string]core.WorkOrder{counted.ID: order(counted.ID, true)}})
		check(t, server, []core.Job{triage, counted}, []string{countedRead}, mixed)
		root := taskRoot()
		root.SetOut(refusingWriter{})
		root.SetErr(io.Discard)
		root.SetArgs([]string{"task", "show", "task-1"})
		err := root.Execute()
		if got := orderReads(server.take()); !slices.Equal(got, []string{countedRead}) {
			t.Fatalf("order reads = %q", got)
		}
		if !errors.Is(err, errRefusedWrite) {
			t.Fatalf("task show error = %v, want the write error", err)
		}
		// No server answer decodes to a value that JSON refuses, so the
		// printer itself gets one, beside the same value in finite form.
		var out strings.Builder
		if err = printTaskJSON(&out, map[string]any{"jobs": []core.Job{job("implement-1", "external", 1, 0, 0, 0, cost(1))}}); err != nil || !strings.Contains(out.String(), `"cost_usd": 1`) {
			t.Fatalf("finite cost: output = %q, error = %v", out.String(), err)
		}
		out.Reset()
		err = printTaskJSON(&out, map[string]any{"jobs": []core.Job{job("implement-1", "external", 1, 0, 0, 0, cost(math.Inf(1)))}})
		if err == nil || !strings.Contains(err.Error(), "encode task") || out.Len() != 0 {
			t.Fatalf("infinite cost: output = %q, error = %v", out.String(), err)
		}
	})

	for _, tc := range []struct {
		name, message string
		fail          http.HandlerFunc
	}{
		{"server failure", "500 Internal Server Error: internal server error", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}},
		{"transport failure", "is conveyord running?", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{"unreadable answer", "unexpected EOF", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"id":`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The same task first shows its total, so the failed read is the
			// only difference.
			a := &answers{jobs: []core.Job{triage, counted}, orders: map[string]core.WorkOrder{counted.ID: order(counted.ID, true)}}
			server := serve(t, a)
			check(t, server, a.jobs, []string{countedRead}, mixed)
			a.fail = tc.fail
			stdout, _, err := runTaskSplit("show", "task-1")
			reads := orderReads(server.take())
			if len(reads) == 0 || reads[0] != countedRead {
				t.Fatalf("order reads = %q, want the failed read of %q", reads, countedRead)
			}
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want %q", err, tc.message)
			}
			if stdout != "" {
				t.Fatalf("task show printed %q beside its error", stdout)
			}
		})
	}
}
