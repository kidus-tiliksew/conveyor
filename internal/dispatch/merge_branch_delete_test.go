package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// branchDeleteStore keeps the merge identity grants and exposes the crate
// store, with an optional crate lookup failure.
type branchDeleteStore struct {
	mergeIdentityStore
	store.CrateStore
	crateErr error
}

func (s branchDeleteStore) IsCrateBranch(ctx context.Context, branch string) (bool, error) {
	if s.crateErr != nil {
		return false, s.crateErr
	}
	return s.CrateStore.IsCrateBranch(ctx, branch)
}

// mergeBranchPaths are the two Conveyor merges that record merge.confirmed:
// the automatic merge of an approved task and the operator's act at the
// merge_approval gate. Each creates the task on its branch and merges it.
var mergeBranchPaths = map[string]func(t *testing.T, ctx context.Context, st store.Store, d *Dispatcher, id, branch string) (core.Task, error){
	"automatic": func(t *testing.T, ctx context.Context, st store.Store, d *Dispatcher, id, branch string) (core.Task, error) {
		task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: branch, State: core.TaskApproved, ReviewedHeadSHA: gateHead, ApprovedHeadSHA: gateHead, CreatedAt: time.Now()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		openPullRequest(t, st, ctx, id, 7, gateHead)
		return task, d.MergeApprovedTaskAutomatically(ctx, task)
	},
	"gate": func(t *testing.T, ctx context.Context, st store.Store, d *Dispatcher, id, branch string) (core.Task, error) {
		task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: branch, State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: gateHead, MergeApproval: true, CreatedAt: time.Now().UTC()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		gated, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
		if err != nil {
			t.Fatal(err)
		}
		openPullRequest(t, st, ctx, id, 7, gateHead)
		return d.MergeAtGate(ctx, gated.Task, gateOperator)
	},
}

