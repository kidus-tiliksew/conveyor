package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// Tests for clean rebases and strictly-behind pull requests of crate-branch
// tasks (req-review-gates-evidence AC-4.4, AC-4.5; req-risk-based-review
// AC-5.9, AC-8.6, AC-8.9).

const (
	// rebaseCrateBranch has no crate/ prefix: a crate can name any branch.
	rebaseCrateBranch = "feature/wave-3"
	rebasedHead       = "4e34e34e34e34e34e34e34e34e34e34e34e34e34"
	rebasedAgainHead  = "5e35e35e35e35e35e35e35e35e35e35e35e35e35"
	rebaseBaseSHA     = "ba5eba5eba5eba5eba5eba5eba5eba5eba5eba5e"
)

// crateIdentityStore is mergeIdentityStore with the crate reads that every
// production backend also implements.
type crateIdentityStore struct {
	mergeIdentityStore
	store.CrateStore
	crateErr error
}

func (s crateIdentityStore) IsCrateBranch(ctx context.Context, branch string) (bool, error) {
	if s.crateErr != nil {
		return false, s.crateErr
	}
	return s.CrateStore.IsCrateBranch(ctx, branch)
}

// rebaseCase is a task approved at gateHead on a crate branch, whose pull
// request then shows another head.
type rebaseCase struct {
	mode           riskpolicy.Mode
	verify         bool
	frozen         string
	base           string
	mergeApproval  bool
	mediumHumans   int
	approvedSeats  int
	ratedPaths     []string
	unrated        bool
	crateErr       error
	declaration    string
	documentation  string
	mergeableState string
	// retargeted is the base the pull request shows on GitHub, when a person
	// moved it off the task's own base.
	retargeted string
}

type rebaseFixture struct {
	ctx    context.Context
	st     crateIdentityStore
	task   core.Task
	d      *Dispatcher
	policy *policyForge
	pr     githubtrigger.PullRequest
	// clean and cleanErr are the next answer of the proof, and proofs records
	// the head pairs it was asked about.
	clean    bool
	cleanErr error
	proofs   []string
	// merged names the heads that merge requests pinned.
	merged []string
	// updates records branch update requests, and updateErr answers them.
	updates   []string
	updateErr error
}

func newRebaseFixture(t *testing.T, tc rebaseCase) *rebaseFixture {
	t.Helper()
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	memory := store.NewMemory()
	crates, ok := memory.(store.CrateStore)
	if !ok {
		t.Fatal("the memory store keeps no crates")
	}
	if tc.base == "" {
		tc.base = rebaseCrateBranch
	}
	if tc.frozen == "" {
		tc.frozen = config.RefreshReviewDelta
	}
	if tc.approvedSeats == 0 {
		tc.approvedSeats = 1
	}
	if tc.ratedPaths == nil {
		tc.ratedPaths = []string{"app/main.go"}
	}
	f := &rebaseFixture{ctx: ctx, st: crateIdentityStore{mergeIdentityStore{memory}, crates, tc.crateErr}, clean: true}
	branch := rebaseCrateBranch
	if _, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Wave 3", Branch: &branch}); err != nil {
		t.Fatal(err)
	}
	contract := config.PolicyContract{RefreshReview: tc.frozen, VerifyStage: tc.verify}
	if tc.mode != "" {
		contract.Risk = &riskpolicy.Policy{Mode: tc.mode, Tiers: riskpolicy.Table{
			Low: riskpolicy.Requirement{AgentReviews: 1}, Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: tc.mediumHumans},
			High: riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: tc.mediumHumans}}}
	}
	id := "rebase-task"
	f.task = core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: tc.base, Branch: "conveyor/" + id, State: core.TaskApproved, MergeApproval: tc.mergeApproval,
		ReviewedHeadSHA: gateHead, ApprovedHeadSHA: gateHead, PolicyVersion: 1, CreatedAt: time.Now().UTC(), SetupContract: contract}
	if err := memory.CreateTask(ctx, f.task); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, memory, ctx, id, 7, gateHead)
	if tc.mode != "" {
		recordPathRating(t, memory, ctx, id, riskMergeCase{tc.mode, riskpolicy.TierLow, 0})
		if !tc.unrated {
			f.rateHead(t, gateHead, tc.ratedPaths)
		}
	}
	settleReviewRound(t, memory, ctx, id, 1, gateHead, tc.approvedSeats)

	f.d = newForgeDispatcher(f.st)
	f.d.DisableMemoryQueueForTest()
	f.d.Cfg.Routing = config.Routing{Stages: map[string]config.StageRoute{
		"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		"verify": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}}}
	f.policy = &policyForge{}
	f.d.PublishPolicyStatus = f.policy.publish
	f.d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		state := tc.documentation
		if state == "" {
			state = "absent"
		}
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: state}
	}
	f.d.DiscoverRiskDeclaration = func(context.Context, string, string) riskpolicy.DeclarationInput {
		if tc.declaration == "" {
			return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
		}
		return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: []byte(tc.declaration)}
	}
	f.d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"app/main.go"}, nil
	}
	f.d.IsCleanBaseRebase = func(_ context.Context, repo, base, oldHead, newHead string) (bool, error) {
		f.proofs = append(f.proofs, fmt.Sprintf("%s %s %s->%s", repo, base, oldHead, newHead))
		return f.clean, f.cleanErr
	}
	f.d.UpdatePullRequestBranch = func(_ context.Context, repo string, number int, head string) error {
		f.updates = append(f.updates, fmt.Sprintf("%s#%d@%s", repo, number, head))
		return f.updateErr
	}
	f.pr = githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", MergeableState: tc.mergeableState, BaseSHA: rebaseBaseSHA, BaseRef: tc.base, HeadSHA: gateHead, HeadRef: f.task.Branch, URL: "https://github.test/acme/app/pull/7"}
	if tc.retargeted != "" {
		f.pr.BaseRef = tc.retargeted
	}
	f.d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) { return f.pr, nil }
	f.d.RequestMerge = func(ctx context.Context, _ string, _ int) error {
		f.policy.steps = append(f.policy.steps, "merge")
		f.merged = append(f.merged, githubtrigger.ExpectedHead(ctx))
		f.pr.Merged, f.pr.State, f.pr.MergeCommitSHA = true, "closed", "landed"
		return nil
	}
	return f
}

