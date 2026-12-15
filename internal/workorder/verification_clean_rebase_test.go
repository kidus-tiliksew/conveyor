package workorder

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const (
	cleanRebaseApproved = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cleanRebaseHead     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// cleanRebaseService is an enforcing task with the verify stage on, approved
// on a crate branch, whose pull request now shows a clean rebase. The refresh
// has run, so the rebased head waits for verification.
type cleanRebaseService struct {
	s      *Service
	b      store.Backend
	ctx    context.Context
	taskID string
	steps  []string
}

func newCleanRebaseService(t *testing.T) *cleanRebaseService {
	t.Helper()
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	f := &cleanRebaseService{b: b, ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), taskID: "clean-rebase"}
	route := config.StageRoute{Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": route, "review": route, "verify": route}}}
	if _, err := b.BootstrapWorkspaceConfig(f.ctx, cfg); err != nil {
		t.Fatal(err)
	}
	branch := "feature/wave-3"
	if _, err := b.CreateCrate(f.ctx, store.CrateInput{Name: "Wave 3", Branch: &branch}); err != nil {
		t.Fatal(err)
	}
	one := riskpolicy.Requirement{AgentReviews: 1}
	task := core.Task{ID: f.taskID, Workspace: "demo", Repo: "repo", Title: "verify", BaseBranch: branch, Branch: "conveyor/clean-rebase", State: core.TaskApproved,
		ReviewedHeadSHA: cleanRebaseApproved, ApprovedHeadSHA: cleanRebaseApproved, PolicyVersion: 1, CreatedAt: time.Now().UTC()}
	task.SetupContract = config.PolicyContract{VerifyStage: true, MaxBounces: 3, RefreshReview: config.RefreshReviewDelta,
		Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.Table{Low: one, Medium: one, High: one}}}
	if err := b.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	// The approved head has its path minimum and a completed risk order that
	// covers the changed path.
	if _, _, err := b.RecordRiskRating(f.ctx, core.RiskRating{TaskID: task.ID, Key: core.PathRiskKey(cleanRebaseApproved), Source: core.RiskSourcePathRule, Tier: riskpolicy.TierLow,
		HeadSHA: cleanRebaseApproved, BaseSHA: "base", DeclarationState: riskpolicy.DeclarationAbsent, Reason: "path rule"}); err != nil {
		t.Fatal(err)
	}
	rating, err := taskops.ExecuteWorkOrder(f.ctx, b, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		order, _, err := b.CreateRiskOrderCommand(f.ctx, lease, store.RiskOrderCreateRequest{TaskID: task.ID, Subject: core.RiskOrderSubject{HeadSHA: cleanRebaseApproved, BaseSHA: "base"}, ChangedPaths: []string{"app/main.go"}})
		return order, err
	})
	if err != nil {
		t.Fatal(err)
	}
	riskClaim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("risk"), SessionID: "risk", ClientToken: "risk-token", Lease: time.Hour, ExecutionTimeout: time.Hour}
	if _, err = storetest.ClaimWorkOrder(f.ctx, b, rating.ID, riskClaim); err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.ExecuteWorkOrder(f.ctx, b, task.ID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
		return b.CompleteRiskOrderCommand(f.ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: rating.ID, Claim: core.WorkOrderClaimIdentity{ClaimantID: riskClaim.ClaimantID, SessionID: riskClaim.SessionID}, Tier: riskpolicy.TierLow, Reason: "small change"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendEvent(f.ctx, core.Event{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{
		"review_round": 1, "verdict": "approve", "approved_head_sha": cleanRebaseApproved,
		"reviews": []map[string]any{{"verdict": "approve", "reviewed_commit_sha": cleanRebaseApproved}}})}); err != nil {
		t.Fatal(err)
	}

	d := dispatch.New(b, cfg, nil)
	d.DisableMemoryQueueForTest()
	d.ReadCommitChecks = dispatch.NoChecksReportedForTest
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) github.DocumentationPolicyDiscovery {
		return github.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	d.DiscoverRiskDeclaration = func(context.Context, string, string) riskpolicy.DeclarationInput {
		return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
	}
	d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"app/main.go"}, nil
	}
	d.IsCleanBaseRebase = func(context.Context, string, string, string, string) (bool, error) { return true, nil }
	pr := github.PullRequest{Number: 7, URL: "https://github.test/org/repo/pull/7", State: "open", Mergeable: "MERGEABLE", BaseSHA: "base", BaseRef: branch, HeadSHA: cleanRebaseHead, HeadRef: task.Branch}
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) { return pr, nil }
	d.PublishPolicyStatus = func(_ context.Context, publication github.PolicyStatusPublication) (github.PolicyStatusResult, error) {
		f.steps = append(f.steps, publication.State+"@"+publication.HeadSHA[:1])
		return github.PolicyStatusResult{Written: true}, nil
	}
	d.RequestMerge = func(ctx context.Context, _ string, _ int) error {
		f.steps = append(f.steps, "merge@"+github.ExpectedHead(ctx)[:1])
		pr.Merged, pr.State, pr.MergeCommitSHA = true, "closed", "landed"
		return nil
	}
	f.s = &Service{Store: b, Dispatcher: d, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	if err := d.MergeApprovedTaskAutomatically(f.ctx, f.task(t)); err == nil {
		t.Fatal("the rebased head merged before its verification")
	}
	if current := f.task(t); current.NextStage != core.StageVerify || current.RefreshReviewScope != config.RefreshReviewNone || len(f.steps) != 0 {
		t.Fatalf("task=%+v steps=%v", current, f.steps)
	}
	return f
}

