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

func newPolishFixture(t *testing.T, contract config.PolicyContract, adjust ...func(*core.Task)) *polishFixture {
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
	for _, change := range adjust {
		change(&f.task)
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
			name:       "file section without a readable name",
			location:   "internal/foo.go:10",
			diffText:   "diff --git a/x b/y b/z\nold mode 100644\nnew mode 100755\n",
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

// verifyPolishContract is the frozen policy of the verified polish cases.
func verifyPolishContract() config.PolicyContract {
	return config.PolicyContract{
		VerifyStage: true, MaxBounces: 2, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h", Verify: "1h"},
		LaterRoundReview:         config.LaterRoundReviewDelta,
		AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
	}
}

// sealVerifyOrder claims a verify order, opens its context for the order's
// commit and seals the outcome. It returns the context ID.
func (f *polishFixture) sealVerifyOrder(t *testing.T, id, outcome string) string {
	t.Helper()
	claimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, id, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("verifier"), SessionID: "session-" + id,
		ClientToken: "token-" + id, OwnerUserID: "usr-v", Agent: "codex", Model: "verifier", Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithActor(f.ctx, core.Actor{ID: "user:verifier", Role: core.ActorUser})
	access := store.VerificationAccess{TaskID: f.task.ID, WorkOrderID: claimed.ID, WorkOrderAttemptID: claimed.AttemptID, ClientToken: "token-" + id, Claim: core.WorkOrderClaimIdentity{ClaimantID: claimed.ClaimantID, SessionID: claimed.SessionID}}
	records := f.st.(store.VerificationStore)
	receipt, err := records.ApplyVerification(ctx, store.VerificationCommand{
		Kind: store.VerificationCreateContext, Key: "context-" + id, Access: access,
		Context: &store.VerificationContext{
			ReviewScope: claimed.ReviewScope, BaselineSHA: claimed.BaselineSHA,
			Revisions:     []core.VerificationRevision{{Repository: "app", RemoteIdentity: "https://github.com/acme/app", SHA: claimed.HeadSHA}},
			GoverningPins: []core.VerificationPin{},
			Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "app", "revision": claimed.HeadSHA, "state": "no_manifest"})},
		},
		Selection: &store.VerificationSelection{
			Receipt:  verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{}, Kits: []verification.KitReceipt{}},
			Subjects: []store.VerificationSubjectContract{},
		},
	})
	if err != nil {
		t.Fatalf("create context of %s: %v", id, err)
	}
	source := store.VerificationCoverageReference{DocumentID: "approved_plan", Version: 1, SectionID: "Scope"}
	submission := store.VerificationSubmission{
		Outcome: outcome, Feedback: "verify " + outcome,
		Coverage: store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No applicable checks", Sources: []store.VerificationCoverageSource{{
			Source: source, Disposition: "not_applicable", Explanation: "No executable checks apply to this fixture", Subjects: []core.VerificationSubject{},
		}}},
	}
	if outcome == "feedback" {
		submission.Findings = []store.VerificationFinding{{Statement: "polish regression", Source: source}}
	}
	if _, err = records.ApplyVerification(ctx, store.VerificationCommand{Kind: store.VerificationSeal, Access: access, ContextID: receipt.ID, Submission: &submission}); err != nil {
		t.Fatalf("seal %s: %v", id, err)
	}
	return receipt.ID
}

// queuedOrder dispatches the task and returns its one queued order at stage.
func (f *polishFixture) queuedOrder(t *testing.T, stage core.Stage) core.WorkOrder {
	t.Helper()
	if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	orders, err := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
	if err != nil {
		t.Fatal(err)
	}
	var queued []core.WorkOrder
	for _, order := range orders {
		if order.Stage == stage && order.State == core.WorkOrderQueued {
			queued = append(queued, order)
		}
	}
	if len(queued) != 1 {
		t.Fatalf("queued %s orders=%+v, want one", stage, queued)
	}
	return queued[0]
}

