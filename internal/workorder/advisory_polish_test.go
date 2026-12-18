package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

type polishFixture struct {
	ctx         context.Context
	memory      store.Store
	st          store.Store
	task        core.Task
	cfg         *config.Config
	dispatcher  *dispatch.Dispatcher
	service     *Service
	head        string
	base        string
	diffText    string
	diffErr     error
	ancestry    githubtrigger.CompareAncestryResult
	ancestryErr error
	session     int
}

func newPolishFixture(t *testing.T, contract config.PolicyContract) *polishFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	memory := store.NewVolatileBackend()
	t.Cleanup(memory.Close)
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	f := &polishFixture{
		ctx:    ctx,
		memory: memory,
		st:     memory,
		head:   head,
		base:   base,
		ancestry: githubtrigger.CompareAncestryResult{
			Status: "ahead",
		},
	}
	f.task = core.Task{
		ID:              "polish-task",
		Workspace:       "demo",
		Repo:            "app",
		Title:           "Polish test",
		Branch:          "conveyor/polish-task",
		BaseBranch:      "main",
		PolicyVersion:   1,
		State:           core.TaskRunning,
		NextStage:       core.StageReview,
		ReviewedHeadSHA: head,
		CreatedAt:       time.Now().UTC(),
		SetupContract:   contract,
	}
	if err := memory.CreateTask(ctx, f.task); err != nil {
		t.Fatal(err)
	}
	f.cfg = &config.Config{
		Workspace:                "demo",
		MaxBounces:               contract.MaxBounces,
		WorkOrderQueueTimeout:    time.Hour,
		AdvisoryPolishSkipReview: contract.AdvisoryPolishSkipReview,
		AdvisoryPolishMaxLines:   contract.AdvisoryPolishMaxLines,
		Repos:                    []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}},
		Review:                   contract.Review,
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"verify":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
		}},
	}
	f.dispatcher = dispatch.New(memory, f.cfg, nil)
	f.dispatcher.DisableMemoryQueueForTest()
	f.dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/foo.go"}, nil
	}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	f.service = &Service{
		Store:          memory,
		Dispatcher:     f.dispatcher,
		Pack:           bundle,
		ConfigProvider: func(context.Context) (*config.Config, error) { return f.cfg, nil },
		SubmissionPR: func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
			pr := githubtrigger.SubmissionPullRequest{Number: 1, URL: "https://github.com/acme/app/pull/1"}
			pr.Head.Ref, pr.Head.SHA, pr.Base.Ref, pr.Base.SHA = branch, f.head, "main", f.base
			return pr, nil
		},
		ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
			return nil
		},
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/foo.go"}, nil
		},
		ReviewDiffBetween: func(_ context.Context, _, baseline, _ string) (string, error) {
			if f.diffErr != nil && baseline == f.base {
				return "", nil
			}
			if f.diffErr != nil {
				return "", f.diffErr
			}
			return f.diffText, nil
		},
		SubmissionAncestry: func(_ context.Context, _, _, _ string) (githubtrigger.CompareAncestryResult, error) {
			return f.ancestry, f.ancestryErr
		},
	}
	prepareSubmissionTest(f.service)
	return f
}

func (f *polishFixture) settleRound1ApproveWithAdvisory(t *testing.T, location string) core.FindingLedgerEntry {
	t.Helper()
	job := core.Job{ID: "polish-task-review-1", TaskID: f.task.ID, Stage: core.StageReview, State: core.JobRunning}
	if err := f.memory.CreateJob(f.ctx, job); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{
		ID: "review-r1-s1", TaskID: f.task.ID, JobID: job.ID, Stage: core.StageReview,
		State: core.WorkOrderQueued, Claimable: true, ReviewRound: 1, ReviewSeat: 1,
		BaselineSHA: f.base, HeadSHA: f.head,
	}
	if err := storetest.For(f.st).CreateWorkOrder(f.ctx, order); err != nil {
		t.Fatal(err)
	}
	claimedReview, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, order.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "rev-sess-1",
		ClientToken: "rev-token", OwnerUserID: "usr-rev",
		Agent: "codex", Model: "reviewer", Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.memory.AppendEvent(f.ctx, core.Event{
		TaskID: f.task.ID,
		Kind:   "pull_request.opened",
		Payload: core.JSONPayload(map[string]any{
			"url": "https://github.com/acme/app/pull/1", "number": 1,
			"base_sha": f.base, "head_sha": f.head,
		}),
	}); err != nil {
		t.Fatal(err)
	}
	decision := core.ReviewDecision{
		TaskID: f.task.ID, JobID: job.ID, ReviewWorkOrderID: order.ID, ClaimSession: claimedReview.SessionID,
		ReviewRound: 1, ReviewSeat: 1, Verdict: "approve", ReasonCode: "approved",
		Summary: "Approved with minor advisory note", ReviewedCommitSHA: f.head, BaselineSHA: f.base, HeadSHA: f.head,
		MaxBounces: 5, PolicyVersion: 1, MergeApproval: f.task.MergeApproval,
		Findings: []core.ReviewFinding{{
			Severity:     core.FindingSeverityP3,
			Location:     location,
			Problem:      "nit in helper",
			RequestedFix: "simplify condition",
		}},
	}
	if f.task.SetupContract.VerifyStage {
		orders, _ := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
		var ctxIDs []string
		for _, o := range orders {
			if o.Stage == core.StageVerify && o.VerificationContextID != "" {
				ctxIDs = append(ctxIDs, o.VerificationContextID)
			}
		}
		decision.VerificationAssessment = &core.VerificationAssessment{
			ContextIDs: ctxIDs, RunIDs: []string{}, EvidenceIDs: []string{},
			Mappings: []core.VerificationAssessmentMapping{},
		}
	}
	if err := taskops.New(f.st).AcceptReviewDecision(f.ctx, decision); err != nil {
		t.Fatal(err)
	}
	// Idempotent replay should not duplicate polish state or events.
	if err := taskops.New(f.st).AcceptReviewDecision(f.ctx, decision); err != nil {
		t.Fatal(err)
	}
	findings, err := f.memory.ListTaskFindings(f.ctx, f.task.ID)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings=%+v err=%v", findings, err)
	}
	return findings[0]
}

