package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/cmd/conveyor/localgit"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
)

type registeredWorktree struct {
	Path     string
	Branch   string
	Locked   bool
	Prunable bool
}

type worktreeCleanupResult struct {
	Worktree        string
	Branch          string
	Path            string
	ProcessWarnings []string
}

// checkoutTaskAtRoot resolves the task worktree with a fixed container and
// discards the primary checkout warnings.
func checkoutTaskAtRoot(ctx context.Context, branch, base, repo, repoURL, taskID, destination, worktreeRoot string) (string, error) {
	return checkoutTaskWithPlacement(ctx, branch, base, repo, repoURL, taskID, destination, fixedWorktreePlacement(worktreeRoot), io.Discard)
}

// checkoutTaskWithPlacement resolves one safe, task-dedicated checkout without
// switching or rewriting the operator's primary checkout (component-git-delivery;
// DEC-10). The placement is read only when a new worktree is created. After it
// creates a worktree, it writes one line to warnings for each unrelated
// condition of the primary checkout (DEC-284).
func checkoutTaskWithPlacement(ctx context.Context, branch, base, repo, repoURL, taskID, destination string, placement worktreePlacement, warnings io.Writer) (string, error) {
	root, err := repositoryRoot(ctx)
	if err != nil {
		return "", fmt.Errorf("checkout must run from inside the target repository; change into its primary checkout: %w", err)
	}
	// Identity precedes fetches, ref inspection, worktree reuse, and creation.
	// A directory label is never accepted as proof of repository ownership
	// (component-git-delivery).
	if err := localgit.VerifyRepositoryIdentity(ctx, root, repo, repoURL); err != nil {
		return "", err
	}
	worktrees, err := listRegisteredWorktrees(ctx, root)
	if err != nil {
		return "", err
	}
	primary, err := primaryWorktreeRoot(ctx, root)
	if err != nil {
		return "", err
	}
	if filepath.Clean(primary) != filepath.Clean(root) {
		if err := localgit.VerifyRepositoryIdentity(ctx, primary, repo, repoURL); err != nil {
			return "", err
		}
	}
	var assigned *registeredWorktree
	for i := range worktrees {
		entry := &worktrees[i]
		if entry.Branch != "refs/heads/"+branch {
			continue
		}
		if assigned != nil {
			return "", fmt.Errorf("task branch %s is registered in multiple worktrees", branch)
		}
		assigned = entry
	}
	// Four conditions of the primary checkout block a new task worktree, at any
	// destination (DEC-284; component-git-delivery; req-delegated-execution
	// REQ-3):
	//   - a Git operation in progress in the primary, refused here for creation
	//     and for reuse;
	//   - the task branch checked out in the primary, refused below as the
	//     shared primary checkout, and by Git itself;
	//   - the primary as the destination, refused below;
	//   - an in-repository worktree folder without its local exclude entry,
	//     because `git add -A` in the primary could stage the nested worktree.
	//     requireLocalExcludeEntries refuses it below.
	// Uncommitted changes, untracked files, and a detached HEAD in the primary
	// guard no Git hazard, so each one is only named in a warning:
	//   - Fetches write only refs/remotes/origin/*, and `worktree add -b`
	//     refuses an existing name, so no command below moves the primary's
	//     branch or overwrites a branch (DEC-10).
	//   - No command below writes the primary's index or working tree, so its
	//     uncommitted files stay as they are.
	if operation, err := inProgressGitOperation(ctx, primary); err != nil {
		return "", err
	} else if operation != "" {
		return "", fmt.Errorf("primary checkout is unsafe: Git operation %s is in progress", operation)
	}
	// The implicit container is resolved only for a new worktree. An
	// in-repository container gets its local exclude entry here, before the
	// entries of all nested worktrees are checked.
	implicitDestination := destination == ""
	var worktreeRoot string
	if implicitDestination && assigned == nil {
		if worktreeRoot, err = placement.prepare(ctx, primary, repo, taskID, branch); err != nil {
			return "", err
		}
	}
	if implicitDestination {
		if assigned == nil {
			destination, err = implicitCheckoutDestination(worktreeRoot, repo, taskID, branch)
			if err != nil {
				return "", err
			}
		}
	} else {
		requested := destination
		destination, err = resolveExplicitDestination(requested)
		if err != nil {
			if assigned == nil {
				// The parent folder may not exist yet. Name a missing local
				// exclude entry first, from the part of the path that exists.
				if entryErr := requireEntryForUnresolvedDestination(ctx, primary, taskID, requested); entryErr != nil {
					return "", entryErr
				}
			}
			return "", err
		}
	}

	if assigned != nil {
		if filepath.Clean(assigned.Path) == filepath.Clean(primary) {
			return "", fmt.Errorf("task branch %s is checked out in the shared primary checkout %s", branch, primary)
		}
		if assigned.Locked || assigned.Prunable {
			return "", fmt.Errorf("task branch %s is registered in an unavailable worktree at %s", branch, assigned.Path)
		}
		actualBranch, err := worktreeBranch(ctx, assigned.Path)
		if err != nil {
			return "", fmt.Errorf("task worktree %s is unsafe: %w", assigned.Path, err)
		}
		if actualBranch != branch {
			return "", fmt.Errorf("task worktree %s owns %s instead of %s", assigned.Path, actualBranch, branch)
		}
		if operation, opErr := inProgressGitOperation(ctx, assigned.Path); opErr != nil {
			return "", opErr
		} else if operation != "" {
			return "", fmt.Errorf("task worktree %s has Git operation %s in progress", assigned.Path, operation)
		}
		status, statusErr := gitOutput(ctx, assigned.Path, "status", "--porcelain", "--untracked-files=normal")
		if statusErr != nil {
			return "", statusErr
		}
		if strings.TrimSpace(status) != "" {
			return "", fmt.Errorf("task worktree %s is unsafe: worktree has uncommitted or untracked changes", assigned.Path)
		}
	}
	canonicalPrimary, err := canonicalWorktreePath(primary)
	if err != nil {
		return "", err
	}
	if assigned == nil && filepath.Clean(destination) == canonicalPrimary {
		return "", fmt.Errorf("refusing to use the primary checkout %s as the task worktree", primary)
	}
	var conditions []string
	if assigned == nil {
		if err := requireLocalExcludeEntries(ctx, primary, taskID, destination, worktrees); err != nil {
			return "", err
		}
		if conditions, err = unrelatedPrimaryConditions(ctx, primary); err != nil {
			return "", err
		}
	}
	baseRef := "refs/remotes/origin/" + base
	if _, err := gitOutput(ctx, primary, "fetch", "--no-tags", "origin", "refs/heads/"+base+":"+baseRef); err != nil {
		return "", fmt.Errorf("fetch assigned base %s: %w", base, err)
	}
	if !gitRefExists(ctx, primary, baseRef) {
		return "", fmt.Errorf("assigned base origin/%s is unavailable", base)
	}

	localRef := "refs/heads/" + branch
	remoteRef := "refs/remotes/origin/" + branch
	remoteListing, err := gitOutput(ctx, primary, "ls-remote", "--heads", "origin", localRef)
	if err != nil {
		return "", err
	}
	remoteExists := strings.TrimSpace(remoteListing) != ""
	if remoteExists {
		if _, err := gitOutput(ctx, primary, "fetch", "--no-tags", "origin", localRef+":"+remoteRef); err != nil {
			return "", fmt.Errorf("fetch assigned task branch %s: %w", branch, err)
		}
	}
	localExists := gitRefExists(ctx, primary, localRef)
	remoteAhead := false
	if localExists && remoteExists {
		switch {
		case gitIsAncestor(ctx, primary, localRef, remoteRef):
			remoteAhead = !gitIsAncestor(ctx, primary, remoteRef, localRef)
		case gitIsAncestor(ctx, primary, remoteRef, localRef):
			// Preserve local commits that have not been pushed yet.
		default:
			return "", fmt.Errorf("task branch %s diverged between the local clone and origin", branch)
		}
	}

	if assigned != nil {
		if remoteAhead {
			if _, err := gitOutput(ctx, assigned.Path, "merge", "--ff-only", remoteRef); err != nil {
				return "", fmt.Errorf("fast-forward existing task worktree: %w", err)
			}
		}
		return assigned.Path, nil
	}

	for _, entry := range worktrees {
		if filepath.Clean(entry.Path) == destination {
			occupying := strings.TrimPrefix(entry.Branch, "refs/heads/")
			if occupying == "" {
				occupying = entry.Branch
			}
			return "", fmt.Errorf("destination %s is already a registered worktree for %s at %s", destination, occupying, entry.Path)
		}
	}
	if _, err := os.Lstat(destination); err == nil {
		return "", fmt.Errorf("destination %s already exists but is not the assigned task worktree", destination)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect destination %s: %w", destination, err)
	}
	if implicitDestination && assigned == nil {
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return "", fmt.Errorf("create implicit worktree container: %w", err)
		}
		validated, err := implicitCheckoutDestination(worktreeRoot, repo, taskID, branch)
		if err != nil {
			return "", err
		}
		if filepath.Clean(validated) != filepath.Clean(destination) {
			return "", fmt.Errorf("implicit worktree destination changed during validation: %s became %s", destination, validated)
		}
	}

	switch {
	case localExists:
		if _, err := gitOutput(ctx, primary, "worktree", "add", destination, branch); err != nil {
			return "", err
		}
		if remoteAhead {
			if _, err := gitOutput(ctx, destination, "merge", "--ff-only", remoteRef); err != nil {
				return "", fmt.Errorf("fast-forward new task worktree: %w", err)
			}
		}
	case remoteExists:
		if _, err := gitOutput(ctx, primary, "worktree", "add", "--track", "-b", branch, destination, remoteRef); err != nil {
			return "", err
		}
	default:
		if _, err := gitOutput(ctx, primary, "worktree", "add", "-b", branch, destination, baseRef); err != nil {
			return "", err
		}
	}
	actualBranch, err := requireSafeWorktree(ctx, destination)
	if err != nil {
		return "", fmt.Errorf("created task worktree is unsafe: %w", err)
	}
	if actualBranch != branch {
		return "", fmt.Errorf("created task worktree owns %s instead of %s", actualBranch, branch)
	}
	for _, condition := range conditions {
		fmt.Fprintf(warnings, "warning: primary checkout %s has %s\n", printableName(primary), condition)
	}
	return destination, nil
}

