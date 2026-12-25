package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// lockCountingStore records the tasks whose side-effect lock was taken.
type lockCountingStore struct {
	store.Store
	mu    sync.Mutex
	locks map[string]int
}

func (s *lockCountingStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]int{}
	}
	s.locks[taskID]++
	s.mu.Unlock()
	return s.Store.WithTaskSideEffectLock(ctx, taskID, fn)
}

func (s *lockCountingStore) count(taskID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locks[taskID]
}

func mergeEventKinds(t *testing.T, st store.Store, ctx context.Context, taskID string) []string {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "merge.") {
			kinds = append(kinds, event.Kind)
		}
	}
	return kinds
}

// TestApplyPullRequestDeliveryReconcilesExternalMerge: a pull_request
// delivery reaches ReconcileObservedPullRequest for the task holding the
// branch under its side-effect lock. An unmerged delivery changes nothing; a
// merged one completes the approved task through merge.reconciled with no
// GitHub read or merge request; a delivery for another repository is ignored
// (component-submission-merge, Merge readiness from webhook deliveries;
// req-quiet-idle-runtime AC-3.1; req-delivery-and-forge AC-3.5).
func TestApplyPullRequestDeliveryReconcilesExternalMerge(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, task.ID, 41, "approved-head")
	locks := &lockCountingStore{Store: st}
	d.Store = locks
	forbidMergeCalls(t, d)
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		t.Fatal("a pull_request delivery read GitHub")
		return githubtrigger.PullRequest{}, nil
	}
	open := githubtrigger.PullRequest{Number: 41, State: "open", Mergeable: "UNKNOWN", HeadSHA: "approved-head", HeadRef: task.Branch}
	if err := d.ApplyPullRequestDelivery(ctx, "acme/app", open); err != nil {
		t.Fatal(err)
	}
	if current, _ := st.GetTask(ctx, task.ID); current.State != core.TaskApproved {
		t.Fatalf("unmerged delivery changed the task: %s", current.State)
	}
	if kinds := mergeEventKinds(t, st, ctx, task.ID); len(kinds) != 0 {
		t.Fatalf("unmerged delivery recorded %v", kinds)
	}
	if err := d.ApplyPullRequestDelivery(ctx, "acme/other", mergedPull(task, 41, "approved-head", "landed", "github-operator")); err != nil {
		t.Fatal(err)
	}
	if current, _ := st.GetTask(ctx, task.ID); current.State != core.TaskApproved {
		t.Fatalf("another repository's delivery changed the task: %s", current.State)
	}
	if err := d.ApplyPullRequestDelivery(ctx, "ACME/App", mergedPull(task, 41, "approved-head", "landed", "github-operator")); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged {
		t.Fatalf("merged delivery task=%+v err=%v", current, err)
	}
	if kinds := mergeEventKinds(t, st, ctx, task.ID); len(kinds) != 1 || kinds[0] != "merge.reconciled" {
		t.Fatalf("merge events=%v, want one merge.reconciled", kinds)
	}
	if locks.count(task.ID) < 2 {
		t.Fatalf("task side-effect lock taken %d times", locks.count(task.ID))
	}
}