// rateHead completes a low risk order for head over paths, as a risk agent
// does before the head's round opens.
func (f *rebaseFixture) rateHead(t *testing.T, head string, paths []string) {
	t.Helper()
	order := f.openRiskOrder(t, head, paths)
	claim := core.WorkOrderClaim{ClaimantID: "run:risk-" + head, SessionID: "risk-" + head, ClientToken: "risk-token", Lease: time.Hour, ExecutionTimeout: time.Hour}
	if _, err := storetest.For(f.st.mergeIdentityStore.Store).ClaimWorkOrder(f.ctx, order.ID, claim); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.ExecuteWorkOrder(f.ctx, f.st, f.task.ID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
		return f.st.CompleteRiskOrderCommand(f.ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: order.ID,
			Claim: core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID}, Tier: riskpolicy.TierLow, Reason: "small change"})
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *rebaseFixture) openRiskOrder(t *testing.T, head string, paths []string) core.WorkOrder {
	t.Helper()
	order, err := taskops.ExecuteWorkOrder(f.ctx, f.st, f.task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		order, _, err := f.st.CreateRiskOrderCommand(f.ctx, lease, store.RiskOrderCreateRequest{TaskID: f.task.ID,
			Subject: core.RiskOrderSubject{HeadSHA: head, BaseSHA: strings.Repeat("c", 40)}, ChangedPaths: paths})
		return order, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return order
}

func (f *rebaseFixture) merge(t *testing.T) error {
	t.Helper()
	return f.d.MergeApprovedTaskAutomatically(f.ctx, f.current(t))
}

func (f *rebaseFixture) current(t *testing.T) core.Task {
	t.Helper()
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *rebaseFixture) count(t *testing.T, kind string) int {
	t.Helper()
	return countKind(eventKinds(t, f.st, f.ctx, f.task.ID), kind)
}

func (f *rebaseFixture) orders(t *testing.T, stage core.Stage) []core.WorkOrder {
	t.Helper()
	all, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(order core.WorkOrder) bool { return order.Stage != stage })
}

func (f *rebaseFixture) riskOrderOf(t *testing.T, head string) (core.RiskOrder, bool) {
	t.Helper()
	orders, err := f.st.ListTaskRiskOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return store.HeadRiskOrderFor(orders, head)
}