// submitVerifiedPolish takes a task through a verified first round and submits
// its polished commit, whose ancestry GitHub answers as given.
func submitVerifiedPolish(t *testing.T, ancestry githubtrigger.CompareAncestryResult, ancestryErr error, adjust ...func(*core.Task)) (*polishFixture, map[string]any) {
	t.Helper()
	f := newPolishFixture(t, verifyPolishContract(), adjust...)
	f.ancestry, f.ancestryErr = ancestry, ancestryErr
	if _, err := f.memory.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: f.task.ID, Version: 1, Content: "# Plan\n## Scope\nPolish.\n"}); err != nil {
		t.Fatal(err)
	}
	if err := f.memory.ApproveSpecVersion(f.ctx, f.task.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageVerify, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.memory.CreateJob(f.ctx, core.Job{ID: "verify-init", TaskID: f.task.ID, Stage: core.StageVerify, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{ID: "verify-init", TaskID: f.task.ID, JobID: "verify-init", Stage: core.StageVerify, BaselineSHA: f.base, HeadSHA: f.head}); err != nil {
		t.Fatal(err)
	}
	f.sealVerifyOrder(t, "verify-init", "succeeded")
	finding := f.settleRound1ApproveWithAdvisory(t, "internal/foo.go:10")
	claimed := f.dispatchAndClaimPolishOrder(t)
	polishedHead := strings.Repeat("e", 40)
	f.head = polishedHead
	f.diffText = "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n@@ -10,1 +10,1 @@\n-old\n+new\n"
	res, err := f.service.SubmitForReviewWithOptions(f.ctx, claimed.ID, claimed.SessionID, polishedHead, SubmissionOptions{
		FindingDispositions: []core.FindingDisposition{{FindingID: finding.FindingID, Status: core.FindingDispositionFixed, CommitSHA: polishedHead, Evidence: "fixed"}},
	})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	return f, res
}

// submitPolish submits an eligible polished commit and returns its queued
// verify order.
func submitPolish(t *testing.T, adjust ...func(*core.Task)) (*polishFixture, core.WorkOrder) {
	t.Helper()
	f, res := submitVerifiedPolish(t, githubtrigger.CompareAncestryResult{Status: "ahead", AheadBy: 1}, nil, adjust...)
	if pending, _ := res["advisory_polish_fast_close_pending_verify"].(bool); !pending {
		t.Fatalf("expected pending verify, got %+v", res)
	}
	verify := f.queuedOrder(t, core.StageVerify)
	if verify.HeadSHA != f.head || !verify.PolishFailureReviewEnabled {
		t.Fatalf("verify order=%+v, want one for %s that opens a review round on failure", verify, f.head)
	}
	return f, verify
}

func (f *polishFixture) currentTask(t *testing.T) core.Task {
	t.Helper()
	task, err := f.memory.GetTask(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *polishFixture) claimQueued(t *testing.T, order core.WorkOrder, model string) core.WorkOrder {
	t.Helper()
	claimed, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, order.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID(model), SessionID: "session-" + order.ID, ClientToken: "token-" + order.ID,
		OwnerUserID: "usr-" + model, Agent: "codex", Model: model, Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

func (f *polishFixture) approveSeat(t *testing.T, seat core.WorkOrder) {
	t.Helper()
	claimed := f.claimQueued(t, seat, "reviewer")
	if err := taskops.New(f.st).AcceptReviewDecision(f.ctx, core.ReviewDecision{
		TaskID: f.task.ID, JobID: claimed.JobID, ReviewWorkOrderID: claimed.ID, ClaimSession: claimed.SessionID, ReviewRound: claimed.ReviewRound, ReviewSeat: claimed.ReviewSeat,
		Verdict: "approve", ReasonCode: "approved", Summary: "Approved", ReviewedCommitSHA: claimed.HeadSHA, HeadSHA: claimed.HeadSHA, BaselineSHA: claimed.BaselineSHA, ReviewScope: claimed.ReviewScope,
		MaxBounces: 5, PolicyVersion: 1,
		VerificationAssessment: &core.VerificationAssessment{ContextIDs: []string{claimed.VerificationContextID}, RunIDs: []string{}, EvidenceIDs: []string{}, Mappings: []core.VerificationAssessmentMapping{}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAdvisoryPolishWithVerifyStage(t *testing.T) {
	t.Run("succeeded", func(t *testing.T) {
		f, verify := submitPolish(t)
		f.sealVerifyOrder(t, verify.ID, "succeeded")
		if after := f.currentTask(t); after.State != core.TaskApproved || after.ApprovedHeadSHA != f.head || after.PolishFastCloseActive {
			t.Fatalf("expected fast-closed TaskApproved at %s, got %+v", f.head, after)
		}
	})

	t.Run("feedback", func(t *testing.T) {
		f, verify := submitPolish(t)
		f.sealVerifyOrder(t, verify.ID, "feedback")
		after := f.currentTask(t)
		if after.State != core.TaskQueued || after.NextStage != core.StageReview || after.ReviewedHeadSHA != f.head {
			t.Fatalf("expected the polished commit queued for review, got %+v", after)
		}
		if !after.PolishFallbackDelta || after.PolishFastCloseActive || after.PolishPending {
			t.Fatalf("expected the polish exemption cleared, got %+v", after)
		}
	})

	// The verify order and the seats compare the same commits: from the polish
	// baseline when the commit is strictly ahead of it, and from the pull
	// request's base commit otherwise.
	t.Run("Scope", func(t *testing.T) {
		f, verify := submitPolish(t)
		baseline := strings.Repeat("b", 40)
		f.sealVerifyOrder(t, verify.ID, "feedback")
		seat := f.queuedOrder(t, core.StageReview)
		for name, order := range map[string]core.WorkOrder{"verify order": verify, "seat": seat} {
			if order.ReviewScope != store.ReviewScopeDelta || order.BaselineSHA != baseline || order.HeadSHA != f.head {
				t.Fatalf("%s=%+v, want delta from %s", name, order, baseline)
			}
		}
		// A commit that is not strictly ahead ends the polish pass at
		// submission, so its verification compares the whole change and its
		// failure bounces as an ordinary one.
		for name, tc := range map[string]struct {
			ancestry githubtrigger.CompareAncestryResult
			err      error
		}{
			"diverged":           {ancestry: githubtrigger.CompareAncestryResult{Status: "diverged", AheadBy: 1, BehindBy: 1}},
			"unreadable history": {err: errors.New("github unavailable")},
		} {
			full, res := submitVerifiedPolish(t, tc.ancestry, tc.err)
			if reason, _ := res["advisory_polish_fallback_reason"].(string); reason != "non_ancestor_head" {
				t.Fatalf("%s: result=%+v, want the polish pass ended at submission", name, res)
			}
			order := full.queuedOrder(t, core.StageVerify)
			if order.PolishFailureReviewEnabled || order.ReviewScope == store.ReviewScopeDelta || order.BaselineSHA != full.base {
				t.Fatalf("%s: verify order=%+v, want an ordinary full comparison from %s", name, order, full.base)
			}
			full.sealVerifyOrder(t, order.ID, "feedback")
			if after := full.currentTask(t); after.NextStage != core.StageImplement {
				t.Fatalf("%s: task=%+v, want an ordinary bounce", name, after)
			}
		}
	})

	// The reviewer's own order shows the failure, and the sealed result that it
	// names is readable under the review claim.
	t.Run("Read", func(t *testing.T) {
		f, verify := submitPolish(t)
		contextID := f.sealVerifyOrder(t, verify.ID, "feedback")
		seat := f.claimQueued(t, f.queuedOrder(t, core.StageReview), "reviewer")
		delivered, err := f.service.Get(f.ctx, seat.ID, seat.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		text := string(core.JSONPayload(delivered))
		for _, want := range []string{`"failed_polish_context_id":"` + contextID + `"`, `"verification_context_id":"` + contextID + `"`, "verify feedback", "polish regression"} {
			if !strings.Contains(text, want) {
				t.Fatalf("delivered order lacks %s: %s", want, text)
			}
		}
		snapshot, err := f.st.(store.VerificationStore).ReadVerification(store.WithActor(f.ctx, core.Actor{ID: "user:reviewer", Role: core.ActorUser}), store.VerificationAccess{
			TaskID: f.task.ID, WorkOrderID: seat.ID, WorkOrderAttemptID: seat.AttemptID, ClientToken: "token-" + seat.ID, Claim: core.WorkOrderClaimIdentity{ClaimantID: seat.ClaimantID, SessionID: seat.SessionID}}, contextID)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Contexts) != 1 || snapshot.Contexts[0].Result == nil || snapshot.Contexts[0].Result.Submission.Outcome != "feedback" {
			t.Fatalf("sealed result=%+v, want the failure", snapshot.Contexts)
		}
	})

	// The rejected commit is refused again unless a person decides, and the
	// next commit is verified, reviewed from the rejected one and approved.
	t.Run("Successor", func(t *testing.T) {
		settle := func(t *testing.T) (*polishFixture, core.WorkOrder) {
			t.Helper()
			f, verify := submitPolish(t)
			f.sealVerifyOrder(t, verify.ID, "feedback")
			f.approveSeat(t, f.queuedOrder(t, core.StageReview))
			if after := f.currentTask(t); after.State != core.TaskQueued || after.NextStage != core.StageImplement || after.ApprovedHeadSHA != "" {
				t.Fatalf("unanimous approval of the failed commit left task %+v", after)
			}
			return f, f.claimQueued(t, f.queuedOrder(t, core.StageImplement), "implementer")
		}
		f, fix := settle(t)
		rejected := f.head
		before, err := f.memory.ListEvents(f.ctx, f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.service.SubmitForReviewWithOptions(f.ctx, fix.ID, fix.SessionID, rejected, SubmissionOptions{}); err == nil {
			t.Fatal("the rejected commit was accepted again")
		}
		if after, listErr := f.memory.ListEvents(f.ctx, f.task.ID); listErr != nil || len(after) != len(before) {
			t.Fatalf("a refused submission wrote %d events, err=%v", len(after)-len(before), listErr)
		}
		f.head = strings.Repeat("f", 40)
		if _, err = f.service.SubmitForReviewWithOptions(f.ctx, fix.ID, fix.SessionID, f.head, SubmissionOptions{}); err != nil {
			t.Fatal(err)
		}
		verify := f.queuedOrder(t, core.StageVerify)
		if verify.PolishFailureReviewEnabled || verify.HeadSHA != f.head || verify.ReviewScope != store.ReviewScopeDelta || verify.BaselineSHA != rejected {
			t.Fatalf("verify order=%+v, want an ordinary delta from the rejected commit %s", verify, rejected)
		}
		contextID := f.sealVerifyOrder(t, verify.ID, "succeeded")
		seat := f.queuedOrder(t, core.StageReview)
		if seat.VerificationContextID != contextID || seat.FailedPolishContextID != "" || seat.BaselineSHA != rejected {
			t.Fatalf("seat=%+v, want the later success from %s", seat, rejected)
		}
		f.approveSeat(t, seat)
		if after := f.currentTask(t); after.State != core.TaskApproved || after.ApprovedHeadSHA != f.head {
			t.Fatalf("task=%+v, want %s approved", after, f.head)
		}

		// The explicit dispute sends the same commit to a person.
		disputed, order := settle(t)
		if _, err = disputed.service.SubmitForReviewWithOptions(disputed.ctx, order.ID, order.SessionID, disputed.head, SubmissionOptions{DisputeEscalation: true, DisputeRationale: "The check reads a stale fixture."}); err != nil {
			t.Fatal(err)
		}
		if after := disputed.currentTask(t); after.State != core.TaskAwaiting || after.ApprovedHeadSHA != "" {
			t.Fatalf("disputed task=%+v, want it waiting for a person with no approval", after)
		}
	})

	// A pass opens no round and reads no check. The gate and a disabled
	// exemption keep their own routes.
	t.Run("Pass", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			gate     bool
			state    core.TaskState
			approved bool
		}{
			{"gate off", false, core.TaskApproved, true},
			{"merge gate on", true, core.TaskAwaiting, false},
		} {
			f, verify := submitPolish(t, func(task *core.Task) { task.MergeApproval = tc.gate })
			checks := 0
			f.dispatcher.ReadCommitChecks = func(ctx context.Context, repo, head string) (githubtrigger.CheckStatus, error) {
				checks++
				return dispatch.NoChecksReportedForTest(ctx, repo, head)
			}
			f.sealVerifyOrder(t, verify.ID, "succeeded")
			after := f.currentTask(t)
			if after.State != tc.state || after.ReviewedHeadSHA != f.head || (after.ApprovedHeadSHA == f.head) != tc.approved {
				t.Fatalf("%s: task=%+v", tc.name, after)
			}
			if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			orders, err := f.memory.ListWorkOrdersForTasks(f.ctx, []string{f.task.ID})
			if err != nil {
				t.Fatal(err)
			}
			for _, order := range orders {
				if order.Stage == core.StageReview && order.ReviewRound > 1 {
					t.Fatalf("%s: a passing polish opened %+v", tc.name, order)
				}
			}
			if checks != 0 {
				t.Fatalf("%s: closing the polish pass read %d checks", tc.name, checks)
			}
			if !tc.approved {
				continue
			}
			// The automatic merge that follows is what reads them.
			merged := false
			f.dispatcher.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				if merged {
					return githubtrigger.PullRequest{Number: 1, State: "closed", Merged: true, HeadSHA: f.head}, nil
				}
				return githubtrigger.PullRequest{Number: 1, State: "open", Mergeable: "MERGEABLE", HeadSHA: f.head}, nil
			}
			f.dispatcher.RequestMerge = func(context.Context, string, int) error { merged = true; return nil }
			if err = f.dispatcher.MergeApprovedTaskAutomatically(f.ctx, after); err != nil || !merged || checks == 0 {
				t.Fatalf("%s: automatic merge err=%v merged=%t checks=%d", tc.name, err, merged, checks)
			}
		}
	})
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
	paths, totalLines, binary, readable := parseUnifiedDiffScope(diff)
	if binary || !readable {
		t.Fatalf("binary=%v readable=%v, want false and true", binary, readable)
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

// The polish line cap leaves out files that the risk declaration at the task
// base marks generated. Every path still needs a cited finding, and a
// declaration that is missing or malformed leaves nothing out.
func TestAdvisoryPolishCapSkipsGeneratedLines(t *testing.T) {
	section := func(name string, added int) []string {
		lines := []string{"diff --git a/" + name + " b/" + name, "--- a/" + name, "+++ b/" + name, fmt.Sprintf("@@ -1,0 +1,%d @@", added)}
		for i := 0; i < added; i++ {
			lines = append(lines, "+line")
		}
		return lines
	}
	renamed := []string{"diff --git a/gen/old.go b/src/new.go", "similarity index 10%", "rename from gen/old.go", "rename to src/new.go", "--- a/gen/old.go", "+++ b/src/new.go", "@@ -1,40 +1,2 @@"}
	for i := 0; i < 40; i++ {
		renamed = append(renamed, "-old")
	}
	renamed = append(renamed, "+new", "+new")
	diff := strings.Join(append(section("gen/api.go", 80), section("internal/foo.go", 5)...), "\n") + "\n"
	const declared = "schema_version: 1\nrules: []\ngenerated_paths: [gen/**]\n"
	for _, tc := range []struct {
		name        string
		diff        string
		declaration riskpolicy.DeclarationInput
		cited       []string
		inScope     bool
		reason      string
	}{
		{"generated lines do not count", diff, riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte(declared)}, []string{"gen/api.go", "internal/foo.go"}, true, ""},
		{"generated path still needs a citation", diff, riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte(declared)}, []string{"internal/foo.go"}, false, "out_of_scope_path"},
		{"rename out of a generated path counts only its new lines", strings.Join(renamed, "\n") + "\n", riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte(declared)}, []string{"gen/old.go", "src/new.go"}, true, ""},
		{"absent declaration excludes nothing", diff, riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}, []string{"gen/api.go", "internal/foo.go"}, false, "diff_cap_exceeded"},
		{"malformed declaration excludes nothing", diff, riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte("schema_version: 2\n")}, []string{"gen/api.go", "internal/foo.go"}, false, "diff_cap_exceeded"},
		{"unreadable declaration excludes nothing", diff, riskpolicy.DeclarationInput{State: riskpolicy.DeclarationUnavailable}, []string{"gen/api.go", "internal/foo.go"}, false, "diff_cap_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPolishFixture(t, config.PolicyContract{
				MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
				StageTimeouts:            config.PolicyStageTimeouts{Review: "1h", Implement: "1h"},
				AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 50,
			})
			f.diffText = tc.diff
			var readAt []string
			f.service.DiscoverRiskDeclaration = func(_ context.Context, _, revision string) riskpolicy.DeclarationInput {
				readAt = append(readAt, revision)
				return tc.declaration
			}
			scope := map[string]struct{}{}
			for _, name := range tc.cited {
				scope[name] = struct{}{}
			}
			taskBase, replacement := strings.Repeat("c", 40), strings.Repeat("d", 40)
			inScope, reason := f.service.evaluateAdvisoryPolishScope(f.ctx, f.task, core.WorkOrder{BaselineSHA: strings.Repeat("b", 40)}, "acme/app", taskBase, replacement, nil, scope, nil)
			if inScope != tc.inScope || reason != tc.reason {
				t.Fatalf("scope=%v reason=%q, want %v %q", inScope, reason, tc.inScope, tc.reason)
			}
			for _, revision := range readAt {
				if revision != taskBase {
					t.Fatalf("declaration read at %s, want only the task base %s", revision, taskBase)
				}
			}
		})
	}
}