// requireEntryForUnresolvedDestination checks the local exclude entry of an
// explicit destination whose parent folder does not exist. It creates nothing.
// A nil result, also for a path that cannot be resolved at all, leaves the
// caller's own path error in place.
func requireEntryForUnresolvedDestination(ctx context.Context, primary, taskID, destination string) error {
	absolute, err := filepath.Abs(destination)
	if err != nil {
		return nil
	}
	resolved, err := canonicalPathThroughExistingParent(absolute)
	if err != nil {
		return nil
	}
	return requireLocalExcludeEntries(ctx, primary, taskID, resolved, nil)
}

// unrelatedPrimaryConditions names each condition of the primary checkout that
// checkout reports without refusing, in a fixed order (DEC-284). It reads the
// primary without taking Git's optional index lock, and it returns every read
// failure.
func unrelatedPrimaryConditions(ctx context.Context, primary string) ([]string, error) {
	status, _, err := gitStdout(ctx, primary, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	if err != nil {
		return nil, fmt.Errorf("read primary checkout %s: %w", printableName(primary), err)
	}
	uncommitted, untracked, err := parsePorcelainStatus(status)
	if err != nil {
		return nil, fmt.Errorf("read primary checkout %s: %w", printableName(primary), err)
	}
	if _, _, err := gitStdout(ctx, primary, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return nil, fmt.Errorf("read HEAD of primary checkout %s: %w", printableName(primary), err)
	}
	_, exitCode, err := gitStdout(ctx, primary, "symbolic-ref", "--quiet", "HEAD")
	detached := exitCode == 1
	if err != nil && !detached {
		return nil, fmt.Errorf("read HEAD of primary checkout %s: %w", printableName(primary), err)
	}
	var conditions []string
	if uncommitted {
		conditions = append(conditions, "uncommitted changes")
	}
	if untracked {
		conditions = append(conditions, "untracked files")
	}
	if detached {
		conditions = append(conditions, "a detached HEAD")
	}
	return conditions, nil
}

// printableName returns a file name for a message. A name with a control
// character, such as a newline, is escaped, so it stays on one line and cannot
// change the terminal. Any other name is returned unchanged.
func printableName(name string) string {
	if !strings.ContainsFunc(name, unicode.IsControl) {
		return name
	}
	quoted := strconv.Quote(name)
	return quoted[1 : len(quoted)-1]
}

// parsePorcelainStatus reads `git status --porcelain=v1 -z` records. Each
// record is "XY <path>" and ends with NUL. A rename or copy has one more record
// that holds only its source path.
func parsePorcelainStatus(status string) (uncommitted, untracked bool, err error) {
	if status == "" {
		return false, false, nil
	}
	body, terminated := strings.CutSuffix(status, "\x00")
	if !terminated {
		return false, false, fmt.Errorf("git status output ends inside a record")
	}
	records := strings.Split(body, "\x00")
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 || record[2] != ' ' {
			return false, false, fmt.Errorf("git status record %q is malformed", record)
		}
		code := record[:2]
		if code == "??" {
			untracked = true
			continue
		}
		if code == "  " || strings.Trim(code, " MTADRCU") != "" {
			return false, false, fmt.Errorf("git status record %q is malformed", record)
		}
		uncommitted = true
		if strings.ContainsAny(code, "RC") {
			if i++; i >= len(records) || records[i] == "" {
				return false, false, fmt.Errorf("git status record %q names no source path", record)
			}
		}
	}
	return uncommitted, untracked, nil
}