func (f *polishFixture) dispatchAndClaimPolishOrder(t *testing.T) core.WorkOrder {
	t.Helper()
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	orders, err := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
	if err != nil {
		t.Fatal(err)
	}
	var polishOrder core.WorkOrder
	for _, o := range orders {
		if o.Stage == core.StageImplement && o.ReasonCode == core.WorkOrderReasonAdvisoryPolish && o.State == core.WorkOrderQueued {
			polishOrder = o
		}
	}
	if polishOrder.ID == "" {
		t.Fatalf("expected queued advisory-polish order, got %+v", orders)
	}
	f.session++
	sess := fmt.Sprintf("sess-%d", f.session)
	claimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, polishOrder.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("agent"), SessionID: sess,
		ClientToken: "polish-token", OwnerUserID: "usr-polish",
		Agent: "codex", Model: "implementer", Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

func TestAdvisoryPolishOfferAndFastCloseWithoutVerify(t *testing.T) {
	contract := config.PolicyContract{
		MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
		AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
	}
	f := newPolishFixture(t, contract)
	finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:10")

	task, err := f.memory.GetTask(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !task.PolishPending || task.State != core.TaskQueued || task.NextStage != core.StageImplement {
		t.Fatalf("after polish offer: state=%s next=%s polishPending=%t", task.State, task.NextStage, task.PolishPending)
	}
	if task.PolishBaselineSHA != f.head || task.PolishRound != 1 || len(task.PolishCitedPaths) != 1 || task.PolishCitedPaths[0] != "internal/foo.go" {
		t.Fatalf("unexpected polish fields: %+v", task)
	}
	events, _ := f.memory.ListEvents(f.ctx, f.task.ID)
	offeredCount, bouncedCount := 0, 0
	for _, ev := range events {
		if ev.Kind == "review.advisory_polish_offered" {
			offeredCount++
		}
		if ev.Kind == "pipeline.bounced" {
			bouncedCount++
		}
	}
	if offeredCount != 1 || bouncedCount != 0 {
		t.Fatalf("offeredCount=%d bouncedCount=%d", offeredCount, bouncedCount)
	}

	claimed := f.dispatchAndClaimPolishOrder(t)
	polishedHead := strings.Repeat("c", 40)
	f.head = polishedHead
	f.diffText = "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -10,1 +10,2 @@\n-old\n+new\n+extra\n"

	// Missing finding disposition must be refused before any side effect.
	if _, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{}); err == nil {
		t.Fatal("expected refusal when finding_dispositions is missing")
	}

	res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
		FindingDispositions: []core.FindingDisposition{{
			FindingID: finding.FindingID,
			Status:    core.FindingDispositionFixed,
			CommitSHA: polishedHead,
			Evidence:  "simplified condition",
		}},
	})
	if err != nil {
		t.Fatalf("SubmitForReviewWithOptions failed: %v", err)
	}
	if fastClosed, _ := res["advisory_polish_fast_closed"].(bool); !fastClosed {
		t.Fatalf("expected advisory_polish_fast_closed=true, got %+v", res)
	}
	updated, _ := f.memory.GetTask(f.ctx, f.task.ID)
	if updated.State != core.TaskApproved || updated.ApprovedHeadSHA != polishedHead || updated.PolishPending || updated.PolishFastCloseActive {
		t.Fatalf("unexpected task after fast-close: %+v", updated)
	}
	// Same-head replay is idempotent.
	replayRes, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{})
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if replayed, _ := replayRes["replayed"].(bool); !replayed {
		t.Fatalf("expected replayed=true, got %+v", replayRes)
	}
}