// A proven clean rebase merges in the same act: the approval moves to the new
// head with one piece of evidence, no approval goes stale, no review or risk
// order opens, and an enforcing task gets its success status on the new head
// before the merge request.
func TestCleanRebaseMergesWithoutReview(t *testing.T) {
	for _, mode := range []riskpolicy.Mode{"", riskpolicy.ModeRecord, riskpolicy.ModeEnforce} {
		t.Run("mode="+string(mode), func(t *testing.T) {
			f := newRebaseFixture(t, rebaseCase{mode: mode})
			f.pr.HeadSHA = rebasedHead
			if err := f.merge(t); err != nil {
				t.Fatal(err)
			}
			task := f.current(t)
			if task.State != core.TaskMerged || task.ApprovedHeadSHA != rebasedHead || task.ReviewedHeadSHA != rebasedHead || task.ApprovalStale {
				t.Fatalf("task=%+v", task)
			}
			if want := "acme/app " + rebaseCrateBranch + " " + gateHead + "->" + rebasedHead; len(f.proofs) != 1 || f.proofs[0] != want {
				t.Fatalf("proofs=%v, want %q", f.proofs, want)
			}
			skip := lastPayload(t, f.st, f.ctx, task.ID, "review.refresh_skipped")
			if f.count(t, "review.refresh_skipped") != 1 || f.count(t, "approval.stale") != 0 ||
				skip["reason_code"] != store.RefreshReasonCleanRebase || skip["approved_head"] != gateHead || skip["new_head"] != rebasedHead {
				t.Fatalf("skip evidence=%v", skip)
			}
			if _, ok := f.riskOrderOf(t, rebasedHead); ok || len(f.orders(t, core.StageReview)) != 0 {
				t.Fatal("a carried head opened a risk order or a review seat")
			}
			if !slices.Equal(f.merged, []string{rebasedHead}) {
				t.Fatalf("merge requests=%v", f.merged)
			}
			if mode != riskpolicy.ModeEnforce {
				return
			}
			if got := f.policy.states(); !slices.Equal(got, []string{rebasedHead + "=success"}) || !slices.Equal(f.policy.steps, []string{"status:success", "merge"}) {
				t.Fatalf("status writes=%v steps=%v", got, f.policy.steps)
			}
			ratings, err := f.st.ListTaskRiskRatings(f.ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tier, _ := core.RiskTierOf(ratings); tier.Tier != riskpolicy.TierLow {
				t.Fatalf("tier=%q, want low carried", tier.Tier)
			}
		})
	}
}

// Every condition of the exemption is needed. A head that misses one gets its
// ordinary refresh review, and the old approval stops counting.
func TestIneligibleRebaseKeepsRefreshReview(t *testing.T) {
	workflowRule := "schema_version: 1\nrules:\n  - paths: [\"app/**\"]\n    min_tier: low\n    description: app\n    min_human_approvals: 1\n"
	highRule := "schema_version: 1\nrules:\n  - paths: [\"app/**\"]\n    min_tier: high\n    description: app\n"
	for _, tc := range []struct {
		name  string
		setup rebaseCase
		// prepare adjusts the fixture before the new head shows.
		prepare func(*testing.T, *rebaseFixture)
		proofs  int
	}{
		{name: "ordinary base branch", setup: rebaseCase{base: "main"}},
		{name: "unregistered crate-like branch", setup: rebaseCase{base: "crate/unknown"}},
		{name: "retargeted pull request", setup: rebaseCase{retargeted: "main"}},
		{name: "pull request with no known base", prepare: func(_ *testing.T, f *rebaseFixture) { f.pr.BaseRef = "" }},
		{name: "crate read fails", setup: rebaseCase{crateErr: errors.New("crates unavailable")}},
		{name: "heads differ", prepare: func(_ *testing.T, f *rebaseFixture) { f.clean = false }, proofs: 1},
		{name: "proof fails", prepare: func(_ *testing.T, f *rebaseFixture) { f.cleanErr = errors.New("bad gateway") }, proofs: 1},
		{name: "proof and error together", prepare: func(_ *testing.T, f *rebaseFixture) { f.clean, f.cleanErr = true, errors.New("cut short") }, proofs: 1},
		{name: "no proof reader", prepare: func(_ *testing.T, f *rebaseFixture) { f.d.IsCleanBaseRebase = nil }},
		{name: "documentation hold", setup: rebaseCase{documentation: "malformed"}},
		{name: "merge gate on", setup: rebaseCase{mergeApproval: true}},
		{name: "merge gate on under enforce", setup: rebaseCase{mode: riskpolicy.ModeEnforce, mergeApproval: true}},
		{name: "tier needs a person", setup: rebaseCase{mode: riskpolicy.ModeEnforce, mediumHumans: 1}, prepare: func(t *testing.T, f *rebaseFixture) {
			raiseTier(t, f.ctx, f.st, f.task.ID, riskpolicy.TierMedium)
		}},
		// The base branch can bring a new declaration, so the count is the new
		// head's own.
		{name: "path rule needs a person", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule}},
		{name: "untrusted author", setup: rebaseCase{mode: riskpolicy.ModeEnforce}, prepare: func(t *testing.T, f *rebaseFixture) {
			claimImplementation(t, f.st, f.ctx, f.task.ID, "usr-outsider")
			f.d.Cfg.Repos[0].TrustedAuthors = []string{"usr-other"}
		}},
		{name: "tier needs more agent reviews", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: highRule}},
		{name: "path outside the rated change", setup: rebaseCase{mode: riskpolicy.ModeEnforce, ratedPaths: []string{"docs/readme.md"}}},
		// High asks for no risk order, and that is not coverage. The minimum is
		// proven and the reviews suffice, so only the path comparison refuses.
		{name: "path outside the rated change at high", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: highRule, approvedSeats: 2, ratedPaths: []string{"docs/readme.md"}}},
		{name: "path outside the rated change at high with verification", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: highRule, approvedSeats: 2, ratedPaths: []string{"docs/readme.md"}, verify: true}},
		{name: "no completed head rating at high", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: highRule, approvedSeats: 2, unrated: true}},
		{name: "no completed head rating at high with verification", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: highRule, approvedSeats: 2, unrated: true, verify: true}},
		// A failed read rates the head high and hides the rules it missed. The
		// tier requires no person here, the reviews suffice, and every later
		// read and the comparison succeed, so only the evidence check refuses.
		{name: "risk read of the paths fails", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule, approvedSeats: 2}, prepare: failFirstPathRead},
		{name: "risk read of the paths fails with verification", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule, approvedSeats: 2, verify: true}, prepare: failFirstPathRead},
		{name: "risk read of the paths fails with no rule to miss", setup: rebaseCase{mode: riskpolicy.ModeEnforce, approvedSeats: 2}, prepare: failFirstPathRead},
		{name: "every read of the paths fails", setup: rebaseCase{mode: riskpolicy.ModeEnforce, approvedSeats: 2}, prepare: func(_ *testing.T, f *rebaseFixture) {
			f.d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
				return nil, errors.New("bad gateway")
			}
		}},
		{name: "risk read of the declaration fails", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule, approvedSeats: 2}, prepare: failFirstDeclarationRead},
		{name: "risk read of the declaration fails with verification", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule, approvedSeats: 2, verify: true}, prepare: failFirstDeclarationRead},
		{name: "malformed declaration", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: "schema_version: 2\n", approvedSeats: 2}},
		// An earlier attempt recorded the fallback and then stopped. Every read
		// of this attempt succeeds.
		{name: "fallback rating from an earlier attempt", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule, approvedSeats: 2}, prepare: recordFallbackRating},
		{name: "fallback rating from an earlier attempt with verification", setup: rebaseCase{mode: riskpolicy.ModeEnforce, declaration: workflowRule, approvedSeats: 2, verify: true}, prepare: recordFallbackRating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRebaseFixture(t, tc.setup)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			f.pr.HeadSHA = rebasedHead
			var err error
			if tc.setup.mergeApproval {
				_, err = f.d.ReadMergeReadiness(f.ctx, f.current(t))
			} else if err = f.merge(t); err == nil {
				t.Fatal("an unproven head merged")
			} else {
				err = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(f.merged) != 0 || len(f.proofs) != tc.proofs || f.count(t, "review.refresh_skipped") != 0 {
				t.Fatalf("merges=%v proofs=%v skips=%d", f.merged, f.proofs, f.count(t, "review.refresh_skipped"))
			}
			task := f.current(t)
			// A task that needs a person is held before its refresh begins on
			// the automatic path, so drive the refresh itself there.
			if !task.ApprovalStale {
				if rebound, refreshErr := f.d.beginRefreshLocked(f.ctx, task, f.pr, "head-changed", false); refreshErr != nil || rebound {
					t.Fatalf("rebound=%t err=%v", rebound, refreshErr)
				}
				task = f.current(t)
			}
			stage := core.StageReview
			if tc.setup.verify {
				stage = core.StageVerify
			}
			if !task.ApprovalStale || task.RefreshHeadSHA != rebasedHead || task.ApprovedHeadSHA != gateHead || task.RefreshReviewScope != config.RefreshReviewDelta || task.NextStage != stage {
				t.Fatalf("task=%+v, want a delta refresh at %s", task, stage)
			}
			if tc.setup.mode != riskpolicy.ModeEnforce {
				if seats := f.orders(t, core.StageReview); len(seats) != 1 || seats[0].HeadSHA != rebasedHead || seats[0].ReviewKind != "refresh" {
					t.Fatalf("refresh seats=%+v", seats)
				}
				return
			}
			evaluation, evalErr := f.d.EvaluatePolicyAtHead(f.ctx, task, rebasedHead, "")
			if evalErr != nil || evaluation.Met || evaluation.RecordedAgentReviews != 0 || evaluation.Approvals.Status.Recorded != 0 {
				t.Fatalf("unreviewed head evaluation=%+v err=%v", evaluation, evalErr)
			}
			if tc.setup.declaration == highRule && evaluation.Tier != riskpolicy.TierHigh {
				t.Fatalf("tier=%q, want high kept", evaluation.Tier)
			}
			if order, ok := f.riskOrderOf(t, rebasedHead); ok && evaluation.Tier == riskpolicy.TierHigh {
				t.Fatalf("a high tier got risk order %+v", order)
			}
		})
	}
}