// TestApplyChecksDeliveryAutoMergesGateOffApprovedTask: a completed check
// delivery for the approved head merges a gate-off approved task once
// (merge.requested, merge.confirmed) under its side-effect lock, reads no
// task of another branch or head, and a repeat changes nothing
// (req-review-gates-evidence AC-1.1; req-quiet-idle-runtime AC-3.1).
func TestApplyChecksDeliveryAutoMergesGateOffApprovedTask(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	other := core.Task{ID: "other-task", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/other-task", State: core.TaskApproved, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, other); err != nil {
		t.Fatal(err)
	}
	locks := &lockCountingStore{Store: st}
	d.Store = locks
	var mu sync.Mutex
	reads := map[string]int{}
	merged := false
	d.ViewPullRequest = func(_ context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		mu.Lock()
		defer mu.Unlock()
		reads[branch]++
		if merged {
			return githubtrigger.PullRequest{Number: 41, State: "closed", Merged: true, HeadSHA: "approved-head", BaseSHA: "base", MergeCommitSHA: "landed"}, nil
		}
		return githubtrigger.PullRequest{Number: 41, State: "open", Mergeable: "MERGEABLE", HeadSHA: "approved-head", BaseSHA: "base"}, nil
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error {
		mu.Lock()
		defer mu.Unlock()
		merges++
		merged = true
		return nil
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "unrelated-head", []string{"feature/elsewhere"}); err != nil {
		t.Fatal(err)
	}
	if len(reads) != 0 || merges != 0 {
		t.Fatalf("unrelated delivery reads=%v merges=%d", reads, merges)
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "approved-head", nil); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || merges != 1 {
		t.Fatalf("task=%+v merges=%d err=%v", current, merges, err)
	}
	if reads[other.Branch] != 0 {
		t.Fatalf("delivery read the other task's branch: %v", reads)
	}
	if kinds := mergeEventKinds(t, st, ctx, task.ID); strings.Join(kinds, ",") != "merge.requested,merge.confirmed" {
		t.Fatalf("merge events=%v", kinds)
	}
	if locks.count(task.ID) == 0 {
		t.Fatal("check delivery applied without the task side-effect lock")
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "approved-head", []string{task.Branch}); err != nil {
		t.Fatal(err)
	}
	if merges != 1 {
		t.Fatalf("repeated delivery merged again: %d", merges)
	}
}

// TestApplyChecksDeliveryLeavesGateOnTaskUnmerged: with the merge gate on, a
// check delivery reads a mergeable pull request once and never requests a
// merge.
func TestApplyChecksDeliveryLeavesGateOnTaskUnmerged(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	forbidMergeCalls(t, d)
	reads := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		reads++
		return githubtrigger.PullRequest{Number: 41, State: "open", Mergeable: "MERGEABLE", HeadSHA: "approved-head"}, nil
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "", []string{task.Branch}); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskApproved || reads != 1 {
		t.Fatalf("task=%+v reads=%d err=%v", current, reads, err)
	}
	if kinds := mergeEventKinds(t, st, ctx, task.ID); len(kinds) != 0 {
		t.Fatalf("gate-on delivery recorded %v", kinds)
	}
}

// TestBackgroundPairChecks: a check delivery for a gate-on approved task starts
// one conflict fix and requests no merge. It reads no task of another commit or
// branch, a repeat starts nothing, and a mergeable pull request still waits for
// the person.
func TestBackgroundPairChecks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sha      string
		branches []string
	}{
		{name: "commit", sha: backgroundPairHead},
		{name: "branch", branches: []string{"conveyor/checked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			task := f.seed(t, "checked", backgroundPairOn)
			other := f.seed(t, "other", backgroundPairOn, func(task *core.Task) { task.ApprovedHeadSHA, task.ReviewedHeadSHA = "other-head", "other-head" })
			f.answer(other.ID, "CONFLICTING", "other-head")
			untouched := f.record(t, other.ID)

			f.answer(task.ID, "MERGEABLE", backgroundPairHead)
			before := f.record(t, task.ID)
			if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", tc.sha, tc.branches); err != nil {
				t.Fatal(err)
			}
			requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
			f.requireUnchanged(t, before, task.ID)

			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", tc.sha, tc.branches); err != nil {
				t.Fatal(err)
			}
			requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps(task.ID)...)
			f.requireFix(t, task.ID, backgroundPairHead)

			before = f.record(t, task.ID)
			if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", tc.sha, tc.branches); err != nil {
				t.Fatal(err)
			}
			requireBackgroundPairSteps(t, f.take())
			f.requireUnchanged(t, before, task.ID)

			f.requireUnchanged(t, untouched, other.ID)
			if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", "other-head", nil); err != nil {
				t.Fatal(err)
			}
			requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps(other.ID)...)
			f.requireSpies(t)
		})
	}
}