func TestAdvisoryPolishUnchangedHeadSkippedAlias(t *testing.T) {
	contract := config.PolicyContract{
		MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
		AdvisoryPolishSkipReview: true,
	}
	f := newPolishFixture(t, contract)
	finding := f.settleRound1ApproveWithAdvisory(t, "")
	claimed := f.dispatchAndClaimPolishOrder(t)

	// Unchanged head with "skipped" alias normalized to accepted_advisory fast-closes.
	res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, f.head, SubmissionOptions{
		FindingDispositions: []core.FindingDisposition{{
			FindingID: finding.FindingID,
			Status:    core.FindingDispositionStatus("skipped"),
			Rationale: "intentionally left as-is",
		}},
	})
	if err != nil {
		t.Fatalf("SubmitForReviewWithOptions failed: %v", err)
	}
	if fastClosed, _ := res["advisory_polish_fast_closed"].(bool); !fastClosed {
		t.Fatalf("expected advisory_polish_fast_closed=true, got %+v", res)
	}
	updated, _ := f.memory.GetTask(f.ctx, f.task.ID)
	if updated.State != core.TaskApproved || updated.ApprovedHeadSHA != f.head {
		t.Fatalf("unexpected task state=%s approved=%s", updated.State, updated.ApprovedHeadSHA)
	}
}

func TestAdvisoryPolishMergeApprovalAndRiskHold(t *testing.T) {
	t.Run("merge_approval", func(t *testing.T) {
		contract := config.PolicyContract{
			MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
			StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
			AdvisoryPolishSkipReview: true,
		}
		f := newPolishFixture(t, contract)
		f.task.MergeApproval = true
		f.memory = store.NewMemory()
		f.st = f.memory
		f.dispatcher = dispatch.New(f.memory, f.cfg, nil)
		f.dispatcher.DisableMemoryQueueForTest()
		bundle, _ := pack.Load("../../pack")
		f.service = &Service{
			Store: f.memory, Dispatcher: f.dispatcher, Pack: bundle,
			ConfigProvider: func(context.Context) (*config.Config, error) { return f.cfg, nil },
			SubmissionPR: func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
				pr := githubtrigger.SubmissionPullRequest{Number: 1, URL: "https://github.com/acme/app/pull/1"}
				pr.Head.Ref, pr.Head.SHA, pr.Base.Ref, pr.Base.SHA = branch, f.head, "main", f.base
				return pr, nil
			},
			ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error { return nil },
			SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
				return []string{"internal/foo.go"}, nil
			},
			SubmissionAncestry: func(context.Context, string, string, string) (githubtrigger.CompareAncestryResult, error) {
				return githubtrigger.CompareAncestryResult{Status: "ahead"}, nil
			},
		}
		prepareSubmissionTest(f.service)
		_ = f.memory.CreateTask(f.ctx, f.task)

		finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:5")
		claimed := f.dispatchAndClaimPolishOrder(t)
		res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, f.head, SubmissionOptions{
			FindingDispositions: []core.FindingDisposition{{FindingID: finding.FindingID, Status: core.FindingDispositionAcceptedAdvisory}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if fastClosed, _ := res["advisory_polish_fast_closed"].(bool); !fastClosed {
			t.Fatalf("expected fast-close, got %+v", res)
		}
		updated, _ := f.memory.GetTask(f.ctx, f.task.ID)
		if updated.State != core.TaskAwaiting || updated.GateKind != core.GateKindMergeApproval {
			t.Fatalf("expected awaiting_human/merge_approval, got %s/%s", updated.State, updated.GateKind)
		}
	})

	t.Run("risk_acceptance_hold", func(t *testing.T) {
		contract := config.PolicyContract{
			MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
			StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
			AdvisoryPolishSkipReview: true,
			Risk: &riskpolicy.Policy{
				Mode: riskpolicy.ModeEnforce,
				Tiers: riskpolicy.Table{
					Low:    riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1},
					Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1},
					High:   riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1},
				},
			},
		}
		f := newPolishFixture(t, contract)
		finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:5")
		claimed := f.dispatchAndClaimPolishOrder(t)
		res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, f.head, SubmissionOptions{
			FindingDispositions: []core.FindingDisposition{{FindingID: finding.FindingID, Status: core.FindingDispositionAcceptedAdvisory}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if fastClosed, _ := res["advisory_polish_fast_closed"].(bool); !fastClosed {
			t.Fatalf("expected fast-close, got %+v", res)
		}
		updated, _ := f.memory.GetTask(f.ctx, f.task.ID)
		if updated.State != core.TaskAwaiting || updated.GateKind != core.GateKindMergeApproval {
			t.Fatalf("expected RiskAcceptanceHold -> awaiting_human/merge_approval, got %s/%s", updated.State, updated.GateKind)
		}
	})
}