// failFirstPathRead fails the changed-path read that rates the new head and
// answers every later one.
func failFirstPathRead(_ *testing.T, f *rebaseFixture) {
	read, reads := f.d.ReviewChangedPaths, 0
	f.d.ReviewChangedPaths = func(ctx context.Context, cfg *config.Config, task core.Task) ([]string, error) {
		if reads++; reads == 1 {
			return nil, errors.New("bad gateway")
		}
		return read(ctx, cfg, task)
	}
}

// failFirstDeclarationRead does the same for the declaration.
func failFirstDeclarationRead(_ *testing.T, f *rebaseFixture) {
	read, reads := f.d.DiscoverRiskDeclaration, 0
	f.d.DiscoverRiskDeclaration = func(ctx context.Context, repo, revision string) riskpolicy.DeclarationInput {
		if reads++; reads == 1 {
			return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationUnavailable, Reason: "bad gateway"}
		}
		return read(ctx, repo, revision)
	}
}

// recordFallbackRating rates the new head high from a failed path read, as an
// attempt that stopped before the refresh began leaves it.
func recordFallbackRating(t *testing.T, f *rebaseFixture) {
	t.Helper()
	rating, created, err := RecordHeadPathRisk(f.ctx, f.st, HeadPathRiskInput{Task: f.task, Repository: "acme/app", BaseSHA: rebaseBaseSHA, HeadSHA: rebasedHead,
		Declaration:  f.d.DiscoverRiskDeclaration,
		ChangedPaths: func(context.Context) ([]string, error) { return nil, errors.New("bad gateway") }})
	if err != nil || !created || rating.Tier != riskpolicy.TierHigh || rating.HumanApprovals != 0 {
		t.Fatalf("fallback rating=%+v created=%t err=%v", rating, created, err)
	}
}

// A high tier still carries when complete evidence gives it: the recorded rules
// match the ones read again, and the approving round holds both reviews.
func TestCleanRebaseCarriesAtAProvenHighTier(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeEnforce, approvedSeats: 2,
		declaration: "schema_version: 1\nrules:\n  - paths: [\"app/**\"]\n    min_tier: high\n    description: app\n"})
	f.pr.HeadSHA = rebasedHead
	if err := f.merge(t); err != nil || !slices.Equal(f.merged, []string{rebasedHead}) || f.count(t, "review.refresh_skipped") != 1 {
		t.Fatalf("err=%v merges=%v skips=%d", err, f.merged, f.count(t, "review.refresh_skipped"))
	}
	if evaluation, err := f.d.EvaluatePolicyAtHead(f.ctx, f.current(t), rebasedHead, ""); err != nil || evaluation.Tier != riskpolicy.TierHigh || !evaluation.Met {
		t.Fatalf("evaluation=%+v err=%v", evaluation, err)
	}
}

// A person's approval of the old head never carries, whatever the proof says.
func TestRebaseClearsRecordedApprovals(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeEnforce, mediumHumans: 1})
	raiseTier(t, f.ctx, f.st, f.task.ID, riskpolicy.TierMedium)
	createReviewRound(t, f.st.mergeIdentityStore.Store, f.ctx, f.task.ID, 2)
	result, err := f.d.RecordApproval(f.ctx, f.current(t), gateOperator, gateHead)
	if err != nil {
		t.Fatalf("approval=%+v err=%v", result, err)
	}
	if status := approvalCount(t, f.d, f.ctx, f.st, f.task.ID); status.Recorded != 1 || status.Remaining != 0 {
		t.Fatalf("approved head status=%+v", status)
	}
	f.pr.HeadSHA = rebasedHead
	if rebound, err := f.d.beginRefreshLocked(f.ctx, f.current(t), f.pr, "head-changed", false); err != nil || rebound {
		t.Fatalf("rebound=%t err=%v", rebound, err)
	}
	if status := approvalCount(t, f.d, f.ctx, f.st, f.task.ID); status.Recorded != 0 || status.Remaining != 1 || len(f.proofs) != 0 {
		t.Fatalf("new head status=%+v proofs=%v", status, f.proofs)
	}
}