// With delete_merged_task_branch on, both merge paths delete an ordinary
// task branch, never a repository base branch or an open or closed crate's
// branch, skip on a crate lookup failure, and keep the merge when the
// deletion fails. With it off they ask GitHub nothing (req-crates AC-8.1,
// AC-8.2, AC-8.3; DEC-155(8)).
func TestMergeDeletesTaskBranchOnlyWhenAllowed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		off       bool
		branch    string
		crateErr  error
		deleteErr error
		kind      string // empty: no merge.branch_* event
		reason    string
		category  githubtrigger.ForgeErrorCategory
	}{
		{name: "setting off", off: true, branch: "conveyor/off"},
		{name: "ordinary branch", branch: "conveyor/ordinary", kind: "merge.branch_deleted"},
		{name: "own base branch", branch: "main", kind: "merge.branch_delete_skipped", reason: "base_branch"},
		{name: "other repository base branch", branch: "release/2026", kind: "merge.branch_delete_skipped", reason: "base_branch"},
		{name: "open crate branch", branch: "crate/open", kind: "merge.branch_delete_skipped", reason: "crate_branch"},
		{name: "closed crate branch", branch: "crate/closed", kind: "merge.branch_delete_skipped", reason: "crate_branch"},
		{name: "crate lookup failure", branch: "conveyor/lookup", crateErr: errors.New("crate read unavailable"), kind: "merge.branch_delete_skipped", reason: "crate_lookup_failed"},
		{name: "delete failure", branch: "conveyor/refused", deleteErr: githubtrigger.StatusError(http.StatusInternalServerError, errors.New("GitHub REST status 500: Server Error")), kind: "merge.branch_delete_failed", category: githubtrigger.ForgeStatus},
	} {
		var shapes []string
		for _, pathName := range []string{"automatic", "gate"} {
			t.Run(tc.name+"/"+pathName, func(t *testing.T) {
				ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
				memory := store.NewMemory()
				crates := memory.(store.CrateStore)
				st := branchDeleteStore{mergeIdentityStore: mergeIdentityStore{memory}, CrateStore: crates, crateErr: tc.crateErr}
				for _, crate := range []struct {
					branch string
					closed bool
				}{{"crate/open", false}, {"crate/closed", true}} {
					branch := crate.branch
					created, err := crates.CreateCrate(ctx, store.CrateInput{Name: branch, Branch: &branch})
					if err != nil {
						t.Fatal(err)
					}
					if crate.closed {
						closed := store.CrateClosed
						if _, err := crates.UpdateCrate(ctx, created.ID, store.CratePatch{State: &closed}); err != nil {
							t.Fatal(err)
						}
					}
				}
				d := newForgeDispatcher(st)
				d.Cfg = &config.Config{Workspace: "test", DeleteMergedTaskBranch: !tc.off, Repos: []config.Repo{
					{Name: "app", GitHub: "acme/app", Base: "main"},
					{Name: "other", GitHub: "acme/other", Base: "release/2026"},
				}}
				forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: gateHead, HeadRef: tc.branch, URL: "https://github.test/acme/app/pull/7"}}
				d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
				var deletes []string
				d.DeleteBranch = func(_ context.Context, repo, branch string) error {
					deletes = append(deletes, repo+" "+branch)
					return tc.deleteErr
				}

				task, err := mergeBranchPaths[pathName](t, ctx, st, d, "delete-branch", tc.branch)
				if err != nil {
					t.Fatalf("merge err=%v, want success", err)
				}
				if current, err := st.GetTask(ctx, task.ID); err != nil || current.State != core.TaskMerged {
					t.Fatalf("task state=%s err=%v, want merged", current.State, err)
				}
				kinds := eventKinds(t, st, ctx, task.ID)
				if countKind(kinds, "merge.confirmed") != 1 {
					t.Fatalf("events=%v, want one merge.confirmed", kinds)
				}
				wantDeletes := []string(nil)
				if tc.kind == "merge.branch_deleted" || tc.kind == "merge.branch_delete_failed" {
					wantDeletes = []string{"acme/app " + tc.branch}
				}
				if !slices.Equal(deletes, wantDeletes) {
					t.Fatalf("delete calls=%v, want %v", deletes, wantDeletes)
				}
				var branchEvents []string
				for _, kind := range kinds {
					if kind == "merge.branch_deleted" || kind == "merge.branch_delete_skipped" || kind == "merge.branch_delete_failed" {
						branchEvents = append(branchEvents, kind)
					}
				}
				if tc.kind == "" {
					if len(branchEvents) != 0 {
						t.Fatalf("branch events=%v, want none", branchEvents)
					}
					return
				}
				if !slices.Equal(branchEvents, []string{tc.kind}) || kinds[len(kinds)-1] != tc.kind {
					t.Fatalf("events=%v, want one %s after the merge", kinds, tc.kind)
				}
				payload := lastPayload(t, st, ctx, task.ID, tc.kind)
				if payload["repository"] != "acme/app" || payload["pull_request"] != float64(7) || payload["branch"] != tc.branch || payload["merge_commit_sha"] != "landed" {
					t.Fatalf("%s payload=%v", tc.kind, payload)
				}
				if tc.reason != "" && payload["reason"] != tc.reason {
					t.Fatalf("reason=%v, want %s", payload["reason"], tc.reason)
				}
				if tc.category != "" && (payload["forge_error_category"] != string(tc.category) || payload["reason_code"] != "branch_delete_failed") {
					t.Fatalf("failure payload=%v, want category %s", payload, tc.category)
				}
				keys := make([]string, 0, len(payload))
				for key := range payload {
					keys = append(keys, key)
				}
				slices.Sort(keys)
				shape, _ := json.Marshal(keys)
				shapes = append(shapes, string(shape))
			})
		}
		if len(shapes) == 2 && shapes[0] != shapes[1] {
			t.Errorf("%s: payload keys differ between paths: automatic %s, gate %s", tc.name, shapes[0], shapes[1])
		}
	}
}