func worktreeBranch(ctx context.Context, path string) (string, error) {
	ref, err := gitOutput(ctx, path, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", fmt.Errorf("detached HEAD or unreadable branch")
	}
	branch, ok := strings.CutPrefix(strings.TrimSpace(ref), "refs/heads/")
	if !ok || branch == "" {
		return "", fmt.Errorf("detached HEAD or unreadable branch")
	}
	return branch, nil
}

// maybeAttachOperatorCheckout remaps Task.Branch to the current non-primary
// named HEAD for explicit `conveyor checkout --attach` when it differs, then
// leaves checkout to adopt that worktree (req-task-branch-assignment AC-2.2 to
// AC-2.6; component-git-delivery). Primary checkouts, detached or missing local
// branches, divergent history, and dirty or busy worktrees are refused before
// any attach request; HEAD matching the current assignment skips attach
// (AC-2.3).
func maybeAttachOperatorCheckout(ctx context.Context, c *client, taskID, assignment, repo, repoURL string) (string, error) {
	branch, _, lock, err := attachOperatorCheckoutWithLock(ctx, c, taskID, assignment, "", "", repo, repoURL)
	if lock != nil {
		lock.close()
	}
	return branch, err
}

// attachOperatorCheckoutWithLock validates origins, resolves any explicit
// destination, acquires the candidate branch writer lock, preflights primary
// operation state, worktree registration, cleanliness, and remote/local branch
// history before calling attachTaskBranch, and returns the resolved branch,
// destination, and held writer lock for checkoutTaskWithPlacement
// (component-git-delivery invariants 8, 10, 12, 16, 17).
func attachOperatorCheckoutWithLock(ctx context.Context, c *client, taskID, assignment, base, destination, repo, repoURL string) (string, string, *worktreeWriter, error) {
	if c == nil {
		return assignment, destination, nil, fmt.Errorf("a credential is required to attach a task branch; run `conveyor auth login`")
	}
	root, err := repositoryRoot(ctx)
	if err != nil {
		return assignment, destination, nil, fmt.Errorf("checkout must run from inside the target repository; change into its primary checkout: %w", err)
	}
	if err := localgit.VerifyRepositoryIdentity(ctx, root, repo, repoURL); err != nil {
		return assignment, destination, nil, err
	}
	primary, err := primaryWorktreeRoot(ctx, root)
	if err != nil {
		return assignment, destination, nil, err
	}
	current, err := canonicalWorktreePath(root)
	if err != nil {
		return assignment, destination, nil, err
	}
	canonicalPrimary, err := canonicalWorktreePath(primary)
	if err != nil {
		return assignment, destination, nil, err
	}
	if current == canonicalPrimary {
		return assignment, destination, nil, fmt.Errorf("refusing to attach from the primary checkout %s; run `conveyor checkout --attach` from a linked non-primary worktree", primary)
	}
	if err := localgit.VerifyRepositoryIdentity(ctx, primary, repo, repoURL); err != nil {
		return assignment, destination, nil, err
	}
	if destination != "" {
		destination, err = resolveExplicitDestination(destination)
		if err != nil {
			return assignment, destination, nil, err
		}
	}
	head, err := worktreeBranch(ctx, root)
	if err != nil {
		return assignment, destination, nil, err
	}
	if !gitRefExists(ctx, primary, "refs/heads/"+head) {
		return assignment, destination, nil, fmt.Errorf("branch %s does not exist in this repository", head)
	}
	writerPath, err := worktreeWriterPath(ctx, root, head, repo, repoURL)
	if err != nil {
		return assignment, destination, nil, err
	}
	exclusive, err := acquireWorktreeWriter(ctx, writerPath)
	if err != nil {
		return assignment, destination, nil, err
	}
	fail := func(err error) (string, string, *worktreeWriter, error) {
		exclusive.close()
		return assignment, destination, nil, err
	}
	if operation, err := inProgressGitOperation(ctx, primary); err != nil {
		return fail(err)
	} else if operation != "" {
		return fail(fmt.Errorf("primary checkout is unsafe: Git operation %s is in progress", operation))
	}
	worktrees, err := listRegisteredWorktrees(ctx, primary)
	if err != nil {
		return fail(err)
	}
	var registered *registeredWorktree
	for i := range worktrees {
		entry := &worktrees[i]
		if entry.Branch != "refs/heads/"+head {
			continue
		}
		if registered != nil {
			return fail(fmt.Errorf("task branch %s is registered in multiple worktrees", head))
		}
		registered = entry
	}
	if registered == nil {
		return fail(fmt.Errorf("task branch %s is not registered in a linked worktree", head))
	}
	canonicalRegistered, err := canonicalWorktreePath(registered.Path)
	if err != nil {
		return fail(err)
	}
	if canonicalRegistered == canonicalPrimary {
		return fail(fmt.Errorf("task branch %s is checked out in the shared primary checkout %s", head, primary))
	}
	if canonicalRegistered != current {
		return fail(fmt.Errorf("task branch %s is registered in another worktree at %s", head, registered.Path))
	}
	if registered.Locked || registered.Prunable {
		return fail(fmt.Errorf("task branch %s is registered in an unavailable worktree at %s", head, registered.Path))
	}
	if head == assignment {
		return assignment, destination, exclusive, nil
	}
	if operation, err := inProgressGitOperation(ctx, root); err != nil {
		return fail(err)
	} else if operation != "" {
		return fail(fmt.Errorf("Git operation %s is in progress", operation))
	}
	status, err := gitOutput(ctx, root, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return fail(err)
	}
	if strings.TrimSpace(status) != "" {
		return fail(fmt.Errorf("worktree has uncommitted or untracked changes"))
	}
	if err := checkBranchHistoryForAttach(ctx, primary, base, head); err != nil {
		return fail(err)
	}
	task, err := c.attachTaskBranch(taskID, head)
	if err != nil {
		return fail(err)
	}
	resolved := head
	if strings.TrimSpace(task.Branch) != "" {
		resolved = strings.TrimSpace(task.Branch)
	}
	if resolved != head {
		exclusive.close()
		resolvedPath, err := worktreeWriterPath(ctx, root, resolved, repo, repoURL)
		if err != nil {
			return resolved, destination, nil, err
		}
		exclusive, err = acquireWorktreeWriter(ctx, resolvedPath)
		if err != nil {
			return resolved, destination, nil, err
		}
	}
	return resolved, destination, exclusive, nil
}