// A person's merge act on a carried head records that person's approval at the
// head that lands, not at the head it replaced.
func TestOperatorMergeOfCarriedHeadCreditsThatHead(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeEnforce})
	createReviewRound(t, f.st.mergeIdentityStore.Store, f.ctx, f.task.ID, 2)
	f.pr.HeadSHA = rebasedHead
	if err := f.d.MergeApprovedTask(f.ctx, f.current(t), gateOperator); err != nil {
		t.Fatal(err)
	}
	approvals, err := f.st.ListTaskApprovals(f.ctx, f.task.ID)
	if err != nil || len(approvals) != 1 || approvals[0].HeadSHA != rebasedHead || !slices.Equal(f.merged, []string{rebasedHead}) {
		t.Fatalf("approvals=%+v merges=%v err=%v", approvals, f.merged, err)
	}
}

// A carried head cancels an earlier head's open risk order and gets none, also
// in record mode where the need decision would ask for one.
func TestCleanRebaseLeavesNoOpenRiskOrder(t *testing.T) {
	for _, verify := range []bool{false, true} {
		t.Run(fmt.Sprintf("verify=%t", verify), func(t *testing.T) {
			f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeRecord, verify: verify, ratedPaths: []string{"docs/readme.md"}})
			earlier := f.openRiskOrder(t, "earlier-head", []string{"app/main.go"})
			f.pr.HeadSHA = rebasedHead
			_ = f.merge(t)
			order, err := f.st.GetWorkOrder(f.ctx, earlier.ID)
			if err != nil || order.State != core.WorkOrderCancelled {
				t.Fatalf("earlier risk order=%+v err=%v", order, err)
			}
			if order, ok := f.riskOrderOf(t, rebasedHead); ok {
				t.Fatalf("the carried head got risk order %+v", order)
			}
		})
	}
}

// With verification on, the new head is still verified. The refresh stores the
// exemption for that head, opens one verify order and no risk order, and a
// repeated read changes nothing.
func TestCleanRebaseStillVerifies(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeEnforce, verify: true})
	f.pr.HeadSHA = rebasedHead
	for range 3 {
		if err := f.merge(t); err == nil || len(f.merged) != 0 {
			t.Fatalf("an unverified head merged: %v", f.merged)
		}
	}
	task := f.current(t)
	if task.State != core.TaskQueued || task.NextStage != core.StageVerify || !task.ApprovalStale || task.RefreshBaselineSHA != gateHead || task.RefreshHeadSHA != rebasedHead || task.RefreshReviewScope != config.RefreshReviewNone {
		t.Fatalf("task=%+v", task)
	}
	verify := f.orders(t, core.StageVerify)
	if len(verify) != 1 || verify[0].HeadSHA != rebasedHead || verify[0].BaselineSHA != gateHead || verify[0].ReviewScope != "" {
		t.Fatalf("verify orders=%+v", verify)
	}
	if _, ok := f.riskOrderOf(t, rebasedHead); ok || len(f.proofs) != 1 || f.count(t, "approval.stale") != 1 || f.count(t, "review.refresh_skipped") != 0 {
		t.Fatalf("risk order=%t proofs=%v stale=%d skips=%d", ok, f.proofs, f.count(t, "approval.stale"), f.count(t, "review.refresh_skipped"))
	}
	if row := policyRow(t, f.st, f.ctx, task.ID, rebasedHead); row.Desired != core.PolicyStatusPending {
		t.Fatalf("an unverified head's status row=%+v", row)
	}
}

// A legacy frozen none proves nothing about a head. Without proof, its
// verified refresh stores delta, so verification cannot skip the review.
func TestLegacyNoneNeverStoresTheExemption(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{verify: true, frozen: config.RefreshReviewNone})
	f.clean = false
	f.pr.HeadSHA = rebasedHead
	if err := f.merge(t); err == nil {
		t.Fatal("an unverified head merged")
	}
	if task := f.current(t); task.NextStage != core.StageVerify || task.RefreshReviewScope != config.RefreshReviewDelta {
		t.Fatalf("task=%+v, want a delta refresh", task)
	}
}

// A refresh that an earlier release stored as none, before any proof was
// recorded, dispatches its verification at delta, so the review that follows
// matches the context the verification seals.
func TestLegacyNoneRefreshVerifiesAtDelta(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{verify: true, frozen: config.RefreshReviewNone})
	if _, err := f.st.MarkTaskApprovalStale(f.ctx, f.task.ID, gateHead, rebasedHead, config.RefreshReviewNone, "head-changed"); err != nil {
		t.Fatal(err)
	}
	if err := f.d.transition(f.ctx, f.task.ID, core.TaskRefreshReview, core.StageVerify, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if orders := f.orders(t, core.StageVerify); len(orders) != 1 || orders[0].ReviewScope != config.RefreshReviewDelta || orders[0].BaselineSHA != gateHead || orders[0].HeadSHA != rebasedHead {
		t.Fatalf("verify orders=%+v", orders)
	}
}

// A failed success status holds the merge of a carried head. The next read
// tries again without a second proof or a second piece of evidence.
func TestCleanRebaseHoldsOnUnpublishedStatus(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeEnforce})
	f.policy.fail = githubtrigger.StatusError(502, errors.New("bad gateway"))
	f.pr.HeadSHA = rebasedHead
	if err := f.merge(t); !errors.Is(err, ErrPolicyStatusUnpublished) || len(f.merged) != 0 {
		t.Fatalf("err=%v merges=%v", err, f.merged)
	}
	if task := f.current(t); task.State != core.TaskApproved || task.ApprovedHeadSHA != rebasedHead {
		t.Fatalf("task=%+v", task)
	}
	f.policy.fail = nil
	if err := f.merge(t); err != nil || !slices.Equal(f.merged, []string{rebasedHead}) {
		t.Fatalf("retry err=%v merges=%v", err, f.merged)
	}
	if len(f.proofs) != 1 || f.count(t, "review.refresh_skipped") != 1 {
		t.Fatalf("proofs=%v skips=%d", f.proofs, f.count(t, "review.refresh_skipped"))
	}
}

