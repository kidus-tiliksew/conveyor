package dispatch

import (
	"context"
	"errors"
	"log"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// deleteMergedTaskBranch deletes the task branch on GitHub after a
// merge.confirmed commits, when the workspace opts in with
// delete_merged_task_branch. A repository base branch or any open or closed
// crate's branch is never deleted, and a crate lookup that fails deletes
// nothing. Every outcome is an event; none returns an error, so a failed
// deletion never rolls back or blocks the merge (req-crates AC-8.1, AC-8.2,
// AC-8.3; DEC-155(8); component-submission-merge "Merged branch deletion and
// crate exemption"). Merges observed outside Conveyor (merge.reconciled)
// never reach this routine.
func (d *Dispatcher) deleteMergedTaskBranch(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest) {
	cfg, err := d.currentConfig(ctx)
	if err != nil || cfg == nil || !cfg.DeleteMergedTaskBranch {
		return
	}
	payload := map[string]any{
		"repository": githubRepo, "pull_request": pr.Number,
		"branch": task.Branch, "merge_commit_sha": pr.MergeCommitSHA,
	}
	record := func(kind string) {
		if err := d.Store.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: kind, Payload: core.JSONPayload(payload)}); err != nil {
			log.Printf("[task %s] record %s: %v", task.ID, kind, err)
		}
	}
	for _, repo := range cfg.Repos {
		if repo.Base == task.Branch {
			payload["reason"] = "base_branch"
			record("merge.branch_delete_skipped")
			return
		}
	}
	crates, ok := d.Store.(store.CrateStore)
	if !ok {
		payload["reason"] = "crate_lookup_failed"
		payload["error"] = "the store cannot read crate branches"
		record("merge.branch_delete_skipped")
		return
	}
	isCrate, err := crates.IsCrateBranch(ctx, task.Branch)
	if err != nil {
		payload["reason"] = "crate_lookup_failed"
		payload["error"] = err.Error()
		record("merge.branch_delete_skipped")
		return
	}
	if isCrate {
		payload["reason"] = "crate_branch"
		record("merge.branch_delete_skipped")
		return
	}
	deleteErr := errors.New("branch deletion is unavailable")
	if d.DeleteBranch != nil {
		deleteErr = d.DeleteBranch(ctx, githubRepo, task.Branch)
		startupPRRunFrom(ctx).noteLimit(deleteErr)
	}
	if deleteErr != nil {
		payload["reason_code"] = "branch_delete_failed"
		payload["error"] = deleteErr.Error()
		payload["forge_error_category"] = github.ErrorCategory(github.CategorizeError(deleteErr))
		record("merge.branch_delete_failed")
		return
	}
	record("merge.branch_deleted")
}