func resolveExplicitDestination(destination string) (string, error) {
	if destination == "" {
		return "", nil
	}
	if !filepath.IsAbs(destination) {
		var err error
		destination, err = filepath.Abs(destination)
		if err != nil {
			return "", err
		}
	}
	return canonicalWorktreePath(destination)
}

func checkBranchHistoryForAttach(ctx context.Context, primary, base, branch string) error {
	if strings.TrimSpace(base) != "" {
		baseRef := "refs/remotes/origin/" + base
		if _, err := gitOutput(ctx, primary, "fetch", "--no-tags", "origin", "refs/heads/"+base+":"+baseRef); err != nil {
			return fmt.Errorf("fetch assigned base %s: %w", base, err)
		}
		if !gitRefExists(ctx, primary, baseRef) {
			return fmt.Errorf("assigned base origin/%s is unavailable", base)
		}
	}
	localRef := "refs/heads/" + branch
	remoteRef := "refs/remotes/origin/" + branch
	remoteListing, err := gitOutput(ctx, primary, "ls-remote", "--heads", "origin", localRef)
	if err != nil {
		return err
	}
	if strings.TrimSpace(remoteListing) == "" {
		return nil
	}
	if _, err := gitOutput(ctx, primary, "fetch", "--no-tags", "origin", localRef+":"+remoteRef); err != nil {
		return fmt.Errorf("fetch assigned task branch %s: %w", branch, err)
	}
	if gitRefExists(ctx, primary, localRef) {
		if !gitIsAncestor(ctx, primary, localRef, remoteRef) && !gitIsAncestor(ctx, primary, remoteRef, localRef) {
			return fmt.Errorf("task branch %s diverged between the local clone and origin", branch)
		}
	}
	return nil
}

