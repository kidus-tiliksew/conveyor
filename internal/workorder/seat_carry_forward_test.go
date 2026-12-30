package workorder

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func newCarryForwardFixture(t *testing.T, failFast, distinctModels bool) *deltaFixture {
	return newCarryForwardFixtureWithPolicy(t, failFast, distinctModels, store.ReviewScopeDelta)
}

func newCarryForwardFixtureWithPolicy(t *testing.T, failFast, distinctModels bool, laterRoundReview string) *deltaFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	memory := store.NewVolatileBackend()
	f := &deltaFixture{ctx: ctx, head: deltaJudged, base: deltaBase, ancestry: githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1}}
	f.st = failingSubmissionStore{Store: memory, fail: &f.failNext}
	reviewCfg := config.ReviewPanel{
		Seats:          []config.ReviewSeat{{}, {}},
		FailFast:       failFast,
		DistinctModels: distinctModels,
	}
	f.task = core.Task{
		ID: "carry-task", Workspace: "demo", Repo: "app", Title: "Carry", Branch: "conveyor/carry-task", BaseBranch: "main", PolicyVersion: 1,
		State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(),
		SetupContract: config.PolicyContract{MaxBounces: 5, Review: reviewCfg, StageTimeouts: config.PolicyStageTimeouts{Review: "1h"}, LaterRoundReview: laterRoundReview},
	}
	if err := memory.CreateTask(ctx, f.task); err != nil {
		t.Fatal(err)
	}
	f.cfg = &config.Config{
		Workspace: "demo", MaxBounces: 5, WorkOrderQueueTimeout: time.Hour,
		Repos:  []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}},
		Review: reviewCfg,
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
		}},
	}
	f.dispatcher = dispatch.New(memory, f.cfg, nil)
	f.dispatcher.DisableMemoryQueueForTest()
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	f.service = &Service{
		Store: f.st, Dispatcher: f.dispatcher, Pack: bundle,
		ConfigProvider: func(context.Context) (*config.Config, error) { return f.cfg, nil },
		SubmissionPR: func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
			pr := githubtrigger.SubmissionPullRequest{Number: 9, URL: "https://github.com/acme/app/pull/9"}
			pr.Head.Ref, pr.Head.SHA, pr.Base.Ref, pr.Base.SHA = branch, f.head, "main", f.base
			return pr, nil
		},
		ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
			return githubtrigger.ReviewTarget{Number: 9, BaseSHA: f.base, HeadSHA: f.head}, nil
		},
		SubmissionChangedPaths: func(_ context.Context, _ *config.Config, task core.Task) ([]string, error) {
			return []string{"internal/a.go"}, nil
		},
		ReviewPRDescription: func(context.Context, string, string) (string, error) { return "", nil },
		SubmissionAncestry: func(_ context.Context, _, _, _ string) (githubtrigger.CompareAncestryResult, error) {
			return f.ancestry, f.ancestryErr
		},
	}
	prepareSubmissionTest(f.service)
	job := core.Job{ID: f.task.ID + "-implement-1", TaskID: f.task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err = memory.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(memory).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: f.task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	f.claim(t, job.ID)
	return f
}