func TestAdvisoryPolishFallbackToDelta(t *testing.T) {
	cases := []struct {
		name       string
		location   string
		diffText   string
		diffErr    error
		wantReason string
	}{
		{
			name:       "out_of_scope_path",
			location:   "internal/foo.go:10",
			diffText:   "diff --git a/internal/other.go b/internal/other.go\n--- a/internal/other.go\n+++ b/internal/other.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			wantReason: "out_of_scope_path",
		},
		{
			name:       "diff_cap_exceeded",
			location:   "internal/foo.go:10",
			diffText:   "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -1,3 +1,3 @@\n-a\n-b\n-c\n+1\n+2\n+3\n",
			wantReason: "diff_cap_exceeded",
		},
		{
			name:       "diff_unreadable",
			location:   "internal/foo.go:10",
			diffErr:    errors.New("github unavailable"),
			wantReason: "diff_unreadable",
		},
		{
			name:       "finding_missing_location",
			location:   "",
			diffText:   "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			wantReason: "finding_missing_location",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			contract := config.PolicyContract{
				MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
				StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
				LaterRoundReview:         config.LaterRoundReviewFull,
				AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 4,
			}
			f := newPolishFixture(t, contract)
			finding := f.settleRound1ApproveWithAdvisory(t, tc.location)
			claimed := f.dispatchAndClaimPolishOrder(t)
			polishedHead := strings.Repeat("d", 40)
			f.head = polishedHead
			f.diffText = tc.diffText
			f.diffErr = tc.diffErr

			res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
				FindingDispositions: []core.FindingDisposition{{
					FindingID: finding.FindingID,
					Status:    core.FindingDispositionFixed,
					CommitSHA: polishedHead,
					Evidence:  "updated code",
				}},
			})
			if err != nil {
				t.Fatalf("SubmitForReviewWithOptions failed: %v", err)
			}
			if fallback, _ := res["advisory_polish_fallback_delta"].(bool); !fallback {
				t.Fatalf("expected advisory_polish_fallback_delta=true, got %+v", res)
			}
			if reason, _ := res["advisory_polish_fallback_reason"].(string); reason != tc.wantReason {
				t.Fatalf("reason=%q, want %q", reason, tc.wantReason)
			}
			updated, _ := f.memory.GetTask(f.ctx, f.task.ID)
			if !updated.PolishFallbackDelta || updated.PolishPending || updated.PolishFastCloseActive {
				t.Fatalf("unexpected polish state: %+v", updated)
			}
			if updated.NextStage != core.StageReview {
				t.Fatalf("expected StageReview, got %s", updated.NextStage)
			}
			if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			orders, _ := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
			var r2 core.WorkOrder
			for _, o := range orders {
				if o.Stage == core.StageReview && o.ReviewRound == 2 {
					r2 = o
				}
			}
			if r2.ReviewScope != store.ReviewScopeDelta || r2.BaselineSHA != strings.Repeat("b", 40) {
				t.Fatalf("expected delta review round 2 anchored at polish baseline, got %+v", r2)
			}
		})
	}
}