func otherOpenTaskHoldingBranch(tasks []core.Task, taskID, repo, branch string) (string, bool) {
	for _, item := range tasks {
		if item.ID == taskID || item.Repo != repo || item.Branch != branch {
			continue
		}
		if core.TaskTerminal(item.State) {
			continue
		}
		return item.ID, true
	}
	return "", false
}

func skippedOccupiedWorktreeCleanup() worktreeCleanupResult {
	return worktreeCleanupResult{Worktree: "skipped", Branch: "retained", Path: "-"}
}

// repositoryCheckoutMode says which checkout of the repository a command can
// run from.
type repositoryCheckoutMode int

const (
	// anyRepositoryCheckout admits the primary checkout or a linked worktree,
	// for conveyor checkout.
	anyRepositoryCheckout repositoryCheckoutMode = iota
	// primaryRepositoryCheckout admits only the primary checkout, for
	// conveyor done.
	primaryRepositoryCheckout
)

// verifyTaskRepository is the one origin check that conveyor checkout and
// conveyor done share. It reads the workspace configuration with the caller's
// credential before any Git command, then requires the current checkout's
// origin to be the task's configured repository. It returns the checked root
// and the configured URL (component-git-delivery).
func verifyTaskRepository(ctx context.Context, c *client, task core.Task, mode repositoryCheckoutMode) (string, string, error) {
	record, err := c.getWorkspaceConfig()
	if err != nil {
		return "", "", fmt.Errorf("load configured identity for repository %q: %w", task.Repo, err)
	}
	repoURL := ""
	for _, configured := range record.Document.Repos {
		if configured.Name == task.Repo {
			repoURL = configured.URL
			break
		}
	}
	if strings.TrimSpace(repoURL) == "" {
		return "", "", fmt.Errorf("assigned repository %q is missing from workspace configuration", task.Repo)
	}
	var root string
	if mode == primaryRepositoryCheckout {
		if root, err = donePrimaryCheckout(ctx); err != nil {
			return "", "", err
		}
	} else if root, err = repositoryRoot(ctx); err != nil {
		return "", "", fmt.Errorf("checkout must run from inside the target repository; change into its primary checkout: %w", err)
	}
	if err := localgit.VerifyRepositoryIdentity(ctx, root, task.Repo, repoURL); err != nil {
		return "", "", err
	}
	return root, repoURL, nil
}

