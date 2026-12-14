package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func crateApprovedFixture(t *testing.T, verifyStage bool, scope string) (context.Context, store.Store, core.Task, *Dispatcher) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{
		ID:            "crate-task-1",
		Workspace:     "test",
		Repo:          "app",
		BaseBranch:    "crate/phase5",
		Branch:        "conveyor/crate-task-1",
		State:         core.TaskApproved,
		SetupContract: config.PolicyContract{VerifyStage: verifyStage, RefreshReview: scope},
		CreatedAt:     time.Now(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.BindTaskApproval(ctx, task.ID, "head-x1"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace: "test",
		Repos:     []config.Repo{{Name: "app", GitHub: "acme/app"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			string(core.StageVerify): {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			string(core.StageReview): {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
	}
	d := New(st, cfg, nil)
	d.DisableMemoryQueueForTest()
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, st, current, d
}

func TestCrateCleanRebaseVerifyStageSetsRefreshReviewNone(t *testing.T) {
	ctx, st, task, d := crateApprovedFixture(t, true, config.RefreshReviewDelta)
	prev := isCleanBaseRebaseFunc
	isCleanBaseRebaseFunc = func(_ context.Context, repo, baseBranch, oldHead, newHead string) (bool, error) {
		if repo != "acme/app" || baseBranch != "crate/phase5" || oldHead != "head-x1" || newHead != "head-x2" {
			t.Fatalf("unexpected compare args: %q %q %q %q", repo, baseBranch, oldHead, newHead)
		}
		return true, nil
	}
	t.Cleanup(func() { isCleanBaseRebaseFunc = prev })

	if err := d.beginRefreshLocked(ctx, task, githubtrigger.PullRequest{Number: 12, HeadSHA: "head-x2", BaseSHA: "base-2"}, "head-changed", false); err != nil {
		t.Fatalf("beginRefreshLocked error = %v", err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !current.ApprovalStale || current.RefreshReviewScope != config.RefreshReviewNone || current.NextStage != core.StageVerify {
		t.Fatalf("task = stale:%v scope:%q next:%q, want stale:true scope:none next:verify", current.ApprovalStale, current.RefreshReviewScope, current.NextStage)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.Stage == core.StageReview {
			t.Fatalf("unexpected review work order created for clean crate rebase: %+v", o)
		}
	}
}

func TestCrateCleanRebaseWithoutVerifyStageSkipsRefreshEntirely(t *testing.T) {
	ctx, st, task, d := crateApprovedFixture(t, false, config.RefreshReviewDelta)
	prev := isCleanBaseRebaseFunc
	isCleanBaseRebaseFunc = func(context.Context, string, string, string, string) (bool, error) {
		return true, nil
	}
	t.Cleanup(func() { isCleanBaseRebaseFunc = prev })

	if err := d.beginRefreshLocked(ctx, task, githubtrigger.PullRequest{Number: 12, HeadSHA: "head-x2", BaseSHA: "base-2"}, "head-changed", false); err != nil {
		t.Fatalf("beginRefreshLocked error = %v", err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.ApprovalStale || current.ApprovedHeadSHA != "head-x2" || current.ReviewedHeadSHA != "head-x2" || current.State != core.TaskApproved {
		t.Fatalf("task = %+v, want approved at head-x2 without stale flag", current)
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 0 {
		t.Fatalf("expected 0 work orders, got %+v", orders)
	}
}

func TestCrateDirtyRebaseFailsClosedToDeltaReview(t *testing.T) {
	for name, fn := range map[string]func(context.Context, string, string, string, string) (bool, error){
		"code_diff_detected": func(context.Context, string, string, string, string) (bool, error) { return false, nil },
		"compare_api_error":  func(context.Context, string, string, string, string) (bool, error) { return false, errors.New("github 500") },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, task, d := crateApprovedFixture(t, false, config.RefreshReviewDelta)
			prev := isCleanBaseRebaseFunc
			isCleanBaseRebaseFunc = fn
			t.Cleanup(func() { isCleanBaseRebaseFunc = prev })

			if err := d.beginRefreshLocked(ctx, task, githubtrigger.PullRequest{Number: 12, HeadSHA: "head-x2", BaseSHA: "base-2"}, "head-changed", false); err != nil {
				t.Fatalf("beginRefreshLocked error = %v", err)
			}
			current, _ := st.GetTask(ctx, task.ID)
			orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
			if !current.ApprovalStale || current.RefreshReviewScope != config.RefreshReviewDelta || len(orders) != 1 || orders[0].Stage != core.StageReview {
				t.Fatalf("task=%+v orders=%+v, want stale delta review", current, orders)
			}
		})
	}
}

func TestCrateBehindPRRequestsGitHubUpdateBranch(t *testing.T) {
	ctx, st, task, d := crateApprovedFixture(t, false, config.RefreshReviewDelta)
	d.ReadCommitChecks = NoChecksReportedForTest
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{
			Number:         12,
			URL:            "https://github.com/acme/app/pull/12",
			State:          "open",
			Mergeable:      "MERGEABLE",
			MergeableState: "behind",
			HeadSHA:        "head-x1",
			BaseSHA:        "base-1",
		}, nil
	}
	mergeCalled := false
	d.RequestMerge = func(context.Context, string, int) error {
		mergeCalled = true
		return nil
	}
	var updatedRepo, updatedHead string
	var updatedNumber int
	prevUpdate := updatePullRequestBranchFunc
	updatePullRequestBranchFunc = func(_ context.Context, repo string, number int, expectedHead string) (string, error) {
		updatedRepo, updatedNumber, updatedHead = repo, number, expectedHead
		return "Updating pull request branch.", nil
	}
	t.Cleanup(func() { updatePullRequestBranchFunc = prevUpdate })

	err := d.MergeApprovedTaskAutomatically(ctx, task)
	if !errors.Is(err, ErrMergeReadinessPending) {
		t.Fatalf("err = %v, want ErrMergeReadinessPending", err)
	}
	if mergeCalled {
		t.Fatal("RequestMerge should not be called when PR is behind and update-branch was requested")
	}
	if updatedRepo != "acme/app" || updatedNumber != 12 || updatedHead != "head-x1" {
		t.Fatalf("updatePullRequestBranch called with (%q, %d, %q)", updatedRepo, updatedNumber, updatedHead)
	}
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	if len(orders) != 0 {
		t.Fatalf("expected no conflict-fix implement order for BEHIND crate PR, got %+v", orders)
	}
}