// A check-status deadline read the checks of the replaced head. The carried head
// needs its own read, and a check pending there keeps its own new deadline.
func TestDeadlineMergeReadsTheCarriedHeadsChecks(t *testing.T) {
	for _, tc := range []struct {
		state  string
		merges int
	}{{githubtrigger.CheckFailed, 0}, {githubtrigger.CheckPending, 0}, {githubtrigger.CheckPassed, 1}} {
		t.Run(tc.state, func(t *testing.T) {
			f := newRebaseFixture(t, rebaseCase{})
			now := time.Now().UTC()
			f.d.Now = func() time.Time { return now }
			event := core.Event{TaskID: f.task.ID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": gateHead, "reason": "pending"})}
			if _, err := f.st.RecordCheckStatusDeadline(f.ctx, f.task.ID, gateHead, now.Add(-time.Minute), event); err != nil {
				t.Fatal(err)
			}
			var reads []string
			f.d.ReadCommitChecks = func(_ context.Context, _, sha string) (githubtrigger.CheckStatus, error) {
				reads = append(reads, sha)
				state := githubtrigger.CheckPassed
				if sha == rebasedHead {
					state = tc.state
				}
				return githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "deploy", State: state}}}, nil
			}
			f.pr.HeadSHA = rebasedHead
			if err := f.d.fireCheckStatusDeadline(f.ctx, f.task.ID, now); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(reads, []string{gateHead, rebasedHead}) || len(f.merged) != tc.merges {
				t.Fatalf("reads=%v merges=%v, want %d merge", reads, f.merged, tc.merges)
			}
			task := f.current(t)
			waiting := task.CheckStatusDeadline != nil && task.CheckStatusDeadline.After(now) && task.CheckStatusDeadlineHead == rebasedHead
			if waiting != (tc.state == githubtrigger.CheckPending) {
				t.Fatalf("deadline=%v head=%s", task.CheckStatusDeadline, task.CheckStatusDeadlineHead)
			}
		})
	}
}

// A second clean rebase carries again: the evidence chain leads back to the
// round that approved the first head.
func TestRepeatedCleanRebasesCarryTheSameRound(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mode: riskpolicy.ModeEnforce})
	f.pr.HeadSHA = rebasedHead
	if readiness, err := f.d.ReadMergeReadiness(f.ctx, f.current(t)); err != nil || readiness.State != "MERGEABLE" || readiness.HeadSHA != rebasedHead {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	f.pr.HeadSHA = rebasedAgainHead
	if err := f.merge(t); err != nil {
		t.Fatal(err)
	}
	if f.count(t, "review.refresh_skipped") != 2 || !slices.Equal(f.merged, []string{rebasedAgainHead}) || !strings.HasSuffix(f.proofs[1], rebasedHead+"->"+rebasedAgainHead) {
		t.Fatalf("skips=%d merges=%v proofs=%v", f.count(t, "review.refresh_skipped"), f.merged, f.proofs)
	}
	if row := policyRow(t, f.st, f.ctx, f.task.ID, rebasedHead); row.Desired != core.PolicyStatusPending {
		t.Fatalf("the replaced head kept row=%+v", row)
	}
}