// donePrimaryCheckout resolves the primary checkout and refuses when the
// working directory is outside it (component-git-delivery).
func donePrimaryCheckout(ctx context.Context) (string, error) {
	root, err := repositoryRoot(ctx)
	if err != nil {
		return "", fmt.Errorf("done must run inside the repository's primary checkout: %w", err)
	}
	primary, err := primaryWorktreeRoot(ctx, root)
	if err != nil {
		return "", err
	}
	if filepath.Clean(root) != filepath.Clean(primary) {
		return "", fmt.Errorf("done must run inside the repository's primary checkout")
	}
	return primary, nil
}

func removeTaskWorktree(ctx context.Context, branch string, state core.TaskState) (worktreeCleanupResult, error) {
	result := worktreeCleanupResult{Worktree: "skipped", Branch: "absent", Path: "-"}
	if state != core.TaskMerged && state != core.TaskClosed {
		return result, fmt.Errorf("task must be merged or closed before worktree cleanup (state %s)", state)
	}
	primary, err := donePrimaryCheckout(ctx)
	if err != nil {
		return result, err
	}
	return removeTaskWorktreeAtPrimary(ctx, primary, branch, state)
}

func removeTaskWorktreeAtPrimary(ctx context.Context, primary, branch string, state core.TaskState) (worktreeCleanupResult, error) {
	result := worktreeCleanupResult{Worktree: "skipped", Branch: "absent", Path: "-"}
	if state != core.TaskMerged && state != core.TaskClosed {
		return result, fmt.Errorf("task must be merged or closed before worktree cleanup (state %s)", state)
	}
	cleanup, err := localgit.CleanupTaskWorktree(ctx, primary, branch)
	return worktreeCleanupResult(cleanup), err
}

func repositoryRoot(ctx context.Context) (string, error) {
	return repositoryRootAt(ctx, "")
}

// repositoryRootAt resolves the repository containing dir; an empty dir means
// the process working directory.
func repositoryRootAt(ctx context.Context, dir string) (string, error) {
	root, err := gitOutput(ctx, strings.TrimSpace(dir), "rev-parse", "--show-toplevel")
	return strings.TrimSpace(root), err
}

func primaryWorktreeRoot(ctx context.Context, root string) (string, error) {
	commonDir, err := gitOutput(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Dir(strings.TrimSpace(commonDir))), nil
}