// TestBackgroundPairAcrossReads: the sweep, a check delivery, a base push, and a
// person's read share one conflict episode. After a creation fails, each of them
// reads the same head pair and waits for the retry time, and one fix starts
// after it.
func TestBackgroundPairAcrossReads(t *testing.T) {
	f := newBackgroundPairFixture()
	startupPRProcessLog(t, &lines{})
	task := f.seed(t, "shared", backgroundPairOn)
	f.answer(task.ID, "CONFLICTING", backgroundPairHead)
	refuse := true
	f.createErr = func(string) error {
		if refuse {
			return errors.New("order creation unavailable")
		}
		return nil
	}
	f.sweep(t, 0)
	requireBackgroundPairSteps(t, f.take(), append(backgroundPairFixSteps(task.ID), "merge.conflict_dispatch_failed "+task.ID)...)
	refuse = false

	reads := append(backgroundPairTriggers(), backgroundPairTrigger{"person", func(f *backgroundPairFixture, tasks ...core.Task) error {
		_, err := f.d.ReadMergeReadiness(f.ctx, tasks[0])
		return err
	}})
	before := f.record(t, task.ID)
	for _, read := range reads {
		if err := read.run(f, task); err != nil {
			t.Fatalf("%s: %v", read.name, err)
		}
		requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
		f.requireUnchanged(t, before, task.ID)
	}

	f.advance(time.Minute)
	if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", backgroundPairHead, nil); err != nil {
		t.Fatal(err)
	}
	requireBackgroundPairSteps(t, f.take(), append(backgroundPairReadSteps(task.ID), "create "+task.ID)...)
	f.requireFix(t, task.ID, backgroundPairHead)
	before = f.record(t, task.ID)
	for _, read := range reads {
		if err := read.run(f, task); err != nil {
			t.Fatalf("%s repeated: %v", read.name, err)
		}
	}
	// The task left approved, so only the person's read still looks at it.
	requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
	f.requireUnchanged(t, before, task.ID)
	f.requireSpies(t)
}

// TestRetryableMergeErrorClassifies: deferrals the merge path already
// recorded are not retried; transient GitHub failures, unsettled
// mergeability, and store or configuration failures are
// (component-submission-merge, Merge readiness from webhook deliveries).
func TestRetryableMergeErrorClassifies(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"pending conflict fix", fmt.Errorf("%w: work order x is queued", ErrConflictFixPending), false},
		{"ineligible", ineligibleMerge(errors.New("pull request is closed without a merge")), false},
		{"missing pull request", fmt.Errorf("no pull request: %w", githubtrigger.ErrPullRequestNotFound), false},
		{"merge refused 405", fmt.Errorf("GitHub could not merge: %w", githubtrigger.StatusError(405, errors.New("required status check is expected"))), false},
		{"permission", githubtrigger.PermissionError(errors.New("App lacks access")), false},
		{"cancelled", context.Canceled, false},
		{"GitHub 502", fmt.Errorf("could not read the pull request: %w", githubtrigger.StatusError(502, errors.New("bad gateway"))), true},
		{"rate limited", &githubtrigger.Error{Category: githubtrigger.ForgeRateLimited, Err: errors.New("rate limit")}, true},
		{"unsettled mergeability", fmt.Errorf("pull request acme/app#1 %w", ErrMergeReadinessPending), true},
		{"store failure", errors.New("database unavailable"), true},
	}
	for _, tc := range cases {
		if got := retryableMergeError(tc.err); got != tc.want {
			t.Errorf("%s: retryable=%t, want %t", tc.name, got, tc.want)
		}
	}
}

// failOnceStore fails the first merge.requested append.
type failOnceStore struct {
	store.Store
	failed atomic.Bool
}

func (s *failOnceStore) AppendEvent(ctx context.Context, event core.Event) error {
	if event.Kind == "merge.requested" && s.failed.CompareAndSwap(false, true) {
		return errors.New("database unavailable")
	}
	return s.Store.AppendEvent(ctx, event)
}

