package workorder

import (
	"context"
	"errors"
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
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func TestSubmissionFindingDispositionsAndSameHeadAllDisputedRouting(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
	st := store.NewMemory()
	task := core.Task{
		ID: "task-finding-routing", Workspace: "test", Repo: "app", Title: "Finding routing",
		Branch: "conveyor/task-finding-routing", BaseBranch: "main", PolicyVersion: 1,
		Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
		SetupContract: config.PolicyContract{MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}, StageTimeouts: config.PolicyStageTimeouts{Implement: "1h", Review: "1h"}},
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace:             "test",
		MaxBounces:            5,
		WorkOrderQueueTimeout: time.Hour,
		Repos:                 []config.Repo{{Name: "app", GitHub: "acme/app", Base: "main"}},
		Review:                config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
		}},
	}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{
		Store:          st,
		Dispatcher:     dispatcher,
		Pack:           bundle,
		ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) {
			return "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n", nil
		},
		ReviewPRDescription: func(context.Context, string, string) (string, error) { return "", nil },
	}
	prepareSubmissionTest(service)
	if err := dispatcher.DispatchNow(ctx, task.ID); err != nil {
		t.Fatal(err)
	}

	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 1 || orders[0].Stage != core.StageImplement {
		t.Fatalf("expected 1 implement order, got %+v", orders)
	}
	impl1 := orders[0]
	if _, err := service.Claim(ctx, impl1.ID, core.WorkOrderClaim{
		SessionID: "impl-1", ClientToken: "tok-1", ClaimantID: core.TaskRunClaimantID("usr-1"), OwnerUserID: "usr-1", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	head1 := submissionTestHead(service)
	if _, err := service.SubmitForReview(ctx, impl1.ID, "impl-1", head1); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.DispatchNow(ctx, task.ID); err != nil {
		t.Fatal(err)
	}

	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	var rev1 core.WorkOrder
	for _, o := range orders {
		if o.Stage == core.StageReview && o.State == core.WorkOrderQueued {
			rev1 = o
		}
	}
	if rev1.ID == "" {
		t.Fatalf("missing round 1 review order: %+v", orders)
	}
	if _, err := service.Claim(ctx, rev1.ID, core.WorkOrderClaim{
		SessionID: "rev-1", ClientToken: "rtok-1", ClaimantID: core.TaskRunClaimantID("usr-rev"), OwnerUserID: "usr-rev", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	applicable, citable := false, false
	if _, err := service.SubmitVerdict(ctx, rev1.ID, "rev-1", pipeline.Review{
		Verdict:    "changes_requested",
		ReasonCode: "bug",
		Summary:    "needs fixes",
		Feedback:   "fix p1 and consider p3",
		Findings: []core.ReviewFinding{
			{Severity: core.FindingSeverityP1, Problem: "nil deref", Location: "a.go:10", RequestedFix: "guard nil"},
			{Severity: core.FindingSeverityP3, Problem: "naming", Location: "a.go:20", RequestedFix: "rename var"},
		},
		GovernanceAssessment: &core.GovernanceAssessment{
			DesignApplicable: &applicable, DecisionCitable: &citable,
			CitedIDs: []string{}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.DispatchNow(ctx, task.ID); err != nil {
		t.Fatal(err)
	}

	orders, _ = st.ListTaskWorkOrders(ctx, task.ID)
	var impl2 core.WorkOrder
	for _, o := range orders {
		if o.Stage == core.StageImplement && o.State == core.WorkOrderQueued {
			impl2 = o
		}
	}
	if impl2.ID == "" {
		t.Fatalf("missing round 2 implement order: %+v", orders)
	}
	if _, err := service.Claim(ctx, impl2.ID, core.WorkOrderClaim{
		SessionID: "impl-2", ClientToken: "tok-2", ClaimantID: core.TaskRunClaimantID("usr-1"), OwnerUserID: "usr-1", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}

	// Submitting a new head without addressing all open findings must be refused.
	if _, err := service.SubmitForReview(ctx, impl2.ID, "impl-2", "head-new-sha"); err == nil || !strings.Contains(err.Error(), "finding_dispositions must address all open findings") {
		t.Fatalf("expected missing finding_dispositions refusal, got %v", err)
	}

	// Resubmitting the same rejected head with all open blocking findings disputed
	// routes directly to awaiting_human (finding_dispute) without opening round 2.
	res, err := service.SubmitForReviewWithOptions(ctx, impl2.ID, "impl-2", head1, SubmissionOptions{
		FindingDispositions: []core.FindingDisposition{
			{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "pointer is non-nil by construction"},
			{FindingID: "F-1-1-2", Status: core.FindingDispositionWontFix, Rationale: "advisory only"},
		},
	})
	if err != nil {
		t.Fatalf("same-head all-disputed routing failed: %v", err)
	}
	if res["dispute_escalated"] != true || res["gate_kind"] != string(core.GateKindFindingDispute) || res["await_review"] != false {
		t.Fatalf("unexpected result: %+v", res)
	}

	updated, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != core.TaskAwaiting || updated.GateKind != core.GateKindFindingDispute {
		t.Fatalf("task state=%s gate=%s, want awaiting_human/finding_dispute", updated.State, updated.GateKind)
	}
	ledger, err := st.ListTaskFindings(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger) != 2 || ledger[0].Status != core.FindingLedgerDisputed || ledger[1].Status != core.FindingLedgerWontFix {
		t.Fatalf("unexpected ledger statuses: %+v", ledger)
	}
}

func TestContextFindingLedgerPathMatched(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
	st := store.NewMemory()
	task := core.Task{
		ID: "task-finding-context", Workspace: "test", Repo: "app", Title: "Finding context",
		Branch: "conveyor/task-finding-context", BaseBranch: "main", PolicyVersion: 1,
		Level: core.L0, State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now(),
		SetupContract: config.PolicyContract{MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}, StageTimeouts: config.PolicyStageTimeouts{Implement: "1h", Review: "1h"}},
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "job-rev-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	rev1 := core.WorkOrder{
		ID: "order-rev-1", TaskID: task.ID, JobID: "job-rev-1", Stage: core.StageReview,
		State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1,
		BaselineSHA: "base-sha", HeadSHA: "head-sha-1", ExecutionTimeoutText: "1h",
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, rev1); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace:             "test",
		MaxBounces:            5,
		WorkOrderQueueTimeout: time.Hour,
		Repos:                 []config.Repo{{Name: "app", GitHub: "acme/app", Base: "main"}},
		Review:                config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
		}},
	}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{
		Store:          st,
		Dispatcher:     dispatcher,
		Pack:           bundle,
		ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) {
			return "diff --git a/internal/workorder/service.go b/internal/workorder/service.go\n--- a/internal/workorder/service.go\n+++ b/internal/workorder/service.go\n@@ -1 +1 @@\n-old\n+new\n", nil
		},
		ReviewPRDescription: func(context.Context, string, string) (string, error) { return "", nil },
	}
	if _, err := service.Claim(ctx, rev1.ID, core.WorkOrderClaim{
		SessionID: "rev-1", ClientToken: "rtok-1", ClaimantID: core.TaskRunClaimantID("usr-rev"), OwnerUserID: "usr-rev", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	applicable, citable := false, false
	if _, err := service.SubmitVerdict(ctx, rev1.ID, "rev-1", pipeline.Review{
		Verdict:    "changes_requested",
		ReasonCode: "bug",
		Summary:    "needs fixes",
		Feedback:   "fix both",
		Findings: []core.ReviewFinding{
			{Severity: core.FindingSeverityP1, Problem: "matched", Location: "internal/workorder/service.go:42", RequestedFix: "fix"},
			{Severity: core.FindingSeverityP2, Problem: "unmatched", Location: "internal/other/file.go:10", RequestedFix: "fix"},
		},
		GovernanceAssessment: &core.GovernanceAssessment{
			DesignApplicable: &applicable, DecisionCitable: &citable,
			CitedIDs: []string{}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.CreateJob(ctx, core.Job{ID: "job-rev-2", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	rev2 := core.WorkOrder{
		ID: "order-rev-2", TaskID: task.ID, JobID: "job-rev-2", Stage: core.StageReview,
		State: core.WorkOrderQueued, ReviewRound: 2, ReviewSeat: 1,
		BaselineSHA: "base-sha", HeadSHA: "head-sha-2", ExecutionTimeoutText: "1h",
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, rev2); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Claim(ctx, rev2.ID, core.WorkOrderClaim{
		SessionID: "rev-2", ClientToken: "rtok-2", ClaimantID: core.TaskRunClaimantID("usr-rev"), OwnerUserID: "usr-rev", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}

	assembled, err := service.Get(ctx, rev2.ID, "rev-2")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if len(assembled.FindingLedger) != 2 {
		t.Fatalf("expected 2 finding ledger entries, got %+v", assembled.FindingLedger)
	}
	if !assembled.FindingLedger[0].PathMatched || assembled.FindingLedger[1].PathMatched {
		t.Fatalf("unexpected path_matched flags: [0]=%v [1]=%v", assembled.FindingLedger[0].PathMatched, assembled.FindingLedger[1].PathMatched)
	}
}

type failFindingReadsStore struct {
	store.Store
	fail bool
}

func (s *failFindingReadsStore) ListTaskFindings(ctx context.Context, taskID string) ([]core.FindingLedgerEntry, error) {
	if s.fail {
		return nil, errors.New("ledger read failed")
	}
	return s.Store.ListTaskFindings(ctx, taskID)
}

func TestSubmissionDispositionsAtomicOnRefusalAndUpheldRequiresDisposition(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
	baseStore := store.NewMemory()
	st := &failFindingReadsStore{Store: baseStore}
	task := core.Task{
		ID: "task-atomic-disp", Workspace: "test", Repo: "app", Title: "Atomic dispositions",
		Branch: "conveyor/task-atomic-disp", BaseBranch: "main", PolicyVersion: 1,
		Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
		SetupContract: config.PolicyContract{MaxBounces: 5, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}, StageTimeouts: config.PolicyStageTimeouts{Implement: "1h", Review: "1h"}},
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "job-rev-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	rev1 := core.WorkOrder{ID: "order-rev-1", TaskID: task.ID, JobID: "job-rev-1", Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1, ExecutionTimeoutText: "1h"}
	if err := storetest.For(st).CreateWorkOrder(ctx, rev1); err != nil {
		t.Fatal(err)
	}
	if err := taskops.New(st).AcceptReviewDecision(ctx, core.ReviewDecision{
		TaskID: task.ID, JobID: "job-rev-1", ReviewWorkOrderID: rev1.ID, ReviewRound: 1, ReviewSeat: 1,
		Verdict: "changes_requested", ReasonCode: "bug", Summary: "defect", Feedback: "fix", MaxBounces: 5,
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "bug", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}
	// Park and uphold F-1-1-1 so it is operator_decided(upheld) and requeued to implement.
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskOrderClaim, NextStage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateFindingDispute, NextStage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).AdjudicateFindings(ctx, task.ID, []core.FindingAdjudication{{
		FindingID: "F-1-1-1", Resolution: core.AdjudicationUpheld, Rationale: "still broken",
	}}, false); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "job-impl-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	implOrder := core.WorkOrder{ID: "order-impl-1", TaskID: task.ID, JobID: "job-impl-1", Stage: core.StageImplement, State: core.WorkOrderQueued, ExecutionTimeoutText: "1h"}
	if err := storetest.For(st).CreateWorkOrder(ctx, implOrder); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace:             "test",
		MaxBounces:            5,
		WorkOrderQueueTimeout: time.Hour,
		Repos:                 []config.Repo{{Name: "app", GitHub: "acme/app", Base: "main"}},
		Review:                config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
		}},
	}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	const head = "head-new-sha"
	failReconcile := true
	service := &Service{
		Store:          st,
		Dispatcher:     dispatcher,
		Pack:           bundle,
		ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		SubmissionPR: func(_ context.Context, _, branch string) (github.SubmissionPullRequest, error) {
			pr := github.SubmissionPullRequest{Number: 1, URL: "https://github.com/acme/app/pull/1"}
			pr.Base.Ref = "main"
			pr.Base.SHA = "base-sha"
			pr.Head.Ref = branch
			pr.Head.SHA = head
			return pr, nil
		},
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"a.go"}, nil
		},
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) {
			return "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n", nil
		},
		ReconcileSubmissionPR: func(context.Context, string, github.SubmissionPullRequest, string) error {
			if failReconcile {
				return errors.New("forge down")
			}
			return nil
		},
	}
	if _, err := service.Claim(ctx, implOrder.ID, core.WorkOrderClaim{
		SessionID: "impl-1", ClientToken: "itok-1", ClaimantID: core.TaskRunClaimantID("usr-impl"), OwnerUserID: "usr-impl", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	// Context assembly propagates ListTaskFindings error and succeeds on retry.
	st.fail = true
	if _, err := service.Get(ctx, implOrder.ID, "impl-1"); err == nil || !strings.Contains(err.Error(), "ledger read failed") {
		t.Fatalf("expected ListTaskFindings error to propagate, got %v", err)
	}
	st.fail = false
	if _, err := service.Get(ctx, implOrder.ID, "impl-1"); err != nil {
		t.Fatalf("expected Get retry to succeed, got %v", err)
	}

	// Upheld finding requires a disposition on the next submission.
	if _, err := service.SubmitForReview(ctx, implOrder.ID, "impl-1", head); err == nil || !strings.Contains(err.Error(), "F-1-1-1") {
		t.Fatalf("expected upheld finding F-1-1-1 to require disposition, got %v", err)
	}

	// Refused submission (reconcile fails) must NOT mutate the finding ledger.
	disps := []core.FindingDisposition{{FindingID: "F-1-1-1", Status: core.FindingDispositionFixed, CommitSHA: head, Evidence: "fixed in commit"}}
	if _, err := service.SubmitForReviewWithOptions(ctx, implOrder.ID, "impl-1", head, SubmissionOptions{FindingDispositions: disps}); err == nil {
		t.Fatal("expected submission to fail when PR reconcile fails")
	}
	entries, err := st.ListTaskFindings(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Status != core.FindingLedgerOperatorDecided {
		t.Fatalf("refused submission mutated ledger: %+v", entries)
	}

	// Retry succeeds and atomically marks F-1-1-1 resolved.
	failReconcile = false
	if _, err := service.SubmitForReviewWithOptions(ctx, implOrder.ID, "impl-1", head, SubmissionOptions{FindingDispositions: disps}); err != nil {
		t.Fatalf("retry submission failed: %v", err)
	}
	entries, err = st.ListTaskFindings(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Status != core.FindingLedgerResolved {
		t.Fatalf("expected F-1-1-1 resolved after accepted retry, got %+v", entries)
	}
}