func (f *cleanRebaseService) task(t *testing.T) core.Task {
	t.Helper()
	task, err := f.b.GetTask(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// submit claims the task's queued verify order and seals it with outcome
// through the service, as a verifier does.
func (f *cleanRebaseService) submit(t *testing.T, session, outcome string) {
	t.Helper()
	orders, err := f.b.ListTaskWorkOrders(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(orders, func(order core.WorkOrder) bool {
		return order.Stage == core.StageVerify && order.State == core.WorkOrderQueued
	})
	if index < 0 {
		t.Fatalf("no queued verify order in %+v", orders)
	}
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: session, ClientToken: "token", Lease: time.Hour, ExecutionTimeout: time.Hour,
		Requirements: []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Observed"}}}}}}}
	order, err := storetest.ClaimWorkOrder(f.ctx, f.b, orders[index].ID, claim)
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithActor(f.ctx, store.Actor{ID: store.UserActorID("fixture"), Role: core.ActorUser})
	// The context states no_manifest directly, since discovery reads GitHub.
	access := store.VerificationAccess{TaskID: f.taskID, WorkOrderID: order.ID, WorkOrderAttemptID: order.AttemptID, ClientToken: claim.ClientToken, Claim: core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: session}}
	receipt, err := f.b.ApplyVerification(ctx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: session, Access: access,
		Context: &store.VerificationContext{ReviewScope: order.ReviewScope, BaselineSHA: order.BaselineSHA, Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://github.com/org/repo", SHA: order.HeadSHA}},
			GoverningPins: []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}},
			Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "repo", "revision": order.HeadSHA, "state": "no_manifest"})}},
		Selection: &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}})
	if err != nil {
		t.Fatal(err)
	}
	source := store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}
	request := VerificationSubmitRequest{ContextID: receipt.ID, Outcome: outcome, Coverage: store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No kit applies.",
		Sources: []store.VerificationCoverageSource{{Source: source, Disposition: "not_applicable", Explanation: "The fixture has no executable requirement.", Subjects: []core.VerificationSubject{}}}}}
	if outcome == "feedback" {
		request.Feedback = "The rebased head fails its check."
		request.Findings = []store.VerificationFinding{{Source: source, Statement: "The rebased head fails its check."}}
	}
	if _, err = f.s.Verification(ctx, order.ID, session, "token", "submit_verification", core.JSONPayload(request)); err != nil {
		t.Fatal(err)
	}
}

// A succeeded verification of the recorded head publishes the success status
// on it and merges it, with no review order and no risk order
// (req-review-gates-evidence AC-4.4; req-risk-based-review AC-8.9, AC-10.2).
func TestVerifiedCleanRebasePublishesAndMerges(t *testing.T) {
	f := newCleanRebaseService(t)
	f.submit(t, "verify-rebase", "succeeded")
	task := f.task(t)
	if task.State != core.TaskMerged || task.ApprovedHeadSHA != cleanRebaseHead {
		t.Fatalf("task=%+v", task)
	}
	if !slices.Equal(f.steps, []string{"success@b", "merge@b"}) {
		t.Fatalf("steps=%v, want the status before the merge request", f.steps)
	}
	orders, err := f.b.ListTaskWorkOrders(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range orders {
		if order.Stage != core.StageVerify && order.HeadSHA != cleanRebaseApproved {
			t.Fatalf("the carried head opened %s order %s", order.Stage, order.ID)
		}
	}
	if n, err := f.b.CountEvents(f.ctx, f.taskID, "review.refresh_skipped"); err != nil || n != 1 {
		t.Fatalf("skip events=%d err=%v", n, err)
	}
}

// After a failed verification, the next implementation head is verified and
// then waits for review. Its success merges nothing
// (req-review-gates-evidence AC-4.4).
func TestFailedCleanRebaseVerificationRestoresReview(t *testing.T) {
	f := newCleanRebaseService(t)
	f.submit(t, "verify-rebase", "feedback")
	if task := f.task(t); task.NextStage != core.StageImplement || task.RefreshReviewScope != config.RefreshReviewFull {
		t.Fatalf("task=%+v", task)
	}
	fix := strings.Repeat("c", 40)
	if err := f.b.AdvanceTaskRefreshHead(f.ctx, f.taskID, fix); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(f.b).Perform(f.ctx, f.taskID, taskops.Command{Kind: core.TaskDispatchStart}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(f.b).Perform(f.ctx, f.taskID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageVerify, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Dispatcher.DispatchNow(f.ctx, f.taskID); err != nil {
		t.Fatal(err)
	}
	f.submit(t, "verify-fix", "succeeded")
	if task := f.task(t); task.NextStage != core.StageReview || !task.ApprovalStale || task.ApprovedHeadSHA != cleanRebaseApproved || len(f.steps) != 0 {
		t.Fatalf("task=%+v steps=%v", task, f.steps)
	}
}