func canonicalWorktreePath(path string) (string, error) {
	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("resolve worktree path %s: %w", cleaned, err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(cleaned))
	if err != nil {
		return "", fmt.Errorf("resolve worktree parent %s: %w", filepath.Dir(cleaned), err)
	}
	return filepath.Join(parent, filepath.Base(cleaned)), nil
}

// implicitCheckoutDestination keeps the deterministic worktree name beneath
// one canonical container resolved from the configured worktree location
// (component-git-delivery). Default conveyor/task-<id>
// assignments keep <root>/<repo>-task-<task-id>; a custom assignment appends
// a sanitized branch component so a leftover previous-name tree is not reused.
func implicitCheckoutDestination(worktreeRoot, repo, taskID, branch string) (string, error) {
	if !safeImplicitCheckoutComponent(repo) {
		return "", fmt.Errorf("refusing implicit checkout destination: repository name %q is not one safe path component", repo)
	}
	if !safeImplicitCheckoutComponent(taskID) {
		return "", fmt.Errorf("refusing implicit checkout destination: task ID %q is not one safe path component", taskID)
	}
	if !filepath.IsAbs(worktreeRoot) {
		return "", fmt.Errorf("refusing implicit checkout destination: worktree root %q is not absolute", worktreeRoot)
	}
	name := implicitWorktreeName(repo, taskID, branch)
	if strings.TrimSpace(branch) != gitx.BranchName(taskID) && !safeImplicitCheckoutComponent(safeAssignmentPathComponent(branch)) {
		return "", fmt.Errorf("refusing implicit checkout destination: assignment %q is not one safe path component", branch)
	}
	container := filepath.Clean(worktreeRoot)
	canonicalContainer, err := canonicalPathThroughExistingParent(container)
	if err != nil {
		return "", fmt.Errorf("resolve worktree root %s: %w", container, err)
	}
	if canonicalContainer != container {
		return "", fmt.Errorf("refusing implicit checkout destination: worktree root %s resolves outside the canonical path", container)
	}
	destination := filepath.Join(container, name)
	canonicalDestination, err := canonicalPathThroughExistingParent(destination)
	if err != nil {
		return "", fmt.Errorf("resolve worktree path %s: %w", destination, err)
	}
	if canonicalDestination != filepath.Clean(destination) || filepath.Clean(filepath.Dir(canonicalDestination)) != container {
		return "", fmt.Errorf("refusing implicit checkout destination %s: resolved path is not inside canonical container %s", destination, container)
	}
	return canonicalDestination, nil
}

// implicitWorktreeName is <repo>-task-<task-id>, with a sanitized branch
// component appended after a custom assignment.
func implicitWorktreeName(repo, taskID, branch string) string {
	name := repo + "-task-" + taskID
	if strings.TrimSpace(branch) != gitx.BranchName(taskID) {
		name = name + "-" + safeAssignmentPathComponent(branch)
	}
	return name
}

func safeAssignmentPathComponent(branch string) string {
	if branch == "" {
		return ""
	}
	mapped := make([]byte, len(branch))
	for i := range len(branch) {

		character := branch[i]
		if (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '.' || character == '_' || character == '-' {
			mapped[i] = character
			continue
		}
		mapped[i] = '-'
	}

	return string(mapped)
}

func canonicalPathThroughExistingParent(path string) (string, error) {
	cleaned := filepath.Clean(path)
	missing := make([]string, 0, 2)
	candidate := cleaned
	for {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", err
		}
		missing = append(missing, filepath.Base(candidate))
		candidate = parent
	}
}