// The agent review count follows only explicit clean-rebase evidence, through
// an unbroken chain, to the seats of a real approving round.
func TestApprovingAgentReviewsFollowCleanRebaseEvidence(t *testing.T) {
	event := func(kind string, payload any) core.Event {
		return core.Event{Kind: kind, Payload: core.JSONPayload(payload)}
	}
	round := func(head, verdict string, seats int) core.Event {
		reviews := []map[string]any{}
		for range seats {
			reviews = append(reviews, map[string]any{"verdict": verdict, "reviewed_commit_sha": head})
		}
		return event("review.round_completed", map[string]any{"verdict": verdict, "approved_head_sha": head, "reviews": reviews})
	}
	skip := func(reason, from, to string) core.Event {
		return store.RefreshSkippedEvent("test", "task", reason, from, to)
	}
	clean := store.RefreshReasonCleanRebase
	malformed := core.Event{Kind: "review.refresh_skipped", Payload: json.RawMessage(`[]`)}
	bounce := event("pipeline.bounced", map[string]any{})
	for _, tc := range []struct {
		name   string
		events []core.Event
		head   string
		want   int
	}{
		{"reviewed head", []core.Event{round("x1", "approve", 2)}, "x1", 2},
		{"one rebase", []core.Event{round("x1", "approve", 2), skip(clean, "x1", "x2")}, "x2", 2},
		{"two rebases", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2"), skip(clean, "x2", "x3")}, "x3", 1},
		{"replaced head", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2")}, "x1", 0},
		{"middle of the chain", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2"), skip(clean, "x2", "x3")}, "x2", 0},
		{"unrelated head", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2")}, "x9", 0},
		{"broken chain", []core.Event{round("x1", "approve", 1), skip(clean, "x0", "x2")}, "x2", 0},
		{"gap between rebases", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2"), skip(clean, "x5", "x3")}, "x3", 0},
		{"generic skip", []core.Event{round("x1", "approve", 1), skip("clean-update", "x1", "x2")}, "x2", 0},
		{"generic skip inside the chain", []core.Event{round("x1", "approve", 1), skip("clean-update", "x1", "x2"), skip(clean, "x2", "x3")}, "x3", 0},
		{"generic skips back to a carried head", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2"), skip("clean-update", "x2", "x3"), skip("clean-update", "x3", "x2")}, "x2", 0},
		{"generic skip after a reviewed head", []core.Event{round("x1", "approve", 1), skip("clean-update", "x1", "x2")}, "x1", 1},
		{"bounce inside the chain", []core.Event{round("x1", "approve", 1), bounce, skip(clean, "x1", "x2")}, "x2", 0},
		{"bounce after the rebase", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2"), bounce}, "x2", 0},
		{"bounce after a reviewed head", []core.Event{round("x1", "approve", 1), bounce}, "x1", 1},
		{"bounce before the round", []core.Event{bounce, round("x1", "approve", 1), skip(clean, "x1", "x2")}, "x2", 1},
		{"changes requested after the rebase", []core.Event{round("x1", "approve", 1), skip(clean, "x1", "x2"), round("x2", "changes_requested", 1)}, "x2", 0},
		{"no approving round", []core.Event{skip(clean, "x1", "x2")}, "x2", 0},
		{"no approved head named", []core.Event{round("x1", "approve", 1), skip(clean, "", "x2")}, "x2", 0},
		{"malformed evidence", []core.Event{round("x1", "approve", 1), malformed}, "x1", 0},
		{"empty head", []core.Event{round("", "approve", 1)}, "", 0},
	} {
		if got := store.ApprovingAgentReviewsAt(tc.events, tc.head); got != tc.want {
			t.Errorf("%s: reviews at %q = %d, want %d", tc.name, tc.head, got, tc.want)
		}
	}
}

func TestApprovingAgentReviewsAtCarriedSeats(t *testing.T) {
	roundWithCarried := func(head string, reviews []map[string]any, carried []core.CarriedSeatApproval) core.Event {
		return core.Event{
			Kind: "review.round_completed",
			Payload: core.JSONPayload(map[string]any{
				"verdict":           "approve",
				"approved_head_sha": head,
				"reviews":           reviews,
				"carried_seats":     carried,
			}),
		}
	}
	h1 := strings.Repeat("1", 40)
	h2 := strings.Repeat("2", 40)
	ev := roundWithCarried(h2,
		[]map[string]any{{"review_seat": 2, "verdict": "approve", "reviewed_commit_sha": h2}},
		[]core.CarriedSeatApproval{
			{SeatIndex: 1, ApprovedHeadSHA: h1, CarriedFromRound: 1},
			// Invalid/duplicate entries must be ignored.
			{SeatIndex: 0, ApprovedHeadSHA: h1, CarriedFromRound: 1},
			{SeatIndex: 3, ApprovedHeadSHA: "", CarriedFromRound: 1},
			{SeatIndex: 2, ApprovedHeadSHA: h1, CarriedFromRound: 1},
			{SeatIndex: 1, ApprovedHeadSHA: h1, CarriedFromRound: 1},
		},
	)
	if got := store.ApprovingAgentReviewsAt([]core.Event{ev}, h2); got != 2 {
		t.Fatalf("ApprovingAgentReviewsAt with 1 carried + 1 new = %d, want 2", got)
	}

	// Verify EvaluatePolicyAtHead counts the carried seat toward High-tier AgentReviews: 2.
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{
		ID: "carried-policy-task", Workspace: "demo", Repo: "app", Title: "Carried policy",
		Branch: "conveyor/carried-policy-task", BaseBranch: "main", State: core.TaskApproved, ApprovedHeadSHA: h2,
		SetupContract: config.PolicyContract{
			Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()},
			Review: config.ReviewPanel{
				Seats: []config.ReviewSeat{{}, {}},
			},
		},
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	ev.TaskID = task.ID
	if err := st.AppendEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordRiskRating(ctx, core.RiskRating{
		TaskID: task.ID, Key: core.PathRiskKey(h2), Source: core.RiskSourcePathRule, Tier: riskpolicy.TierHigh,
		HeadSHA: h2, BaseSHA: "main", DeclarationState: riskpolicy.DeclarationPresent, Reason: "path rule",
	}); err != nil {
		t.Fatal(err)
	}
	d := New(st, &config.Config{Workspace: "demo"}, nil)
	eval, err := d.EvaluatePolicyAtHead(ctx, task, h2, "")
	if err != nil {
		t.Fatal(err)
	}
	if eval.RequiredAgentReviews != 2 || eval.RecordedAgentReviews != 2 || eval.MissingAgentReviews() != 0 {
		t.Fatalf("policy eval = %+v, want required=2 recorded=2 missing=0", eval)
	}
}

// An approved crate pull request that is strictly behind asks GitHub once per
// head and cooldown, stays pending, and never reaches a merge request or an
// implementer.
func TestBehindCratePullRequestUpdatesItsBranch(t *testing.T) {
	f := newRebaseFixture(t, rebaseCase{mergeableState: "behind"})
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	f.d.Now = func() time.Time { return now }
	pending := func(wantUpdates ...string) {
		t.Helper()
		if err := f.merge(t); !errors.Is(err, ErrMergeReadinessPending) || !retryableMergeError(err) {
			t.Fatalf("err=%v, want pending readiness", err)
		}
		if !slices.Equal(f.updates, wantUpdates) || len(f.merged) != 0 {
			t.Fatalf("updates=%v merges=%v, want %v", f.updates, f.merged, wantUpdates)
		}
	}
	first := "acme/app#7@" + gateHead
	pending(first)
	now = now.Add(branchUpdateCooldownWindow - time.Second)
	pending(first)
	now = now.Add(time.Second)
	pending(first, first)
	if task := f.current(t); task.State != core.TaskApproved || task.ApprovalStale || len(f.orders(t, core.StageImplement)) != 0 || f.count(t, "merge.failed") != 0 || f.count(t, "merge.requested") != 0 {
		t.Fatalf("task=%+v", task)
	}
	// The updated head arrives, still behind: it is a new head with its own
	// request, after its approval carried.
	f.pr.HeadSHA = rebasedHead
	pending(first, first, "acme/app#7@"+rebasedHead)
	f.pr.MergeableState = "clean"
	if err := f.merge(t); err != nil || !slices.Equal(f.merged, []string{rebasedHead}) {
		t.Fatalf("updated head err=%v merges=%v", err, f.merged)
	}
}

// A failed update is recorded and returned. It never falls through to a merge
// request, and it leaves no cooldown behind.
func TestBehindBranchUpdateFailureIsVisible(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		retryable bool
	}{
		{"refused", githubtrigger.StatusError(422, errors.New("expected head sha didn't match")), false},
		{"unavailable", githubtrigger.StatusError(502, errors.New("bad gateway")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRebaseFixture(t, rebaseCase{mergeableState: "behind"})
			f.updateErr = tc.err
			for attempt := 1; attempt <= 2; attempt++ {
				err := f.merge(t)
				if err == nil || errors.Is(err, ErrMergeReadinessPending) || retryableMergeError(err) != tc.retryable || errors.Is(err, errMergeIneligible) == tc.retryable || !MergeRouteRefusal(err) {
					t.Fatalf("err=%v", err)
				}
				if len(f.updates) != attempt || len(f.merged) != 0 || f.count(t, "merge.requested") != 0 || f.count(t, "merge.failed") != attempt {
					t.Fatalf("updates=%v merges=%v failures=%d", f.updates, f.merged, f.count(t, "merge.failed"))
				}
			}
			if payload := lastPayload(t, f.st, f.ctx, f.task.ID, "merge.failed"); payload["reason_code"] != "branch_update_failed" || payload["error"] == "" {
				t.Fatalf("merge.failed=%v", payload)
			}
			if task := f.current(t); task.State != core.TaskApproved {
				t.Fatalf("task=%+v", task)
			}
		})
	}
}

// Only the exact behind state of a mergeable crate pull request asks for an
// update. Every other state and base keeps the route it had.
func TestBranchUpdateKeepsOtherRoutes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   rebaseCase
		prepare func(*rebaseFixture)
		merges  int
	}{
		{name: "clean", setup: rebaseCase{mergeableState: "clean"}, merges: 1},
		{name: "blocked", setup: rebaseCase{mergeableState: "blocked"}, merges: 1},
		{name: "no state", merges: 1},
		{name: "behind an ordinary branch", setup: rebaseCase{mergeableState: "behind", base: "main"}, merges: 1},
		{name: "retargeted off the crate branch", setup: rebaseCase{mergeableState: "behind", retargeted: "main"}, merges: 1},
		{name: "crate read fails", setup: rebaseCase{mergeableState: "behind", crateErr: errors.New("crates unavailable")}},
		{name: "unknown mergeability", setup: rebaseCase{mergeableState: "behind"}, prepare: func(f *rebaseFixture) { f.pr.Mergeable = "UNKNOWN" }},
		{name: "conflicting", setup: rebaseCase{mergeableState: "behind"}, prepare: func(f *rebaseFixture) { f.pr.Mergeable = "CONFLICTING" }},
		{name: "closed", setup: rebaseCase{mergeableState: "behind"}, prepare: func(f *rebaseFixture) { f.pr.State = "closed" }},
		{name: "changed head", setup: rebaseCase{mergeableState: "behind"}, prepare: func(f *rebaseFixture) { f.pr.HeadSHA, f.clean = rebasedHead, false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRebaseFixture(t, tc.setup)
			if tc.prepare != nil {
				tc.prepare(f)
			}
			err := f.merge(t)
			if len(f.updates) != 0 || len(f.merged) != tc.merges || (tc.merges == 1 && err != nil) {
				t.Fatalf("updates=%v merges=%v err=%v", f.updates, f.merged, err)
			}
			if tc.setup.crateErr != nil && !retryableMergeError(err) {
				t.Fatalf("a failed crate read is not retried: %v", err)
			}
		})
	}
}

// The cooldown keeps tasks and heads apart and never outgrows its bound.
func TestBranchUpdateCooldownIsBounded(t *testing.T) {
	var cooldown branchUpdateCooldown
	at := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	key := func(task, head string) branchUpdateKey {
		return branchUpdateKey{workspace: "test", taskID: task, headSHA: head}
	}
	for _, k := range []branchUpdateKey{key("a", "h1"), key("a", "h2"), key("b", "h1"), {workspace: "other", taskID: "a", headSHA: "h1"}} {
		if !cooldown.reserve(k, at) || cooldown.reserve(k, at) {
			t.Fatalf("key %+v is not independent", k)
		}
	}
	for i := range 2 * maxBranchUpdateCooldowns {
		if !cooldown.reserve(key("bulk", fmt.Sprint(i)), at.Add(time.Duration(i)*time.Millisecond)) {
			t.Fatalf("entry %d was held back", i)
		}
	}
	if len(cooldown.asked) != maxBranchUpdateCooldowns {
		t.Fatalf("entries=%d, want %d", len(cooldown.asked), maxBranchUpdateCooldowns)
	}
	// The oldest entries went first, and the newest still hold.
	newest := key("bulk", fmt.Sprint(2*maxBranchUpdateCooldowns-1))
	if cooldown.reserve(newest, at.Add(time.Minute)) || !cooldown.reserve(key("a", "h1"), at.Add(time.Minute)) {
		t.Fatal("the bound dropped the newest entry or kept the oldest")
	}
	cooldown.release(newest)
	if !cooldown.reserve(newest, at.Add(time.Minute)) {
		t.Fatal("a released entry still holds")
	}
}