func TestAdvisoryPolishWithVerifyStage(t *testing.T) {
	runVerifyCase := func(t *testing.T, outcome string) {
		t.Helper()
		contract := config.PolicyContract{
			VerifyStage: true, MaxBounces: 2, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
			StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h", Verify: "1h"},
			AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
		}
		f := newPolishFixture(t, contract)
		if outcome == "feedback" {
			if _, err := f.memory.CreateSpecVersion(f.ctx, core.SpecVersion{
				TaskID: f.task.ID, Version: 1, Content: "# Plan\n## Scope\nPolish.\n",
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.memory.ApproveSpecVersion(f.ctx, f.task.ID, 1); err != nil {
				t.Fatal(err)
			}
		}
		// Seed completed verification for the initial head when VerifyStage is on.
		if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageVerify, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
		if err := f.memory.CreateJob(f.ctx, core.Job{ID: "verify-init", TaskID: f.task.ID, Stage: core.StageVerify, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{
			ID: "verify-init", TaskID: f.task.ID, JobID: "verify-init", Stage: core.StageVerify,
			BaselineSHA: f.base, HeadSHA: f.head, VerificationContextID: "vc-init",
		}); err != nil {
			t.Fatal(err)
		}
		vInitClaimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, "verify-init", core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("verifier"), SessionID: "v-init-sess",
			ClientToken: "v-init-tok", OwnerUserID: "usr-v", Agent: "codex", Model: "verifier", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		vInitCtx := store.WithActor(f.ctx, core.Actor{ID: "user:verifier", Role: core.ActorUser})
		vInitAccess := store.VerificationAccess{TaskID: f.task.ID, WorkOrderID: vInitClaimed.ID, WorkOrderAttemptID: vInitClaimed.AttemptID, ClientToken: "v-init-tok", Claim: core.WorkOrderClaimIdentity{ClaimantID: vInitClaimed.ClaimantID, SessionID: vInitClaimed.SessionID}}
		vsInit := f.st.(store.VerificationStore)
		initReceipt, err := vsInit.ApplyVerification(vInitCtx, store.VerificationCommand{
			Kind: store.VerificationCreateContext, Key: "vc-init-key", Access: vInitAccess,
			Context: &store.VerificationContext{
				BaselineSHA:   f.base,
				Revisions:     []core.VerificationRevision{{Repository: "app", RemoteIdentity: "https://github.com/acme/app", SHA: f.head}},
				GoverningPins: []core.VerificationPin{},
				Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "app", "revision": f.head, "state": "no_manifest"})},
			},
			Selection: &store.VerificationSelection{
				Receipt:  verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{}, Kits: []verification.KitReceipt{}},
				Subjects: []store.VerificationSubjectContract{},
			},
		})
		if err != nil {
			t.Fatalf("create init context: %v", err)
		}
		initCoverage := store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No applicable checks", Sources: []store.VerificationCoverageSource{}}
		if outcome == "feedback" {
			initCoverage.Sources = []store.VerificationCoverageSource{{
				Source:      store.VerificationCoverageReference{DocumentID: "approved_plan", Version: 1, SectionID: "Scope"},
				Disposition: "not_applicable", Explanation: "No executable checks apply to this fixture",
				Subjects: []core.VerificationSubject{},
			}}
		}
		if _, err := vsInit.ApplyVerification(vInitCtx, store.VerificationCommand{
			Kind: store.VerificationSeal, Access: vInitAccess, ContextID: initReceipt.ID,
			Submission: &store.VerificationSubmission{
				Outcome: "succeeded", Feedback: "verify init ok",
				Coverage: initCoverage,
			},
		}); err != nil {
			t.Fatalf("seal init context: %v", err)
		}
		// Update VerificationAssessment ContextIDs to initReceipt.ID in settleRound1ApproveWithAdvisory.
		_ = initReceipt
		finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:10")
		claimed := f.dispatchAndClaimPolishOrder(t)

		polishedHead := strings.Repeat("e", 40)
		f.head = polishedHead
		f.diffText = "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -10,1 +10,1 @@\n-old\n+new\n"
		res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
			FindingDispositions: []core.FindingDisposition{{
				FindingID: finding.FindingID,
				Status:    core.FindingDispositionFixed,
				CommitSHA: polishedHead,
				Evidence:  "fixed",
			}},
		})
		if err != nil {
			t.Fatalf("submit failed: %v", err)
		}
		if pending, _ := res["advisory_polish_fast_close_pending_verify"].(bool); !pending {
			t.Fatalf("expected pending verify, got %+v", res)
		}
		if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
			t.Fatal(err)
		}
		orders, _ := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
		var verifyOrder core.WorkOrder
		for _, o := range orders {
			if o.Stage == core.StageVerify && o.State == core.WorkOrderQueued {
				verifyOrder = o
			}
		}
		if verifyOrder.ID == "" || verifyOrder.HeadSHA != polishedHead {
			t.Fatalf("expected queued verify order for %s, got %+v", polishedHead, orders)
		}
		vClaimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, verifyOrder.ID, core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("verifier"), SessionID: "v-sess-1",
			ClientToken: "v-tok", OwnerUserID: "usr-v", Agent: "codex", Model: "verifier", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		vCtx := store.WithActor(f.ctx, core.Actor{ID: "user:verifier", Role: core.ActorUser})
		access := store.VerificationAccess{TaskID: f.task.ID, WorkOrderID: vClaimed.ID, WorkOrderAttemptID: vClaimed.AttemptID, ClientToken: "v-tok", Claim: core.WorkOrderClaimIdentity{ClaimantID: vClaimed.ClaimantID, SessionID: vClaimed.SessionID}}
		vs := f.st.(store.VerificationStore)
		receipt, err := vs.ApplyVerification(vCtx, store.VerificationCommand{
			Kind: store.VerificationCreateContext, Key: "vc-key-1", Access: access,
			Context: &store.VerificationContext{
				ReviewScope: verifyOrder.ReviewScope, BaselineSHA: verifyOrder.BaselineSHA,
				Revisions:     []core.VerificationRevision{{Repository: "app", RemoteIdentity: "https://github.com/acme/app", SHA: polishedHead}},
				GoverningPins: []core.VerificationPin{},
				Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "app", "revision": polishedHead, "state": "no_manifest"})},
			},
			Selection: &store.VerificationSelection{
				Receipt:  verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{}, Kits: []verification.KitReceipt{}},
				Subjects: []store.VerificationSubjectContract{},
			},
		})
		if err != nil {
			t.Fatalf("create polish context: %v", err)
		}
		submission := store.VerificationSubmission{
			Outcome: outcome, Feedback: "verify " + outcome,
			Coverage: store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No applicable checks", Sources: []store.VerificationCoverageSource{}},
		}
		if outcome == "feedback" {
			source := store.VerificationCoverageReference{DocumentID: "approved_plan", Version: 1, SectionID: "Scope"}
			submission.Coverage.Sources = []store.VerificationCoverageSource{{
				Source: source, Disposition: "not_applicable", Explanation: "polish check failed",
				Subjects: []core.VerificationSubject{},
			}}
			submission.Findings = []store.VerificationFinding{{
				Statement: "polish regression", Source: source,
			}}
		}
		if _, err := vs.ApplyVerification(vCtx, store.VerificationCommand{
			Kind: store.VerificationSeal, Access: access, ContextID: receipt.ID,
			Submission: &submission,
		}); err != nil {
			t.Fatalf("seal polish context: %v", err)
		}
		after, _ := f.memory.GetTask(f.ctx, f.task.ID)
		if outcome == "succeeded" {
			if after.State != core.TaskApproved || after.ApprovedHeadSHA != polishedHead || after.PolishFastCloseActive {
				t.Fatalf("expected fast-closed TaskApproved at %s, got %+v", polishedHead, after)
			}
		} else {
			if !after.PolishFallbackDelta || after.PolishFastCloseActive || after.NextStage != core.StageImplement {
				t.Fatalf("expected PolishFallbackDelta and bounce to implement, got %+v", after)
			}
		}
	}

	t.Run("succeeded", func(t *testing.T) { runVerifyCase(t, "succeeded") })
	t.Run("feedback", func(t *testing.T) { runVerifyCase(t, "feedback") })
}