func safeImplicitCheckoutComponent(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for i := 0; i < len(value); i++ {
		character := value[i]
		if (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '.' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

// gitUsageExitCode is Git's exit status for a command line it does not accept,
// such as an unknown option.
const gitUsageExitCode = 129

// listRegisteredWorktrees reads the registered worktrees with NUL-separated
// fields, so a path keeps every character, also a newline. Git before 2.36
// refuses `-z` as a usage error. Only then is the listing read by line, and only
// after requireLineReadableWorktrees finds no path that a line would cut.
func listRegisteredWorktrees(ctx context.Context, root string) ([]registeredWorktree, error) {
	separator := "\x00"
	listing, exitCode, err := gitStdout(ctx, root, "worktree", "list", "--porcelain", "-z")
	if exitCode == gitUsageExitCode {
		if err := requireLineReadableWorktrees(ctx, root); err != nil {
			return nil, err
		}
		separator = "\n"
		listing, _, err = gitStdout(ctx, root, "worktree", "list", "--porcelain")
	}
	if err != nil {
		return nil, err
	}
	var entries []registeredWorktree
	var current *registeredWorktree
	for _, field := range strings.Split(listing, separator) {
		switch {
		case strings.HasPrefix(field, "worktree "):
			entries = append(entries, registeredWorktree{Path: filepath.Clean(strings.TrimPrefix(field, "worktree "))})
			current = &entries[len(entries)-1]
		case current != nil && strings.HasPrefix(field, "branch "):
			current.Branch = strings.TrimPrefix(field, "branch ")
		case current != nil && strings.HasPrefix(field, "locked"):
			current.Locked = true
		case current != nil && strings.HasPrefix(field, "prunable"):
			current.Prunable = true
		}
	}
	return entries, nil
}

// requireLineReadableWorktrees refuses when the path of the primary checkout or
// of a registered worktree contains a newline. The listing by line would cut
// that path, and checkout would take the worktree for a missing one (DEC-284).
// It reads each path from the gitdir file that Git keeps for the worktree. A
// missing worktrees folder means that no linked worktree exists. Every other
// failed read is an error, also a missing or empty gitdir file, because the
// path is then unknown and not absent.
func requireLineReadableWorktrees(ctx context.Context, root string) error {
	output, _, err := gitStdout(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	commonDir := strings.TrimSuffix(output, "\n")
	if strings.Contains(commonDir, "\n") {
		return lineBreakError("primary checkout", commonDir, "checkout")
	}
	registrations := filepath.Join(commonDir, "worktrees")
	entries, err := os.ReadDir(registrations)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read registered worktrees: %w", err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(registrations, entry.Name(), "gitdir"))
		if err != nil {
			return fmt.Errorf("read the path of a registered worktree: %w", err)
		}
		gitFile := strings.TrimSuffix(string(data), "\n")
		if gitFile == "" {
			return fmt.Errorf("read the path of a registered worktree: %s is empty", filepath.Join(registrations, entry.Name(), "gitdir"))
		}
		if strings.Contains(gitFile, "\n") {
			return lineBreakError("registered worktree", gitFile, "worktree")
		}
	}
	return nil
}

// lineBreakError names the folder that holds gitPath, its .git file or folder.
func lineBreakError(subject, gitPath, noun string) error {
	return fmt.Errorf("%s %s has a line break in its path, which this Git version cannot list safely; use Git 2.36 or later, or move that %s to a folder name without a line break", subject, printableName(strings.TrimSuffix(gitPath, "/.git")), noun)
}

func requireSafeWorktree(ctx context.Context, path string) (string, error) {
	branch, err := worktreeBranch(ctx, path)
	if err != nil {
		return "", err
	}
	status, err := gitOutput(ctx, path, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(status) != "" {
		return "", fmt.Errorf("worktree has uncommitted or untracked changes")
	}
	if operation, err := inProgressGitOperation(ctx, path); err != nil {
		return "", err
	} else if operation != "" {
		return "", fmt.Errorf("Git operation %s is in progress", operation)
	}
	return branch, nil
}

func inProgressGitOperation(ctx context.Context, path string) (string, error) {
	markers := []string{
		"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "BISECT_LOG",
		"rebase-merge", "rebase-apply", "sequencer",
	}
	for _, marker := range markers {
		markerPath, err := gitOutput(ctx, path, "rev-parse", "--git-path", marker)
		if err != nil {
			return "", err
		}
		resolved := strings.TrimSpace(markerPath)
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(path, resolved)
		}
		if _, err := os.Stat(resolved); err == nil {
			return marker, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect Git operation marker %s: %w", marker, err)
		}
	}
	return "", nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	out, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// gitStdout runs Git and returns only its standard output, so a diagnostic on
// standard error never mixes with parsed output. It also returns the exit code,
// which is -1 when Git did not run to an exit.
func gitStdout(ctx context.Context, dir string, args ...string) (string, int, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	var stdout, stderr strings.Builder
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		exitCode := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			exitCode = exit.ExitCode()
		}
		return "", exitCode, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), 0, nil
}

func gitRefExists(ctx context.Context, dir, ref string) bool {
	_, err := gitOutput(ctx, dir, "rev-parse", "--verify", "--quiet", ref)
	return err == nil
}

func gitIsAncestor(ctx context.Context, dir, older, newer string) bool {
	command := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", older, newer)
	command.Dir = dir
	return command.Run() == nil
}