// TestApplyChecksDeliveryReturnsRetryableFailures: a transient GitHub read
// failure on one matching task is returned after the other matching task
// merges; a store failure is returned and the next application merges; a
// 405 merge refusal records merge.failed and is not returned
// (req-quiet-idle-runtime AC-3.1).
func TestApplyChecksDeliveryReturnsRetryableFailures(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "shared-head"); err != nil {
		t.Fatal(err)
	}
	second := core.Task{ID: "second-task", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/second-task", State: core.TaskApproved, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := st.BindTaskApproval(ctx, second.ID, "shared-head"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	merged := map[string]bool{}
	failFirst := true
	d.ViewPullRequest = func(_ context.Context, _, branch string) (githubtrigger.PullRequest, error) {
		mu.Lock()
		defer mu.Unlock()
		if branch == task.Branch && failFirst {
			failFirst = false
			return githubtrigger.PullRequest{}, githubtrigger.StatusError(502, errors.New("bad gateway"))
		}
		number := 41
		if branch == second.Branch {
			number = 42
		}
		if merged[branch] {
			return githubtrigger.PullRequest{Number: number, State: "closed", Merged: true, HeadSHA: "shared-head", BaseSHA: "base", MergeCommitSHA: "landed"}, nil
		}
		return githubtrigger.PullRequest{Number: number, State: "open", Mergeable: "MERGEABLE", HeadSHA: "shared-head", BaseSHA: "base"}, nil
	}
	d.RequestMerge = func(_ context.Context, _ string, number int) error {
		mu.Lock()
		defer mu.Unlock()
		if number == 41 {
			merged[task.Branch] = true
		} else {
			merged[second.Branch] = true
		}
		return nil
	}
	err := d.ApplyChecksDelivery(ctx, "acme/app", "shared-head", nil)
	if err == nil || !retryableMergeError(err) || !strings.Contains(err.Error(), task.ID) {
		t.Fatalf("transient read failure returned %v", err)
	}
	if current, _ := st.GetTask(ctx, second.ID); current.State != core.TaskMerged {
		t.Fatalf("the remaining matching task was not applied: %s", current.State)
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "shared-head", nil); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if current, _ := st.GetTask(ctx, task.ID); current.State != core.TaskMerged {
		t.Fatalf("retry did not merge: %s", current.State)
	}

	ctx, st, task, d = approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	failing := &failOnceStore{Store: st}
	d.Store = failing
	mergedOnce := false
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		if mergedOnce {
			return githubtrigger.PullRequest{Number: 41, State: "closed", Merged: true, HeadSHA: "approved-head", BaseSHA: "base", MergeCommitSHA: "landed"}, nil
		}
		return githubtrigger.PullRequest{Number: 41, State: "open", Mergeable: "MERGEABLE", HeadSHA: "approved-head", BaseSHA: "base"}, nil
	}
	merges := 0
	d.RequestMerge = func(context.Context, string, int) error { merges++; mergedOnce = true; return nil }
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "approved-head", nil); err == nil || !retryableMergeError(err) || merges != 0 {
		t.Fatalf("store failure returned %v merges=%d", err, merges)
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "approved-head", nil); err != nil || merges != 1 {
		t.Fatalf("retry after a store failure: %v merges=%d", err, merges)
	}
	if current, _ := st.GetTask(ctx, task.ID); current.State != core.TaskMerged {
		t.Fatalf("store-failure retry state=%s", current.State)
	}

	ctx, st, task, d = approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 41, State: "open", Mergeable: "MERGEABLE", HeadSHA: "approved-head", BaseSHA: "base"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error {
		return githubtrigger.StatusError(405, errors.New("required status check is expected"))
	}
	if err := d.ApplyChecksDelivery(ctx, "acme/app", "approved-head", nil); err != nil {
		t.Fatalf("405 refusal returned %v", err)
	}
	if count, _ := st.CountEvents(ctx, task.ID, "merge.failed"); count != 1 {
		t.Fatalf("405 refusal merge.failed=%d", count)
	}
}

// webhookBoundaryMergeForge records every call of the pull request reader and
// of the two merge requests.
type webhookBoundaryMergeForge struct{ calls []string }

func (g *webhookBoundaryMergeForge) install(d *Dispatcher) {
	d.ViewPullRequest = func(_ context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		g.calls = append(g.calls, "view "+repo+" "+branch)
		return githubtrigger.PullRequest{}, nil
	}
	d.RequestMerge = func(_ context.Context, repo string, number int) error {
		g.calls = append(g.calls, fmt.Sprintf("merge %s#%d", repo, number))
		return nil
	}
	d.RequestMergeWithCredential = func(_ context.Context, repo string, number int, _ string) error {
		g.calls = append(g.calls, fmt.Sprintf("merge with credential %s#%d", repo, number))
		return nil
	}
}