func TestAdvisoryPolishNonAncestorHeadFallsBackToFullReview(t *testing.T) {
	cases := []struct {
		name        string
		ancestry    githubtrigger.CompareAncestryResult
		ancestryErr error
	}{
		{
			name:     "diverged_head",
			ancestry: githubtrigger.CompareAncestryResult{Status: "diverged", AheadBy: 1, BehindBy: 1},
		},
		{
			name:        "ancestry_error",
			ancestryErr: errors.New("github unavailable"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			contract := config.PolicyContract{
				MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
				StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
				LaterRoundReview:         config.LaterRoundReviewDelta,
				AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
			}
			f := newPolishFixture(t, contract)
			finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:10")
			claimed := f.dispatchAndClaimPolishOrder(t)
			polishedHead := strings.Repeat("e", 40)
			f.head = polishedHead
			f.diffText = "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -1,1 +1,1 @@\n-a\n+b\n"
			f.ancestry = tc.ancestry
			f.ancestryErr = tc.ancestryErr

			res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
				FindingDispositions: []core.FindingDisposition{{
					FindingID: finding.FindingID,
					Status:    core.FindingDispositionFixed,
					CommitSHA: polishedHead,
					Evidence:  "rewrote branch",
				}},
			})
			if err != nil {
				t.Fatalf("SubmitForReviewWithOptions failed: %v", err)
			}
			if fallback, _ := res["advisory_polish_fallback_delta"].(bool); !fallback {
				t.Fatalf("expected fallback to review, got %+v", res)
			}
			if reason, _ := res["advisory_polish_fallback_reason"].(string); reason != "non_ancestor_head" {
				t.Fatalf("reason=%q, want non_ancestor_head", reason)
			}
			if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			orders, _ := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
			var r2 core.WorkOrder
			for _, o := range orders {
				if o.Stage == core.StageReview && o.ReviewRound == 2 {
					r2 = o
				}
			}
			if r2.ReviewScope == store.ReviewScopeDelta || r2.BaselineSHA != f.base {
				t.Fatalf("expected full review round 2 from base %s, got scope=%q baseline=%s", f.base, r2.ReviewScope, r2.BaselineSHA)
			}
		})
	}
}