func claimCarryReview(t *testing.T, f *deltaFixture, order core.WorkOrder, claimant, model, session string) core.WorkOrder {
	t.Helper()
	claimed, err := f.service.Claim(f.ctx, order.ID, core.WorkOrderClaim{
		SessionID:   session,
		ClientToken: session + "-token",
		ClaimantID:  core.TaskRunClaimantID(claimant),
		OwnerUserID: claimant,
		Agent:       "codex",
		Model:       model,
		Lease:       time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

func claimLatestImplement(t *testing.T, f *deltaFixture) {
	t.Helper()
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].Stage == core.StageImplement && orders[i].State == core.WorkOrderQueued {
			f.claim(t, orders[i].ID)
			return
		}
	}
	t.Fatalf("no queued implement order found")
}

func TestSeatCarryForwardFocusedFastForwardAndSuccessiveDelta(t *testing.T) {
	f := newCarryForwardFixture(t, false, true)
	h1 := strings.Repeat("1", 40)
	h2 := strings.Repeat("2", 40)
	h3 := strings.Repeat("3", 40)

	// Round 1 at H1: Seat 1 approves (covering internal/a.go), Seat 2 requests changes on internal/a.go:10.
	f.head = h1
	f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
		return "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1 +1 @@\n-old\n+new\n", nil
	}
	f.dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/a.go"}, nil
	}
	f.mustSubmit(t)
	r1 := f.round(t, 1)
	if len(r1) != 2 {
		t.Fatalf("expected 2 orders in round 1, got %d", len(r1))
	}

	c1 := claimCarryReview(t, f, r1[0], "rev-1", "model-a", "sess-1")
	if _, err := f.service.SubmitVerdict(f.ctx, c1.ID, c1.SessionID, pipeline.Review{
		Verdict: "approve", ReasonCode: "approved", Summary: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	c2 := claimCarryReview(t, f, r1[1], "rev-2", "model-b", "sess-2")
	if _, err := f.service.SubmitVerdict(f.ctx, c2.ID, c2.SessionID, pipeline.Review{
		Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix a.go", Feedback: "fix a.go",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "internal/a.go:10", Problem: "bug", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Advance to implement, submit H2 touching only internal/a.go (fast-forward).
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	claimLatestImplement(t, f)
	f.head = h2
	f.ancestry = githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1, BehindBy: 0}
	f.mustSubmit(t)

	// Round 2 should carry Seat 1 and open only Seat 2.
	r2 := f.round(t, 2)
	if len(r2) != 1 || r2[0].ReviewSeat != 2 {
		t.Fatalf("expected only seat 2 opened in round 2, got %+v", r2)
	}
	roundSeats, err := f.st.ListReviewRoundSeats(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(roundSeats) != 2 || len(roundSeats[1].CarriedSeats) != 1 || roundSeats[1].CarriedSeats[0].SeatIndex != 1 || roundSeats[1].CarriedSeats[0].ApprovedHeadSHA != h1 {
		t.Fatalf("expected seat 1 carried at %s in round 2, got %+v", h1, roundSeats)
	}

	// Claim Seat 2 in round 2 and submit changes_requested on internal/b.go:5.
	c2r2 := claimCarryReview(t, f, r2[0], "rev-2", "model-b", "sess-2b")
	if _, err := f.service.SubmitVerdict(f.ctx, c2r2.ID, c2r2.SessionID, pipeline.Review{
		Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix b.go", Feedback: "fix b.go",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "internal/b.go:5", Problem: "bug b", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Advance to implement, submit H3 where H1..H3 touches internal/a.go + internal/b.go (out-of-scope for open internal/b.go -> Seat 1 opens delta H1..H3!).
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	claimLatestImplement(t, f)
	f.head = h3
	f.service.ReviewDiffBetween = func(_ context.Context, _, baseline, head string) (string, error) {
		if baseline == h1 && head == h3 {
			return "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1 +1 @@\n-old\n+new\n" +
				"diff --git a/internal/b.go b/internal/b.go\n--- a/internal/b.go\n+++ b/internal/b.go\n@@ -1 +1 @@\n-old\n+new\n", nil
		}
		return "diff --git a/internal/b.go b/internal/b.go\n--- a/internal/b.go\n+++ b/internal/b.go\n@@ -1 +1 @@\n-old\n+new\n", nil
	}
	f.mustSubmit(t)

	r3 := f.round(t, 3)
	if len(r3) != 2 {
		t.Fatalf("expected both seats opened in round 3 (seat 1 delta H1..H3), got %d", len(r3))
	}
	if r3[0].ReviewSeat != 1 || r3[0].ReviewScope != store.ReviewScopeDelta || r3[0].BaselineSHA != h1 || r3[0].HeadSHA != h3 {
		t.Fatalf("expected seat 1 delta %s..%s, got %+v", h1, h3, r3[0])
	}

	// Distinct models enforcement on opened seats in round 3.
	c1r3 := claimCarryReview(t, f, r3[0], "rev-1", "model-a", "sess-3a")
	if _, err := f.service.Claim(f.ctx, r3[1].ID, core.WorkOrderClaim{
		SessionID: "sess-3b", ClientToken: "tok-3b", ClaimantID: core.TaskRunClaimantID("rev-2"), OwnerUserID: "rev-2", Agent: "codex", Model: "model-a", Lease: time.Hour,
	}); err == nil {
		t.Fatal("expected distinct_models to refuse same model on opened seat 2")
	}
	c2r3 := claimCarryReview(t, f, r3[1], "rev-2", "model-b", "sess-3b2")

	// Approve both in round 3 -> task becomes approved at H3, and seat 1 covered_paths unions internal/a.go + internal/b.go.
	f.dispatcher.ReviewComparisonChangedPaths = func(_ context.Context, _ *config.Config, _ core.Task, _, _ string) ([]string, error) {
		return []string{"internal/b.go"}, nil
	}
	if _, err := f.service.SubmitVerdict(f.ctx, c1r3.ID, c1r3.SessionID, pipeline.Review{
		Verdict: "approve", ReasonCode: "approved", Summary: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.SubmitVerdict(f.ctx, c2r3.ID, c2r3.SessionID, pipeline.Review{
		Verdict: "approve", ReasonCode: "approved", Summary: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != core.TaskApproved || task.ApprovedHeadSHA != h3 {
		t.Fatalf("expected approved at %s, got state=%s head=%s", h3, task.State, task.ApprovedHeadSHA)
	}
	cov, err := f.st.ListSeatApprovalCoverage(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cov) != 2 || cov[0].ApprovedHeadSHA != h3 || len(cov[0].CoveredPaths) != 2 {
		t.Fatalf("expected seat 1 unioned coverage at %s with 2 paths, got %+v", h3, cov)
	}
}

func TestSeatCarryForwardRebaseClearsAndFailFastReopensUncovered(t *testing.T) {
	f := newCarryForwardFixture(t, true, false)
	h1 := strings.Repeat("1", 40)
	h2 := strings.Repeat("2", 40)
	f.head = h1
	f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
		return "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1 +1 @@\n-old\n+new\n", nil
	}
	f.mustSubmit(t)
	r1 := f.round(t, 1)
	// Seat 1 requests changes under fail_fast -> Seat 2 is cancelled without coverage.
	c1 := claimCarryReview(t, f, r1[0], "rev-1", "model-a", "sess-1")
	if _, err := f.service.SubmitVerdict(f.ctx, c1.ID, c1.SessionID, pipeline.Review{
		Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix", Feedback: "fix",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "internal/a.go:1", Problem: "bug", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Rebase submission (BehindBy > 0) -> opens both seats in round 2.
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	claimLatestImplement(t, f)
	f.head = h2
	f.ancestry = githubtrigger.CompareAncestryResult{Status: "diverged", AheadBy: 1, BehindBy: 2}
	f.mustSubmit(t)
	r2 := f.round(t, 2)
	if len(r2) != 2 {
		t.Fatalf("expected all 2 seats reopened after fail_fast/rebase, got %d", len(r2))
	}
}

type allSeatsCoveredStore struct {
	store.Store
	extra []core.SeatApprovalCoverage
}

func (s allSeatsCoveredStore) ListSeatApprovalCoverage(ctx context.Context, taskID string) ([]core.SeatApprovalCoverage, error) {
	got, err := s.Store.ListSeatApprovalCoverage(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return append(got, s.extra...), nil
}

func TestSeatCarryForwardZeroOrderFallbackFullPolicy(t *testing.T) {
	f := newCarryForwardFixtureWithPolicy(t, false, false, store.ReviewScopeFull)
	h1 := strings.Repeat("1", 40)
	h2 := strings.Repeat("2", 40)
	f.head = h1
	f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
		return "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1 +1 @@\n-old\n+new\n", nil
	}
	f.dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/a.go"}, nil
	}
	f.mustSubmit(t)
	r1 := f.round(t, 1)
	if len(r1) != 2 {
		t.Fatalf("expected 2 orders in round 1, got %d", len(r1))
	}
	// Seat 1 approves (records coverage at h1); Seat 2 requests changes on internal/a.go:10 (records open P1 finding).
	c1 := claimCarryReview(t, f, r1[0], "rev-1", "model-a", "sess-1")
	if _, err := f.service.SubmitVerdict(f.ctx, c1.ID, c1.SessionID, pipeline.Review{
		Verdict: "approve", ReasonCode: "approved", Summary: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	c2 := claimCarryReview(t, f, r1[1], "rev-2", "model-b", "sess-2")
	if _, err := f.service.SubmitVerdict(f.ctx, c2.ID, c2.SessionID, pipeline.Review{
		Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix a.go", Feedback: "fix a.go",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "internal/a.go:10", Problem: "bug", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}
	// Expose coverage for Seat 2 at h1 as well so all seats would be carried on H2.
	wrapped := allSeatsCoveredStore{
		Store: f.st,
		extra: []core.SeatApprovalCoverage{{TaskID: f.task.ID, SeatIndex: 2, ApprovedHeadSHA: h1, ReviewRound: 1, CoveredPaths: []string{"internal/a.go"}}},
	}
	f.service.Store = wrapped
	f.dispatcher.Store = wrapped
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	claimLatestImplement(t, f)
	f.head = h2
	f.ancestry = githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1, BehindBy: 0}
	f.mustSubmit(t)

	// Zero-order fallback with later_round_review=full must open full-round orders, not delta targets.
	r2 := f.round(t, 2)
	if len(r2) != 2 {
		t.Fatalf("expected 2 orders in round 2, got %d", len(r2))
	}
	for _, o := range r2 {
		if o.ReviewScope == store.ReviewScopeDelta || o.BaselineSHA != f.base || o.HeadSHA != h2 {
			t.Fatalf("expected full-round order with baseline=%s head=%s, got %+v", f.base, h2, o)
		}
	}
}

func TestSeatCarryForwardExactPathMatching(t *testing.T) {
	run := func(t *testing.T, changedPath string, wantCarried bool) {
		t.Helper()
		f := newCarryForwardFixture(t, false, false)
		h1 := strings.Repeat("1", 40)
		h2 := strings.Repeat("2", 40)
		f.head = h1
		f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
			return "diff --git a/" + changedPath + " b/" + changedPath + "\n--- a/" + changedPath + "\n+++ b/" + changedPath + "\n@@ -1 +1 @@\n-old\n+new\n", nil
		}
		f.dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{changedPath}, nil
		}
		f.mustSubmit(t)
		r1 := f.round(t, 1)
		c1 := claimCarryReview(t, f, r1[0], "rev-1", "model-a", "sess-1")
		if _, err := f.service.SubmitVerdict(f.ctx, c1.ID, c1.SessionID, pipeline.Review{
			Verdict: "approve", ReasonCode: "approved", Summary: "ok",
		}); err != nil {
			t.Fatal(err)
		}
		c2 := claimCarryReview(t, f, r1[1], "rev-2", "model-b", "sess-2")
		if _, err := f.service.SubmitVerdict(f.ctx, c2.ID, c2.SessionID, pipeline.Review{
			Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix a.go", Feedback: "fix a.go",
			Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "internal/a.go:10", Problem: "bug", RequestedFix: "fix"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
			t.Fatal(err)
		}
		claimLatestImplement(t, f)
		f.head = h2
		f.ancestry = githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1, BehindBy: 0}
		f.mustSubmit(t)

		r2 := f.round(t, 2)
		if wantCarried {
			if len(r2) != 1 || r2[0].ReviewSeat != 2 {
				t.Fatalf("expected seat 1 carried and only seat 2 opened, got %+v", r2)
			}
		} else {
			if len(r2) != 2 {
				t.Fatalf("expected suffix collision %q not to carry seat 1, got %+v", changedPath, r2)
			}
		}
	}

	t.Run("ExactPathCarries", func(t *testing.T) { run(t, "internal/a.go", true) })
	t.Run("SuffixCollisionDoesNotCarry", func(t *testing.T) { run(t, "vendor/internal/a.go", false) })
}

func TestRetryReviewRoundVerifyStageKeepsRoundComparison(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "operator", Role: core.ActorUser}), "demo")
	st := store.NewMemory()
	h1 := strings.Repeat("1", 40)
	h2 := strings.Repeat("2", 40)
	task := core.Task{
		ID: "retry-verify-cf", Workspace: "demo", Repo: "app", Branch: "conveyor/task-retry-verify-cf", BaseBranch: "main",
		State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: h2, CreatedAt: time.Now().UTC(),
		SetupContract: config.PolicyContract{VerifyStage: true, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}, {}}}},
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for seat := 1; seat <= 2; seat++ {
		id := task.ID + "-review-1-seat-" + string(rune('0'+seat))
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
			ID: id, TaskID: task.ID, JobID: id, Stage: core.StageReview, State: core.WorkOrderQueued,
			ExecutionDeadline: time.Now().Add(-time.Minute), ReviewRound: 1, ReviewSeat: seat,
			BaselineSHA: "base", HeadSHA: h2, ReviewScope: store.ReviewScopeFull,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AppendEvent(ctx, core.Event{
		TaskID: task.ID,
		Kind:   store.SubmissionComparisonEventKind,
		Payload: core.JSONPayload(map[string]any{
			"number":              7,
			"base_sha":            "base",
			"head_sha":            h2,
			"review_baseline_sha": "base",
			"review_scope":        store.ReviewScopeFull,
			"carry_forward_plan": store.SubmissionCarryForwardPlan{
				HeadSHA: h2,
				DeltaTargets: []store.SubmissionCarryForwardDeltaTarget{
					{SeatIndex: 2, BaselineSHA: h1, HeadSHA: h2},
				},
			},
		}),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace: "demo", WorkOrderQueueTimeout: time.Hour,
		Repos:   []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, TimeoutText: "45m"}}},
		Review:  config.ReviewPanel{Seats: []config.ReviewSeat{{}, {}}},
	}
	service := &Service{
		Store:          st,
		ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
			return githubtrigger.ReviewTarget{Number: 7, HeadSHA: h2}, nil
		},
	}
	res, err := service.RetryReviewRound(ctx, task.ID, "retry-verify", "seat timed out")
	if err != nil {
		t.Fatalf("RetryReviewRound failed: %v", err)
	}
	if len(res.WorkOrders) != 2 {
		t.Fatalf("expected 2 retried orders, got %d", len(res.WorkOrders))
	}
	for _, o := range res.WorkOrders {
		if o.ReviewScope == store.ReviewScopeDelta || o.BaselineSHA != "base" || o.HeadSHA != h2 {
			t.Fatalf("retried verify-stage order=%+v, want round-wide baseline=base head=%s", o, h2)
		}
	}
}

func assertCarryForwardDoesNotMatchChangedFile(t *testing.T, changedFile, findingLoc string) {
	t.Helper()
	diffText := "diff --git a/" + changedFile + " b/" + changedFile + "\n--- a/" + changedFile + "\n+++ b/" + changedFile + "\n@@ -1 +1 @@\n-old\n+new\n"
	assertCarryForwardDoesNotMatchDiff(t, changedFile, diffText, findingLoc)
}

func assertCarryForwardDoesNotMatchDiff(t *testing.T, label, diffText, findingLoc string) {
	t.Helper()
	f := newCarryForwardFixture(t, false, false)
	h1 := strings.Repeat("1", 40)
	h2 := strings.Repeat("2", 40)

	f.head = h1
	f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
		return "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1 +1 @@\n-old\n+new\n", nil
	}
	f.dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/a.go"}, nil
	}
	f.mustSubmit(t)

	r1 := f.round(t, 1)
	if len(r1) != 2 {
		t.Fatalf("expected 2 orders in round 1, got %d", len(r1))
	}
	c1 := claimCarryReview(t, f, r1[0], "rev-1", "model-a", "sess-1")
	if _, err := f.service.SubmitVerdict(f.ctx, c1.ID, c1.SessionID, pipeline.Review{
		Verdict: "approve", ReasonCode: "approved", Summary: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	c2 := claimCarryReview(t, f, r1[1], "rev-2", "model-b", "sess-2")
	if _, err := f.service.SubmitVerdict(f.ctx, c2.ID, c2.SessionID, pipeline.Review{
		Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix", Feedback: "fix",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: findingLoc, Problem: "bug", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	claimLatestImplement(t, f)
	f.head = h2
	f.ancestry = githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1, BehindBy: 0}
	f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
		return diffText, nil
	}
	f.mustSubmit(t)

	r2 := f.round(t, 2)
	if len(r2) != 2 {
		t.Fatalf("expected both seats opened in round 2 when %q changed (must not falsely match %q), got %d", label, findingLoc, len(r2))
	}
	if r2[0].ReviewSeat != 1 || r2[0].ReviewScope != store.ReviewScopeDelta || r2[0].BaselineSHA != h1 || r2[0].HeadSHA != h2 {
		t.Fatalf("expected seat 1 delta %s..%s, got %+v", h1, h2, r2[0])
	}
}

func TestSeatCarryForwardDoesNotTruncateChangedFilenamesAtHashOrColon(t *testing.T) {
	cases := []struct {
		name        string
		changedFile string
		findingLoc  string
	}{
		{name: "HashInFilename", changedFile: "docs/guide#draft.md", findingLoc: "docs/guide#section"},
		{name: "ColonInFilename", changedFile: "internal/a:b.go", findingLoc: "internal/a:10"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertCarryForwardDoesNotMatchChangedFile(t, tc.changedFile, tc.findingLoc)
		})
	}
}

func TestSeatCarryForwardPreservesWhitespaceInChangedFilenames(t *testing.T) {
	cases := []struct {
		name     string
		diffText string
	}{
		{
			name:     "TrailingSpace",
			diffText: "diff --git a/internal/a.go  b/internal/a.go \n--- a/internal/a.go \t\n+++ b/internal/a.go \t\n@@ -1 +1 @@\n-old\n+new\n",
		},
		{
			name:     "LeadingSpace",
			diffText: "diff --git a/ internal/a.go b/ internal/a.go\n--- a/ internal/a.go\t\n+++ b/ internal/a.go\t\n@@ -1 +1 @@\n-old\n+new\n",
		},
		{
			name:     "TrailingTab",
			diffText: "diff --git \"a/internal/a.go\\t\" \"b/internal/a.go\\t\"\n--- \"a/internal/a.go\\t\"\n+++ \"b/internal/a.go\\t\"\n@@ -1 +1 @@\n-old\n+new\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertCarryForwardDoesNotMatchDiff(t, tc.name, tc.diffText, "internal/a.go:10")
		})
	}

	t.Run("SpacedFilename", func(t *testing.T) {
		f := newCarryForwardFixture(t, false, false)
		h1 := strings.Repeat("1", 40)
		h2 := strings.Repeat("2", 40)
		spacedDiff := "diff --git a/docs/my file.md b/docs/my file.md\n--- a/docs/my file.md\t\n+++ b/docs/my file.md\t\n@@ -1 +1 @@\n-old\n+new\n"

		f.head = h1
		f.service.ReviewDiffBetween = func(_ context.Context, _, _, _ string) (string, error) {
			return spacedDiff, nil
		}
		f.dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"docs/my file.md"}, nil
		}
		f.mustSubmit(t)

		r1 := f.round(t, 1)
		if len(r1) != 2 {
			t.Fatalf("expected 2 orders in round 1, got %d", len(r1))
		}
		c1 := claimCarryReview(t, f, r1[0], "rev-1", "model-a", "sess-1")
		if _, err := f.service.SubmitVerdict(f.ctx, c1.ID, c1.SessionID, pipeline.Review{
			Verdict: "approve", ReasonCode: "approved", Summary: "ok",
		}); err != nil {
			t.Fatal(err)
		}
		c2 := claimCarryReview(t, f, r1[1], "rev-2", "model-b", "sess-2")
		if _, err := f.service.SubmitVerdict(f.ctx, c2.ID, c2.SessionID, pipeline.Review{
			Verdict: "changes_requested", ReasonCode: "tests", Summary: "fix", Feedback: "fix",
			Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "docs/my file.md:10", Problem: "bug", RequestedFix: "fix"}},
		}); err != nil {
			t.Fatal(err)
		}

		if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
			t.Fatal(err)
		}
		claimLatestImplement(t, f)
		f.head = h2
		f.ancestry = githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1, BehindBy: 0}
		f.mustSubmit(t)

		r2 := f.round(t, 2)
		if len(r2) != 1 || r2[0].ReviewSeat != 2 {
			t.Fatalf("expected only seat 2 opened in round 2 when spaced filename matched, got %+v", r2)
		}
		roundSeats, err := f.st.ListReviewRoundSeats(f.ctx, f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(roundSeats) != 2 || len(roundSeats[1].CarriedSeats) != 1 || roundSeats[1].CarriedSeats[0].SeatIndex != 1 || roundSeats[1].CarriedSeats[0].ApprovedHeadSHA != h1 {
			t.Fatalf("expected seat 1 carried at %s in round 2, got %+v", h1, roundSeats)
		}

		c2r2 := claimCarryReview(t, f, r2[0], "rev-2", "model-b", "sess-2b")
		assembled, err := f.service.Get(f.ctx, c2r2.ID, c2r2.SessionID)
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if len(assembled.FindingLedger) != 1 || !assembled.FindingLedger[0].PathMatched {
			t.Fatalf("expected PathMatched=true on finding ledger entry for spaced filename, got %+v", assembled.FindingLedger)
		}
	})
}