// webhookBoundaryRecord is every task of the workspace with its events, and the
// events of the workspace itself, as text that no later write can change.
func webhookBoundaryRecord(t *testing.T, st store.Store, ctx context.Context) (record string, tasks []core.Task) {
	t.Helper()
	tasks, err := st.ListTasksFiltered(ctx, store.TaskFilter{})
	if err != nil {
		t.Fatal(err)
	}
	streams := map[string][]core.Event{}
	ids := []string{""}
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	for _, id := range ids {
		if streams[id], err = st.ListEvents(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	text, err := json.Marshal(map[string]any{"tasks": tasks, "events": streams})
	if err != nil {
		t.Fatal(err)
	}
	return string(text), tasks
}

// TestWebhookBoundaryScope: a delivery for a repository that the workspace does
// not configure changes no task, writes no event and calls no forge. The slugs
// differ only in their owner, and the configured one applies.
func TestWebhookBoundaryScope(t *testing.T) {
	t.Run("pull", func(t *testing.T) {
		for _, tc := range []struct {
			slug  string
			state core.TaskState
			kinds []string
		}{
			{"other/app", core.TaskApproved, nil},
			{"acme/app", core.TaskMerged, []string{"merge.reconciled"}},
		} {
			t.Run(tc.slug, func(t *testing.T) {
				ctx, st, task, d := approvedMergeFixture(t, "acme/app")
				if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
					t.Fatal(err)
				}
				openPullRequest(t, st, ctx, task.ID, 41, "approved-head")
				forge := &webhookBoundaryMergeForge{}
				forge.install(d)
				_, _ = d.ViewPullRequest(ctx, tc.slug, task.Branch)
				_ = d.RequestMerge(ctx, tc.slug, 41)
				_ = d.RequestMergeWithCredential(ctx, tc.slug, 41, "")
				if len(forge.calls) != 3 {
					t.Fatalf("the installed forge recorded %q, want its three calls", forge.calls)
				}
				forge.calls = nil
				before, _ := webhookBoundaryRecord(t, st, ctx)
				if err := d.ApplyPullRequestDelivery(ctx, tc.slug, mergedPull(task, 41, "approved-head", "landed", "octocat")); err != nil {
					t.Fatal(err)
				}
				after, tasks := webhookBoundaryRecord(t, st, ctx)
				kinds := mergeEventKinds(t, st, ctx, task.ID)
				if len(tasks) != 1 || tasks[0].State != tc.state || !slices.Equal(kinds, tc.kinds) || (after == before) != (tc.kinds == nil) {
					t.Fatalf("tasks=%d merge events=%v record unchanged=%t, want one %s task and %v", len(tasks), kinds, after == before, tc.state, tc.kinds)
				}
				if len(forge.calls) != 0 {
					t.Fatalf("forge calls=%q, want none", forge.calls)
				}
			})
		}
	})
	t.Run("issue", func(t *testing.T) {
		for _, tc := range []struct {
			slug                     string
			sources, requests, moved []string
		}{
			{"other/rocket", []string{"seeded"}, nil, nil},
			{"acme/rocket", []string{"github:acme/rocket#1", "seeded"}, []string{appAccessMint, appAccessList}, []string{"acme/rocket#1"}},
		} {
			t.Run(tc.slug, func(t *testing.T) {
				f := newIntakeAccess(t, config.Repo{Name: "alias-rocket", GitHub: "acme/rocket", Base: "main"})
				if err := f.st.CreateTask(f.ctx, core.Task{ID: "seeded-task", Workspace: "acme-space", Source: "seeded", Repo: "alias-rocket", BaseBranch: "main", Branch: "conveyor/seeded-task", State: core.TaskQueued, CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				before, _ := webhookBoundaryRecord(t, f.st, f.ctx)
				if err := f.d.IntakeReadyIssue(f.ctx, tc.slug, githubtrigger.Issue{Number: 1, Title: "Issue of rocket", Body: "Text", URL: "https://github.com/" + tc.slug + "/issues/1"}); err != nil {
					t.Fatal(err)
				}
				after, tasks := webhookBoundaryRecord(t, f.st, f.ctx)
				if sources := f.sources(t); !slices.Equal(sources, tc.sources) || (after == before) != (len(tc.sources) == 1) {
					t.Fatalf("task sources=%q record unchanged=%t, want %q", sources, after == before, tc.sources)
				}
				for _, task := range tasks {
					events, err := f.st.ListEvents(f.ctx, task.ID)
					if err != nil || len(events) == 0 {
						t.Fatalf("events of %s=%v err=%v, want its creation at least", task.Source, events, err)
					}
				}
				if requests := f.take(); !slices.Equal(requests, tc.requests) || !slices.Equal(f.moved, tc.moved) {
					t.Fatalf("requests=%q label moves=%q, want %q and %q", requests, f.moved, tc.requests, tc.moved)
				}
			})
		}
	})
}