func TestParseUnifiedDiffScopeHunkTracking(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/internal/foo.go b/internal/foo.go",
		"--- a/internal/foo.go",
		"+++ b/internal/foo.go",
		"@@ -1,2 +1,5 @@",
		" keep",
		"--- removed-marker",
		"+++ added-marker",
		"+added-1",
		"+added-2",
		"+added-3",
	}, "\n") + "\n"
	paths, totalLines, binary := parseUnifiedDiffScope(diff)
	if binary {
		t.Fatal("expected binary=false")
	}
	if len(paths) != 1 || paths[0] != "internal/foo.go" {
		t.Fatalf("paths=%v, want [internal/foo.go]", paths)
	}
	// 1 removed line ("--- removed-marker") + 4 added lines ("+++ added-marker", "+added-1..3") = 5
	if totalLines != 5 {
		t.Fatalf("totalLines=%d, want 5", totalLines)
	}
}

func TestAdvisoryPolishDisabledBeforeFastClose(t *testing.T) {
	t.Run("at_submission", func(t *testing.T) {
		contract := config.PolicyContract{
			MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
			StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
			AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
		}
		f := newPolishFixture(t, contract)
		finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:10")
		claimed := f.dispatchAndClaimPolishOrder(t)

		// Disable AdvisoryPolishSkipReview before polish submission.
		disabled := false
		if _, err := storetest.ChangeTaskPolicyUnderSideEffectLock(f.ctx, f.st, store.SetupChangeRequest{
			TaskID:    f.task.ID,
			RequestID: "disable-polish-at-sub",
			Reason:    "disable advisory polish",
			Policy:    &store.TaskPolicyChange{AdvisoryPolishSkipReview: &disabled},
		}); err != nil {
			t.Fatal(err)
		}

		polishedHead := strings.Repeat("d", 40)
		f.head = polishedHead
		f.diffText = "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -1,1 +1,1 @@\n-a\n+b\n"

		res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
			FindingDispositions: []core.FindingDisposition{{
				FindingID: finding.FindingID,
				Status:    core.FindingDispositionFixed,
				CommitSHA: polishedHead,
				Evidence:  "fixed",
			}},
		})
		if err != nil {
			t.Fatalf("SubmitForReviewWithOptions failed: %v", err)
		}
		if fallback, _ := res["advisory_polish_fallback_delta"].(bool); !fallback {
			t.Fatalf("expected fallback when AdvisoryPolishSkipReview disabled, got %+v", res)
		}
		if reason, _ := res["advisory_polish_fallback_reason"].(string); reason != "advisory_polish_disabled" {
			t.Fatalf("reason=%q, want advisory_polish_disabled", reason)
		}
		updated, _ := f.memory.GetTask(f.ctx, f.task.ID)
		if updated.NextStage != core.StageReview || updated.State == core.TaskApproved {
			t.Fatalf("expected routing to StageReview, got state=%s next=%s", updated.State, updated.NextStage)
		}
	})

	t.Run("after_verification", func(t *testing.T) {
		contract := config.PolicyContract{
			MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
			StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h", Verify: "1h"},
			VerifyStage:              true,
			AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
		}
		f := newPolishFixture(t, contract)
		// Seed completed verification for the initial head when VerifyStage is on.
		if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageVerify, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
		if err := f.memory.CreateJob(f.ctx, core.Job{ID: "verify-init", TaskID: f.task.ID, Stage: core.StageVerify, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{
			ID: "verify-init", TaskID: f.task.ID, JobID: "verify-init", Stage: core.StageVerify,
			BaselineSHA: f.base, HeadSHA: f.head, VerificationContextID: "vc-init",
		}); err != nil {
			t.Fatal(err)
		}
		vInitClaimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, "verify-init", core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("verifier"), SessionID: "v-init-sess",
			ClientToken: "v-init-tok", OwnerUserID: "usr-v", Agent: "codex", Model: "verifier", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		vInitCtx := store.WithActor(f.ctx, core.Actor{ID: "user:verifier", Role: core.ActorUser})
		vInitAccess := store.VerificationAccess{TaskID: f.task.ID, WorkOrderID: vInitClaimed.ID, WorkOrderAttemptID: vInitClaimed.AttemptID, ClientToken: "v-init-tok", Claim: core.WorkOrderClaimIdentity{ClaimantID: vInitClaimed.ClaimantID, SessionID: vInitClaimed.SessionID}}
		vsInit := f.st.(store.VerificationStore)
		initReceipt, err := vsInit.ApplyVerification(vInitCtx, store.VerificationCommand{
			Kind: store.VerificationCreateContext, Key: "vc-init-key", Access: vInitAccess,
			Context: &store.VerificationContext{
				BaselineSHA:   f.base,
				Revisions:     []core.VerificationRevision{{Repository: "app", RemoteIdentity: "https://github.com/acme/app", SHA: f.head}},
				GoverningPins: []core.VerificationPin{},
				Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "app", "revision": f.head, "state": "no_manifest"})},
			},
			Selection: &store.VerificationSelection{
				Receipt:  verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{}, Kits: []verification.KitReceipt{}},
				Subjects: []store.VerificationSubjectContract{},
			},
		})
		if err != nil {
			t.Fatalf("create init context: %v", err)
		}
		if _, err := vsInit.ApplyVerification(vInitCtx, store.VerificationCommand{
			Kind: store.VerificationSeal, Access: vInitAccess, ContextID: initReceipt.ID,
			Submission: &store.VerificationSubmission{
				Outcome: "succeeded", Feedback: "verify init ok",
				Coverage: store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No applicable checks", Sources: []store.VerificationCoverageSource{}},
			},
		}); err != nil {
			t.Fatalf("seal init context: %v", err)
		}
		finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:10")
		claimed := f.dispatchAndClaimPolishOrder(t)
		polishedHead := strings.Repeat("d", 40)
		f.head = polishedHead
		f.diffText = "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -1,1 +1,1 @@\n-a\n+b\n"

		res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
			FindingDispositions: []core.FindingDisposition{{
				FindingID: finding.FindingID,
				Status:    core.FindingDispositionFixed,
				CommitSHA: polishedHead,
				Evidence:  "fixed",
			}},
		})
		if err != nil {
			t.Fatalf("SubmitForReviewWithOptions failed: %v", err)
		}
		if pending, _ := res["advisory_polish_fast_close_pending_verify"].(bool); !pending {
			t.Fatalf("expected pending verify, got %+v", res)
		}

		// Disable AdvisoryPolishSkipReview while verification is running.
		disabled := false
		if _, err := storetest.ChangeTaskPolicyUnderSideEffectLock(f.ctx, f.st, store.SetupChangeRequest{
			TaskID:    f.task.ID,
			RequestID: "disable-polish-during-verify",
			Reason:    "disable advisory polish",
			Policy:    &store.TaskPolicyChange{AdvisoryPolishSkipReview: &disabled},
		}); err != nil {
			t.Fatal(err)
		}

		if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
			t.Fatal(err)
		}
		orders, _ := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
		var verifyOrder core.WorkOrder
		for _, o := range orders {
			if o.Stage == core.StageVerify && o.State == core.WorkOrderQueued {
				verifyOrder = o
			}
		}
		if verifyOrder.ID == "" {
			t.Fatalf("expected queued verify order, got %+v", orders)
		}
		vClaimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, verifyOrder.ID, core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("verifier"), SessionID: "v-sess-1",
			ClientToken: "v-tok", OwnerUserID: "usr-v", Agent: "codex", Model: "verifier", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		vCtx := store.WithActor(f.ctx, core.Actor{ID: "user:verifier", Role: core.ActorUser})
		access := store.VerificationAccess{TaskID: f.task.ID, WorkOrderID: vClaimed.ID, WorkOrderAttemptID: vClaimed.AttemptID, ClientToken: "v-tok", Claim: core.WorkOrderClaimIdentity{ClaimantID: vClaimed.ClaimantID, SessionID: vClaimed.SessionID}}
		vs := f.st.(store.VerificationStore)
		receipt, err := vs.ApplyVerification(vCtx, store.VerificationCommand{
			Kind: store.VerificationCreateContext, Key: "vc-key-disabled", Access: access,
			Context: &store.VerificationContext{
				ReviewScope: verifyOrder.ReviewScope, BaselineSHA: verifyOrder.BaselineSHA,
				Revisions:     []core.VerificationRevision{{Repository: "app", RemoteIdentity: "https://github.com/acme/app", SHA: polishedHead}},
				GoverningPins: []core.VerificationPin{},
				Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "app", "revision": polishedHead, "state": "no_manifest"})},
			},
			Selection: &store.VerificationSelection{
				Receipt:  verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{}, Kits: []verification.KitReceipt{}},
				Subjects: []store.VerificationSubjectContract{},
			},
		})
		if err != nil {
			t.Fatalf("create polish context: %v", err)
		}
		if _, err := vs.ApplyVerification(vCtx, store.VerificationCommand{
			Kind: store.VerificationSeal, Access: access, ContextID: receipt.ID,
			Submission: &store.VerificationSubmission{
				Outcome: "succeeded", Feedback: "verify succeeded",
				Coverage: store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No applicable checks", Sources: []store.VerificationCoverageSource{}},
			},
		}); err != nil {
			t.Fatalf("seal polish context: %v", err)
		}
		after, _ := f.memory.GetTask(f.ctx, f.task.ID)
		if after.State == core.TaskApproved || after.PolishFastCloseActive || !after.PolishFallbackDelta || after.NextStage != core.StageReview {
			t.Fatalf("expected disabled exemption to route through StageReview, got %+v", after)
		}
	})
}
