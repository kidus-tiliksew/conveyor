package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// ErrConflictFixPending reports a merge or readiness action deferred because a
// queued or claimed conflict-fix implement order owns the task's conflict
// episode. The merge-readiness sweep treats it as ordinary pending work.
var ErrConflictFixPending = errors.New("conflict fix pending")

// ErrPullRequestNotConflicting refuses a conflict fix for a pull request GitHub
// does not report as conflicting (DEC-105(2)).
var ErrPullRequestNotConflicting = errors.New("pull request is not conflicting")

// ErrConflictFixNotDispatched refuses the operator's conflict fix when no order
// was admitted: interrupted review recovery owns the dispatch, and the
// merge.conflict_recovery_blocked event records it. The side-effect lock has
// committed that event by the time a caller sees this error.
var ErrConflictFixNotDispatched = errors.New("conflict fix not dispatched: interrupted review recovery owns conflict dispatch")

type MergeReadiness struct {
	State   string `json:"state"`
	HeadSHA string `json:"head_sha,omitempty"`
	URL     string `json:"url,omitempty"`
	Number  int    `json:"number,omitempty"`
	// KitChanges states why an approved verification kit holds the merge. It
	// comes with the KIT_CHANGE_HELD state.
	KitChanges KitChangeHold `json:"kit_changes,omitzero"`
}

// reviewedHeadReadError reports that the event log could not say which commit
// passed review. The act that asked stops before it writes anything, so it can
// be tried again.
type reviewedHeadReadError struct {
	taskID string
	err    error
}

func (e *reviewedHeadReadError) Error() string {
	return fmt.Sprintf("read the reviewed commit of task %s: %v", e.taskID, e.err)
}
func (e *reviewedHeadReadError) Unwrap() error { return e.err }

// syncReviewPolicyStatusUnlessUnread is syncReviewPolicyStatusAfter for an act
// that ended with err and holds the task side-effect lock. An act that could
// not read the reviewed commit changed nothing, so it queues no status either.
// The same holds for a refusal whose explanation could not be read. A refusal
// that was read in full still evaluates the status.
func (d *Dispatcher) syncReviewPolicyStatusUnlessUnread(ctx context.Context, task core.Task, err error) {
	var unread *reviewedHeadReadError
	if errors.As(err, &unread) {
		return
	}
	var notReady *ErrGateMergeNotReady
	if errors.As(err, &notReady) && notReady.causeErr != nil {
		return
	}
	d.syncReviewPolicyStatusAfter(ctx, task, true)
}

// reviewedHeadFromEvents is the commit the latest recorded review names, or
// empty when no review names one. A failed read is an error, because an empty
// answer would say that nothing was reviewed.
func (d *Dispatcher) reviewedHeadFromEvents(ctx context.Context, taskID string) (string, error) {
	events, err := d.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return "", &reviewedHeadReadError{taskID: taskID, err: err}
	}
	return store.LatestReviewedHead(events), nil
}

// observedMergeExpectedHead is the head an observed forge merge must match.
// Callers decide eligibility; the writer has no state filter. A failed read of
// the reviewed commit is an error, never an ineligible task.
func (d *Dispatcher) observedMergeExpectedHead(ctx context.Context, task core.Task) (string, bool, error) {
	switch task.State {
	case core.TaskApproved:
		if task.ApprovalStale {
			return "", false, nil
		}
		head := task.ApprovedHeadSHA
		if head == "" {
			head = task.ReviewedHeadSHA
		}
		return head, head != "", nil
	case core.TaskAwaiting:
		// Defensive: an awaiting merge gate is not approval for a changed head.
		// Imported or concurrently observed stale state must finish refresh first.
		if task.GateKind != core.GateKindMergeApproval || task.ApprovalStale {
			return "", false, nil
		}
		head := task.ReviewedHeadSHA
		if head == "" {
			var err error
			if head, err = d.reviewedHeadFromEvents(ctx, task.ID); err != nil {
				return "", false, err
			}
		}
		return head, head != "", nil
	default:
		return "", false, nil
	}
}

func forgeMergeReconciled(events []core.Event, repository string, pr github.PullRequest) bool {
	for _, event := range events {
		if event.Kind != "merge.reconciled" {
			continue
		}
		var prior struct {
			Repository string `json:"repository"`
			Number     int    `json:"pull_request"`
			Head       string `json:"head_sha"`
			Merge      string `json:"merge_commit_sha"`
		}
		if json.Unmarshal(event.Payload, &prior) == nil && prior.Repository == repository && prior.Number == pr.Number && prior.Head == pr.HeadSHA && prior.Merge == pr.MergeCommitSHA {
			return true
		}
	}
	return false
}

// forgeMergeConfirmed reports a Conveyor merge.confirmed for this pull request
// at this head; a recorded merge commit must also match. It accepts a merged
// task whose approval moved after Conveyor merged (component-submission-merge
// "Observed merges"; AC-3.5). Dedupe keeps using forgeMergeReconciled only.
func forgeMergeConfirmed(events []core.Event, repository string, pr github.PullRequest) bool {
	for _, event := range events {
		if event.Kind != "merge.confirmed" {
			continue
		}
		var prior struct {
			Repository string `json:"repository"`
			Number     int    `json:"pull_request"`
			Head       string `json:"head_sha"`
			Merge      string `json:"merge_commit_sha"`
		}
		if json.Unmarshal(event.Payload, &prior) == nil && prior.Repository == repository && prior.Number == pr.Number &&
			prior.Head != "" && prior.Head == pr.HeadSHA && (prior.Merge == "" || prior.Merge == pr.MergeCommitSHA) {
			return true
		}
	}
	return false
}

func mergedHeadMismatchRecorded(events []core.Event, pr github.PullRequest) bool {
	for _, event := range events {
		if event.Kind != "merge.failed" {
			continue
		}
		var prior struct {
			Reason string `json:"reason_code"`
			Number int    `json:"pull_request"`
			Merged string `json:"merged_head_sha"`
			Commit string `json:"merge_commit_sha"`
		}
		if json.Unmarshal(event.Payload, &prior) == nil && prior.Reason == "merged_head_mismatch" && prior.Number == pr.Number && prior.Merged == pr.HeadSHA && prior.Commit == pr.MergeCommitSHA {
			return true
		}
	}
	return false
}

// refuseUnrecordedMergeLocked is the first step of a webhook delivery, a
// start-up read, or a timed read that finds a merged pull request. Each looks
// the pull request up by branch name, and GitHub can answer with another one
// from the same branch and commit that landed somewhere else. Only a pull
// request that Conveyor recorded for the task in this repository, from the
// task's current branch, says anything about the task. The head is not compared
// here, so a recorded pull request that merged at another head still records
// its mismatch. A person's read, the ordinary sweep, and a merge act do not
// take this step (readinessReader.needsRecordedPullRequest).
func (d *Dispatcher) refuseUnrecordedMergeLocked(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest) error {
	events, err := d.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return err
	}
	if pr.HeadRef == task.Branch {
		for _, event := range events {
			if event.Kind != "pull_request.opened" {
				continue
			}
			var opened struct {
				Repository string `json:"repository"`
				Number     int    `json:"number"`
			}
			if err := json.Unmarshal(event.Payload, &opened); err != nil {
				return fmt.Errorf("decode recorded pull request: %w", err)
			}
			if opened.Number == pr.Number && (opened.Repository == "" || opened.Repository == githubRepo) {
				return nil
			}
		}
	}
	return ineligibleMerge(fmt.Errorf("merged pull request %s#%d from branch %q is not the recorded pull request of branch %q for task %s", githubRepo, pr.Number, pr.HeadRef, task.Branch, task.ID))
}

// reconcileForgeMergeLocked records an observed forge merge. The caller holds
// the task side-effect lock, pr.Merged is true, and the task is not merged.
// A match confirms the merge. A mismatch records drift and leaves the state.
func (d *Dispatcher) reconcileForgeMergeLocked(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest, expectedHead, result string) (bool, error) {
	if expectedHead != "" && expectedHead == pr.HeadSHA {
		events, err := d.Store.ListCompactEvents(ctx, task.ID)
		if err != nil {
			return false, err
		}
		// An enforcing task's requirements are evaluated at the merged head
		// before any credit. Unmet, the merge completes as a recovery that
		// credits no approval and no intervention.merge, and the completing
		// transaction records the bypass (req-risk-based-review AC-10.3;
		// component-submission-merge invariant 66).
		bypass, err := d.observedMergeBypass(ctx, task, githubRepo, pr, events)
		if err != nil {
			return false, err
		}
		// A pending one-act request at this head is the operator's merge, not a
		// merge outside Conveyor: it completes through intervention.merge and
		// writes no merge.reconciled or merge.recover (DEC-64(7)).
		if bypass == nil {
			if credited, creditErr := d.creditPendingGateMergeLocked(ctx, task, githubRepo, pr, events); creditErr != nil || credited {
				return credited, creditErr
			}
		}
		if err := d.recoverCheckOverrideLocked(ctx, task, pr.HeadSHA, events); err != nil {
			return false, err
		}
		if !forgeMergeReconciled(events, githubRepo, pr) {
			payload := map[string]any{
				"repository": githubRepo, "pull_request": pr.Number, "url": pr.URL,
				"base_sha": pr.BaseSHA, "head_sha": pr.HeadSHA, "result": result,
				"merged_by": pr.MergedBy, "merge_commit_sha": pr.MergeCommitSHA,
				"factory_review_validated": true,
				"reviewed_head_sha":        task.ReviewedHeadSHA, "approved_head_sha": task.ApprovedHeadSHA,
			}
			if err := d.Store.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.reconciled", Payload: core.JSONPayload(payload)}); err != nil {
				return false, err
			}
		}
		d.observeConfirmedMerge(ctx, task, githubRepo, pr, "merge.reconciled")
		// An approved task's pending operator merge that the forge landed
		// credits that person's final approval with the completion
		// (req-risk-based-review AC-8.7).
		var final *core.TaskApproval
		if task.State == core.TaskApproved && bypass == nil {
			if final, err = d.pendingFinalApproval(ctx, task, pendingOperatorMergeRequest(events, pr.HeadSHA), pr.HeadSHA); err != nil {
				return false, err
			}
		}
		if err := d.confirmTaskMergedWith(ctx, task.ID, final, bypass); err != nil {
			return false, err
		}
		return true, nil
	}
	events, err := d.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return false, err
	}
	if mergedHeadMismatchRecorded(events, pr) {
		return false, nil
	}
	mismatch := fmt.Sprintf("pull request %s#%d merged at %s, which does not match expected head %s", githubRepo, pr.Number, pr.HeadSHA, expectedHead)
	payload := map[string]any{
		"reason_code": "merged_head_mismatch", "forge_error_category": "merged_head_mismatch",
		"pull_request": pr.Number, "url": pr.URL,
		"merged_head_sha": pr.HeadSHA, "expected_head_sha": expectedHead,
		"merge_commit_sha": pr.MergeCommitSHA, "merged_by": pr.MergedBy,
		"error": mismatch,
	}
	if err := d.Store.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.failed", Payload: core.JSONPayload(payload)}); err != nil {
		return false, err
	}
	return false, nil
}

func (d *Dispatcher) refreshScope(task core.Task, conflict bool) string {
	scope := task.SetupContract.RefreshReview
	if scope == "" {
		scope = config.RefreshReviewDelta
	}
	if conflict && scope == config.RefreshReviewNone {
		scope = config.RefreshReviewDelta
	}
	return scope
}

// Refresh admission is rebuilt from the observed PR's base declaration and
// current body/diff, never copied from the previously reviewed head.
func (d *Dispatcher) refreshDocumentationEvidence(ctx context.Context, cfg *config.Config, task core.Task, observed github.PullRequest) (*core.DocumentationGateEvidence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok {
		return nil, fmt.Errorf("repository %q is not configured", task.Repo)
	}
	if repo.GitHub == "" {
		return nil, nil
	}
	if d.DiscoverDocumentationPolicy == nil {
		return nil, nil
	}
	declaration := d.DiscoverDocumentationPolicy(ctx, repo.GitHub, observed.BaseSHA)
	evidence := core.DocumentationGateEvidence{
		TaskID: task.ID, HeadSHA: observed.HeadSHA, BaseSHA: observed.BaseSHA,
		PolicyJSON: json.RawMessage("null"), ChangedPaths: []string{},
		MatchedPaths: []string{}, AffectedDocuments: []string{},
	}
	failed := func(status string, err error) (*core.DocumentationGateEvidence, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		evidence.Status, evidence.RefusalReason = status, err.Error()
		return &evidence, nil
	}
	switch declaration.State {
	case "", "absent":
		// Only a proven absence means that the repository has no rules. An
		// unknown state is a failed read, so it holds below as unavailable.
		return nil, ctx.Err()
	case "present":
		if declaration.Policy == nil || declaration.Revision != observed.BaseSHA {
			return failed("unavailable", fmt.Errorf("documentation refresh declaration revision mismatch"))
		}
	case "malformed":
		return failed("refused", fmt.Errorf("documentation refresh declaration malformed at base %s", observed.BaseSHA))
	default:
		return failed("unavailable", fmt.Errorf("documentation refresh declaration %s at base %s", declaration.State, observed.BaseSHA))
	}
	policyJSON, err := json.Marshal(declaration.Policy)
	if err != nil {
		return failed("unavailable", err)
	}
	evidence.PolicyJSON = policyJSON
	if d.SubmissionPR == nil {
		return failed("unavailable", fmt.Errorf("documentation refresh pull request reader is unavailable"))
	}
	var target github.SubmissionPullRequest
	for attempt := range 3 {
		target, err = d.SubmissionPR(ctx, repo.GitHub, task.Branch)
		startupPRRunFrom(ctx).noteLimit(err)
		if err == nil || !github.IsTransientReadError(err) || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	if err != nil {
		return failed("unavailable", fmt.Errorf("read documentation refresh pull request: %w", err))
	}
	if target.Number != observed.Number || target.Head.SHA != observed.HeadSHA ||
		target.Head.Ref != task.Branch || target.Base.Ref != task.BaseBranch || target.Base.SHA != observed.BaseSHA {
		return failed("unavailable", fmt.Errorf("documentation refresh pull request changed before admission"))
	}
	comparison := task
	comparison.ReviewedHeadSHA, comparison.BaseBranch = observed.HeadSHA, observed.BaseSHA
	changedPaths := d.ReviewChangedPaths
	if changedPaths == nil {
		changedPaths = ReviewBranchChangedPaths
	}
	paths, err := changedPaths(ctx, cfg, comparison)
	startupPRRunFrom(ctx).noteLimit(err)
	if err != nil {
		return failed("unavailable", fmt.Errorf("resolve documentation refresh changed paths: %w", err))
	}
	evidence.ChangedPaths = paths
	evidence.AgentAuthoredBody = github.AgentAuthoredPullRequestBody(target.Body)
	evidence, err = store.NormalizeDocumentationGateEvidence(ctx, evidence)
	if err != nil {
		return failed("refused", fmt.Errorf("documentation refresh refused: %w", err))
	}
	return &evidence, nil
}

// cleanRebaseCarries decides whether observed's head needs no new review: it
// replaces the approved head of a crate-branch task, carries exactly the same
// change, and needs no person's approval (req-review-gates-evidence AC-4.4;
// req-risk-based-review AC-5.9, AC-8.9). The caller has already recorded the
// new head's path minimums, so the requirements read here are the ones that
// hold at that head.
//
// The answer is about this one pair of heads and is never a task setting. A
// failed read, like a failed proof, answers false, and the refresh then
// reviews the head as usual. Only a cancelled context is an error.
func (d *Dispatcher) cleanRebaseCarries(ctx context.Context, cfg *config.Config, task core.Task, observed github.PullRequest, rated refreshPathRead) (bool, error) {
	// The approval must stand now. A stale approval has a refresh or a fix in
	// progress, which decides its own head.
	if task.State != core.TaskApproved || task.ApprovalStale || task.ApprovedHeadSHA == "" || observed.Mergeable != "MERGEABLE" {
		return false, nil
	}
	// A merge gate that is on always requires one person (REQ-8).
	if task.MergeApproval || d.IsCleanBaseRebase == nil {
		return false, nil
	}
	denied := func(step string, err error) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		log.Printf("[task %s] clean-rebase check of head %s: %s: %v", task.ID, observed.HeadSHA, step, err)
		return false, nil
	}
	crate, err := d.targetsCrateBranch(ctx, task, observed)
	if err != nil {
		return denied("read crate branches", err)
	}
	repo, ok := cfg.Repo(task.Repo)
	if !crate || !ok || repo.GitHub == "" {
		return false, nil
	}
	if task.SetupContract.Risk.Enforcing() {
		carries, err := d.enforcedReviewCarries(ctx, cfg, task, repo.GitHub, observed, rated)
		if err != nil {
			return denied("read risk requirements", err)
		}
		if !carries {
			return false, nil
		}
	}
	clean, err := d.IsCleanBaseRebase(ctx, repo.GitHub, task.BaseBranch, task.ApprovedHeadSHA, observed.HeadSHA)
	startupPRRunFrom(ctx).noteLimit(err)
	if err != nil {
		return denied("compare heads", err)
	}
	return clean, nil
}

// enforcedReviewCarries reports whether an enforcing task's requirements at
// the new head are already met by the reviews of its approved head: no person
// is required, the approving round holds enough agent reviews, and the risk
// order that rated the task covers every changed path. It reads the required
// count and not the remaining one, so approvals already recorded never stand
// in for a requirement (req-risk-based-review REQ-8, AC-5.9, AC-8.6, AC-8.9).
// The path rules behind that count must rest on complete reads at every tier
// (headPathMinimumProven).
func (d *Dispatcher) enforcedReviewCarries(ctx context.Context, cfg *config.Config, task core.Task, githubRepo string, observed github.PullRequest, rated refreshPathRead) (bool, error) {
	// The path rules in effect are the latest rated head's, so that head must
	// be the new one. A branch that returned to a head rated earlier is not.
	ratings, err := d.Store.ListTaskRiskRatings(ctx, task.ID)
	if err != nil {
		return false, err
	}
	if ratedHead(ratings) != observed.HeadSHA {
		return false, nil
	}
	atNew, err := d.EvaluatePolicyAtHead(ctx, task, observed.HeadSHA, "")
	if err != nil {
		return false, err
	}
	if atNew.Approvals.Status.Required != 0 || !atNew.Approvals.Status.Satisfied {
		return false, nil
	}
	events, err := d.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return false, err
	}
	if store.ApprovingAgentReviewsAt(events, task.ApprovedHeadSHA) < atNew.RequiredAgentReviews {
		return false, nil
	}
	paths := rated.paths
	if !rated.read {
		if paths, err = d.refreshChangedPaths(ctx, cfg, task, observed); err != nil {
			return false, err
		}
	}
	if !d.headPathMinimumProven(ctx, githubRepo, observed, ratings, paths) {
		return false, nil
	}
	orders, err := d.Store.ListTaskRiskOrders(ctx, task.ID)
	if err != nil {
		return false, err
	}
	return completedHeadRatingCovers(orders, paths), nil
}

// completedHeadRatingCovers reports whether the task's latest completed head
// risk order rated every one of paths (req-risk-based-review AC-5.9). It
// compares the paths itself at every tier: riskpolicy.NeedsRiskOrder answers
// no at high before it compares any path, because a high tier asks for no
// order (AC-12.3), and that no is not proof of coverage. A task with no
// completed head risk order has no coverage.
func completedHeadRatingCovers(orders []core.RiskOrder, paths []string) bool {
	covered := store.LatestCompletedHeadRiskPaths(orders)
	if covered == nil {
		return false
	}
	for _, path := range paths {
		if !slices.Contains(*covered, path) {
			return false
		}
	}
	return true
}

// headPathMinimumProven reports whether the recorded path rating of observed's
// head states what its complete evidence gives. A rating whose changed paths
// or declaration could not be read is high with the rules it missed left out,
// so a person that a missed rule requires does not show in it. Nothing in the
// record says that a read failed, and a later attempt reuses the record. So
// the minimum is calculated again here, from the complete paths and a new read
// of the declaration at the observed base, and the record must match it in
// tier, human approvals, and matched rules. A fallback never does: high from
// complete evidence always names the declared rule that set it
// (req-risk-based-review AC-3.5, AC-5.4, REQ-8; component-risk-review
// invariant 7).
func (d *Dispatcher) headPathMinimumProven(ctx context.Context, githubRepo string, observed github.PullRequest, ratings []core.RiskRating, paths []string) bool {
	if d.DiscoverRiskDeclaration == nil || observed.BaseSHA == "" {
		return false
	}
	minimum := riskpolicy.PathMinimums(riskpolicy.PathInput{
		Declaration:  d.DiscoverRiskDeclaration(ctx, githubRepo, observed.BaseSHA),
		ChangedPaths: paths, ChangedPathsComplete: true,
	})
	if len(minimum.Reasons) != 0 {
		return false
	}
	key := core.PathRiskKey(observed.HeadSHA)
	for _, rating := range ratings {
		if rating.Key == key {
			return rating.Tier == minimum.Tier && rating.HumanApprovals == minimum.HumanApprovals &&
				slices.EqualFunc(rating.MatchedRules, minimum.Matches, func(a, b riskpolicy.RuleMatch) bool { return reflect.DeepEqual(a, b) })
		}
	}
	return false
}

// targetsCrateBranch reports whether pr merges into the task's base branch and
// that branch is the configured branch of an open or closed crate. A crate can
// name any branch, so the name's form says nothing (req-crates AC-7.1;
// component-crates invariant 41). A pull request that a person retargeted on
// GitHub, or whose base is unknown, does not: what holds against the crate
// branch says nothing about another base.
func (d *Dispatcher) targetsCrateBranch(ctx context.Context, task core.Task, pr github.PullRequest) (bool, error) {
	if task.BaseBranch == "" || pr.BaseRef != task.BaseBranch {
		return false, nil
	}
	crates, ok := d.Store.(store.CrateStore)
	if !ok {
		return false, errors.New("the store cannot read crate branches")
	}
	return crates.IsCrateBranch(ctx, task.BaseBranch)
}

// beginRefreshLocked answers a head that replaced the approved one. It starts
// refresh review or verification of the new head, or rebinds the approval to
// it directly. rebound is true only when a proven clean rebase rebound the
// approval: the task is then approved at observed's head, and the caller can
// go on with it.
func (d *Dispatcher) beginRefreshLocked(ctx context.Context, task core.Task, observed github.PullRequest, reason string, conflict bool) (rebound bool, err error) {
	rebound, _, err = d.beginRefreshOutcomeLocked(ctx, task, observed, reason, conflict)
	return rebound, err
}

// beginRefreshOutcomeLocked is beginRefreshLocked that also reports what a
// refresh of a task waiting at the merge_approval gate did. At the gate the
// baseline is the reviewed head the gate offered, no conflict fix starts,
// and no approval is recorded or bound (req-review-gates-evidence AC-4.7;
// DEC-185(3); DEC-64(4)).
func (d *Dispatcher) beginRefreshOutcomeLocked(ctx context.Context, task core.Task, observed github.PullRequest, reason string, conflict bool) (rebound bool, outcome GateRefreshOutcome, err error) {
	atGate := store.AtMergeApprovalGate(task)
	gateHead := ""
	if atGate {
		// Read before the policy status is scheduled: a failed read starts no
		// refresh, so there is nothing to evaluate again.
		if gateHead, err = d.gateReviewedHead(ctx, task); err != nil {
			return false, "", err
		}
	}
	// A refresh rates the new head and stales the old approval, so the
	// policy status of both heads is evaluated again (req-risk-based-review
	// AC-10.1).
	defer d.syncReviewPolicyStatusAfter(ctx, task, true)
	newHead := observed.HeadSHA
	baseline := task.ApprovedHeadSHA
	if baseline == "" {
		baseline = task.ReviewedHeadSHA
	}
	if atGate {
		baseline, conflict = gateHead, false
	}
	if baseline == "" || newHead == "" || baseline == newHead {
		return false, "", fmt.Errorf("task %s requires distinct approved and current heads for refresh", task.ID)
	}
	scope := d.refreshScope(task, conflict)
	// A refresh already engaged for this exact head pair must not be
	// re-marked, whatever its scope: a raised, exempted, or cleared scope
	// differs from the frozen one. Every re-mark re-runs the recover
	// transition, demoting a task whose refresh round may hold a claimed,
	// deliberating seat — observed live as a once-per-poll demotion loop that
	// no completed verdict could survive. The store repeats this guard
	// atomically for concurrent observers; only a changed head pair or a
	// rebound approval starts a new episode.
	if task.ApprovalStale && task.RefreshBaselineSHA == baseline && task.RefreshHeadSHA == newHead {
		return false, "", nil
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return false, "", err
	}
	if task.SetupContract.HasFrozenPolicy() {
		cfg = cfg.WithPolicy(task.SetupContract)
	}
	evidence, err := d.refreshDocumentationEvidence(ctx, cfg, task, observed)
	if err != nil {
		return false, "", err
	}
	documentationHold := evidence != nil && evidence.Status != ""
	if evidence != nil {
		if documentationHold && scope == config.RefreshReviewNone {
			scope = config.RefreshReviewDelta
		}
		if err := d.Store.RecordDocumentationGateEvidence(ctx, *evidence); err != nil {
			return false, "", err
		}
	}
	// The refresh head's path minimums are recorded before its approval is
	// marked stale and its refresh is dispatched or skipped
	// (req-risk-based-review AC-5.1).
	rated, err := d.recordRefreshPathRisk(ctx, cfg, task, observed)
	if err != nil {
		return false, "", err
	}
	carried := false
	if !conflict && !documentationHold && !atGate {
		if carried, err = d.cleanRebaseCarries(ctx, cfg, task, observed, rated); err != nil {
			return false, "", err
		}
	}
	// A refresh that reviews the head creates its risk order, and cancels
	// earlier heads' open risk orders, before its approval is marked stale
	// and its round is dispatched. Creation replays by subject, so a retry
	// after a later failure finds the same order (component-submission-merge
	// invariant 69; req-risk-based-review AC-5.8, AC-5.11).
	skipped := false
	if carried {
		// The stale record names the proof in its reason. A verified refresh
		// rebinds the approval only with that record and the none scope.
		scope, reason = config.RefreshReviewNone, store.RefreshReasonCleanRebase
		if err = d.cancelEarlierHeadRiskOrders(ctx, cfg, task, observed); err != nil {
			return false, "", err
		}
		if !task.SetupContract.VerifyStage {
			// One store act rebinds the approval and records the evidence, so a
			// failure leaves the old approval for the next read to try again.
			if err = d.Store.SkipTaskRefresh(ctx, task.ID, newHead, store.RefreshReasonCleanRebase); err != nil {
				return false, "", err
			}
			return true, "", nil
		}
	} else {
		if scope == config.RefreshReviewNone && task.SetupContract.VerifyStage {
			// A legacy frozen none is a policy value and proves nothing about
			// this head, so its verified refresh still gets a delta review.
			scope = config.RefreshReviewDelta
		}
		skipped = scope == config.RefreshReviewNone && !conflict
		if !skipped {
			if err = d.ensureRefreshHeadRiskOrder(ctx, cfg, task, observed, rated); err != nil {
				return false, "", err
			}
		}
	}
	if atGate {
		outcome, err = d.beginGateRefreshLocked(ctx, cfg, task, observed, rated, taskops.GateRefresh{Baseline: baseline, Head: newHead, Scope: scope, Reason: reason}, skipped)
		return false, outcome, err
	}
	created, err := d.Store.MarkTaskApprovalStale(ctx, task.ID, baseline, newHead, scope, reason)
	if err != nil {
		return false, "", err
	}
	if !created {
		return false, "", nil
	}
	if skipped {
		return false, "", d.Store.SkipTaskRefresh(ctx, task.ID, newHead, "clean-update")
	}
	command := core.TaskRefreshReview
	if task.State != core.TaskApproved {
		command = core.TaskRecoverRefresh
	}
	nextStage := core.StageReview
	if task.SetupContract.VerifyStage {
		nextStage = core.StageVerify
	}
	if err := d.transition(ctx, task.ID, command, nextStage, ""); err != nil {
		return false, "", err
	}
	current, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return false, "", err
	}
	if current.NextStage == core.StageVerify {
		// Readiness has just observed this head and holds the task lock, so
		// the pre-dispatch base check is skipped here.
		return false, "", d.dispatchSnapshot(ctx, current, false)
	}
	return false, "", d.createReviewRound(ctx, cfg, current, cfg.Routing.Stages[string(core.StageReview)])
}

// ReadMergeReadiness resolves the gate-facing PR state with bounded backoff.
// UNKNOWN is an ordinary pending result and never creates merge.failed noise.
func (d *Dispatcher) ReadMergeReadiness(ctx context.Context, task core.Task) (MergeReadiness, error) {
	var result MergeReadiness
	err := d.withTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		var lockedErr error
		result, lockedErr = d.readMergeReadinessLocked(lockedCtx, task, readByPerson)
		d.syncReviewPolicyStatusUnlessUnread(lockedCtx, task, lockedErr)
		return lockedErr
	})
	return result, err
}

// readinessReader names who reads a task's pull request to learn whether it
// merged or can merge. The zero value names nobody and is refused, so a caller
// that forgets its origin fails instead of getting a looser rule.
type readinessReader int

const (
	// readByPerson is the public read of a person who opens the task.
	readByPerson readinessReader = iota + 1
	// readBySweep is the ordinary sweep, ReconcileMergeReadiness.
	readBySweep
	// readByStartup is the sweep of a start or a workspace restore.
	readByStartup
	// readByTimer is the sweep of the timed GitHub fallback.
	readByTimer
	// readByDelivery is a check delivery or a push to the base branch.
	readByDelivery
	// readByAct is a merge act: an operator's merge, the automatic merge after
	// a review, its retry, or its check-status deadline.
	readByAct
)

// validate refuses a reader that names no known origin.
func (r readinessReader) validate() error {
	if r < readByPerson || r > readByAct {
		return fmt.Errorf("merge readiness reader %d names no known origin", int(r))
	}
	return nil
}

// needsRecordedPullRequest reports whether the reader completes a task only
// from the pull request that Conveyor recorded for it. These readers find the
// pull request by branch name with nobody watching the answer.
func (r readinessReader) needsRecordedPullRequest() bool {
	return r == readByDelivery || r == readByStartup || r == readByTimer
}

// unrecordedMergeReadError marks a start-up or timed read that could not tie a
// merged pull request to the task. Such a read writes nothing, so the merge
// path skips the policy status that follows every other outcome.
type unrecordedMergeReadError struct{ err error }

func (e *unrecordedMergeReadError) Error() string { return e.err.Error() }
func (e *unrecordedMergeReadError) Unwrap() error { return e.err }

// refuseUnrecordedReadLocked is the check that a start-up or timed read makes
// before it leaves early on a merged pull request, for example because the
// approval is stale. Another pull request says nothing about the task whatever
// its approval says, so such a read ends with its log line and must not pass
// for progress of the task. Every other reader keeps the early answer.
func (d *Dispatcher) refuseUnrecordedReadLocked(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest, reader readinessReader) error {
	if reader != readByStartup && reader != readByTimer {
		return nil
	}
	if err := d.refuseUnrecordedMergeLocked(ctx, task, githubRepo, pr); err != nil {
		return &unrecordedMergeReadError{err: err}
	}
	return nil
}

// readMergeReadinessLocked reads one task's pull request and acts on the
// answer. A read that no person asked for is a background read: the gate-on
// sweep, a check delivery and a push to the base branch. Both reads complete
// a merge that already happened, and both start the conflict fix of an
// approved task, because a conflict needs an agent whoever finds it. Past
// that they differ:
//
//   - A task waiting at merge_approval gets the gate step from a background
//     read (refreshMovedGateHeadLocked) and a side-effect-free peek from a
//     person's read. Neither starts a conflict fix there.
//   - A background read acts on an unmerged task only while the task loaded
//     here is approved with its merge gate on and has a recorded approved
//     commit. It never starts the refresh of a moved head and never binds an
//     approval, because a person decides that merge.
//   - A delivery, a start-up read, and a timed read complete only a merge of
//     the pull request that Conveyor recorded for the task
//     (refuseUnrecordedMergeLocked).
func (d *Dispatcher) readMergeReadinessLocked(ctx context.Context, task core.Task, reader readinessReader) (MergeReadiness, error) {
	var result MergeReadiness
	if err := reader.validate(); err != nil {
		return result, err
	}
	background := reader != readByPerson
	current, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return result, err
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return result, err
	}
	repo, ok := cfg.Repo(current.Repo)
	if !ok || repo.GitHub == "" {
		return result, fmt.Errorf("repository %q does not configure GitHub", current.Repo)
	}
	var pr github.PullRequest
	if startupPRRunFrom(ctx) != nil {
		// A start asks GitHub about each task once, so UNKNOWN stays pending
		// here without another read.
		pr, err = d.observePullRequestMergeability(ctx, current.ID, repo.GitHub, current.Branch, 1)
	} else {
		pr, err = d.readPullRequestMergeability(ctx, repo.GitHub, current.Branch)
	}
	if err != nil {
		return result, err
	}
	result = MergeReadiness{State: pr.Mergeable, HeadSHA: pr.HeadSHA, URL: pr.URL, Number: pr.Number}
	if pr.Merged {
		if current.State == core.TaskMerged {
			result.State = "MERGED"
			return result, nil
		}
		if pr.MergeCommitSHA == "" {
			result.State = "UNKNOWN"
			return result, d.refuseUnrecordedReadLocked(ctx, current, repo.GitHub, pr, reader)
		}
		head, eligible, headErr := d.observedMergeExpectedHead(ctx, current)
		if headErr != nil {
			return MergeReadiness{}, headErr
		}
		if !eligible {
			result.State = "MERGED_HEAD_MISMATCH"
			return result, d.refuseUnrecordedReadLocked(ctx, current, repo.GitHub, pr, reader)
		}
		if reader.needsRecordedPullRequest() {
			if err = d.refuseUnrecordedMergeLocked(ctx, current, repo.GitHub, pr); err != nil {
				return result, err
			}
		}
		matched, matchErr := d.reconcileForgeMergeLocked(ctx, current, repo.GitHub, pr, head, "merged_outside_conveyor")
		if matchErr != nil {
			return MergeReadiness{}, matchErr
		}
		if matched {
			result.State = "MERGED"
		} else {
			result.State = "MERGED_HEAD_MISMATCH"
		}
		return result, nil
	}
	// A merge_approval gate answers the side-effect-free peek, which offers
	// the one-act merge only at MERGEABLE (DEC-64(2,3)).
	if !background && current.State == core.TaskAwaiting && current.GateKind == core.GateKindMergeApproval {
		state, kits, err := d.peekGateMergeReadinessLocked(ctx, current, pr)
		if err != nil {
			return MergeReadiness{}, err
		}
		if result.State = state; kits != nil {
			result.KitChanges = kits.hold()
		}
		return result, nil
	}
	// A task waiting for a person starts no conflict fix and binds no
	// approval: either one would act on an approval the person never gave. A
	// background read still applies the one gate step, which starts the
	// refresh of a moved head and records no approval.
	if current.State == core.TaskAwaiting {
		if background {
			_, err = d.refreshMovedGateHeadLocked(ctx, current, pr)
		}
		return result, err
	}
	// The caller listed the task before it took the lock, so only the task
	// loaded here decides whether a background read can write. An old row
	// approved without a recorded commit also stays as it is: the fix needs
	// an approved commit to start from, and this read must not choose one.
	if background && (current.State != core.TaskApproved || !current.MergeApproval || current.ApprovedHeadSHA == "") {
		return result, nil
	}
	// The caller can hold a task that a person's rejection of its kit change
	// has sent back since. Its old review approves nothing, so this read
	// starts no refresh and no conflict fix beside the agent's correction.
	if current.State != core.TaskApproved {
		rejected, err := d.kitRejectionStands(ctx, current.ID)
		if err != nil || rejected {
			return result, err
		}
	}
	// A queued or claimed conflict-fix order owns the conflict episode and its
	// refresh: readiness stays pending and mutates nothing until the order's
	// own submission (component-work-orders).
	if _, pending, pendingErr := d.activeImplementationWorkOrder(ctx, current.ID, "merge-conflict"); pendingErr != nil {
		return result, pendingErr
	} else if pending {
		result.State = "UNKNOWN"
		return result, nil
	}
	approved := current.ApprovedHeadSHA
	if approved == "" {
		approved = current.ReviewedHeadSHA
	}
	if result.State == "UNKNOWN" {
		return result, nil
	}
	if result.State == "CONFLICTING" {
		if err = d.recordMergeConflictBlocked(ctx, current, approved, pr.HeadSHA, "merge-conflict"); err != nil {
			return result, err
		}
		// Gate-on and gate-off both dispatch. This read never requests a merge.
		_, err = d.dispatchConflictFixLocked(ctx, current, pr, cfg, false, "")
		return result, err
	}
	if err = d.clearMergeConflictEpisode(ctx, current, result.State, pr.HeadSHA); err != nil {
		return result, err
	}
	// The episode ends above on every read, or a retry budget that a
	// background read spent would hold back the fix of a later conflict. The
	// refresh of a moved head waits for a person's read or merge act.
	if background {
		return result, nil
	}
	if approved != "" && pr.HeadSHA != "" && approved != pr.HeadSHA {
		rebound, refreshErr := d.beginRefreshLocked(ctx, current, pr, "head-changed", false)
		if refreshErr != nil {
			return result, refreshErr
		}
		if !rebound {
			result.State = "STALE"
			return result, nil
		}
	}
	if result.State == "MERGEABLE" {
		changes, err := d.kitChanges(ctx, current, repo.GitHub, pr)
		if err != nil {
			return MergeReadiness{}, err
		}
		// The task's next action reads this record, so it agrees with the
		// readiness that the same page shows.
		unread, err := d.recordKitChanges(ctx, changes)
		if err == nil && unread {
			err = d.retryHiddenKitChange(ctx, current, changes)
		}
		if err != nil {
			return MergeReadiness{}, err
		}
		if changes.Held() {
			result.State, result.KitChanges = MergeReadinessKitChanges, changes.hold()
		}
	}
	return result, nil
}

// readPullRequestMergeability reads the branch pull request through the App at
// most three times, waiting 100ms then 200ms while GitHub still computes
// mergeability. A forge error is returned with its category; an answer that is
// still UNKNOWN after the third read is returned as is (component-submission-merge).
func (d *Dispatcher) readPullRequestMergeability(ctx context.Context, githubRepo, branch string) (github.PullRequest, error) {
	return d.observePullRequestMergeability(ctx, "", githubRepo, branch, 3)
}

// observePullRequestMergeability reads the branch pull request at most attempts
// times. taskID names the task a start-up read counts for; it is empty for a
// caller that has no start-up record.
func (d *Dispatcher) observePullRequestMergeability(ctx context.Context, taskID, githubRepo, branch string, attempts int) (github.PullRequest, error) {
	var pr github.PullRequest
	var err error
	for attempt, delay := 0, 100*time.Millisecond; attempt < attempts; attempt, delay = attempt+1, delay*2 {
		pr, err = d.observePullRequest(ctx, taskID, githubRepo, branch)
		if err != nil {
			if category := github.ErrorCategory(err); category != "" {
				return github.PullRequest{}, fmt.Errorf("%s: %w", category, err)
			}
			return github.PullRequest{}, err
		}
		if pr.Merged || pr.Mergeable != "UNKNOWN" {
			break
		}
		if attempt < attempts-1 {
			select {
			case <-ctx.Done():
				return github.PullRequest{}, ctx.Err()
			case <-time.After(delay):
			}
		}
	}
	return pr, nil
}

// observePullRequest makes one read of a task's pull request to learn where it
// stands. Inside a start-up pass that read is the task's only one, so the
// start-up record takes the task and the outcome. The read that confirms a
// requested merge does not come through here.
func (d *Dispatcher) observePullRequest(ctx context.Context, taskID, githubRepo, branch string) (github.PullRequest, error) {
	run := startupPRRunFrom(ctx)
	run.reading(taskID)
	pr, err := d.ViewPullRequest(ctx, githubRepo, branch)
	run.observed(taskID, githubRepo, err)
	return pr, err
}

type mergeConflictEpisode struct {
	ApprovedHead string `json:"approved_head"`
	NewHead      string `json:"new_head"`
}

type mergeConflictDispatchState struct {
	Failures        int
	NextRetryAt     time.Time
	Exhausted       bool
	RecoveryBlocked bool
}

// currentMergeConflictEpisode reads the append-only task history while the
// caller holds the task lock. Only clearing the conflict or observing a new
// approved/head pair ends the prior episode; terminal attempts remain inside
// the unresolved episode and may be retried under its backoff budget.
func (d *Dispatcher) currentMergeConflictEpisode(ctx context.Context, taskID string) (mergeConflictEpisode, bool, error) {
	events, err := d.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return mergeConflictEpisode{}, false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		switch event.Kind {
		case "merge.conflict_cleared":
			return mergeConflictEpisode{}, false, nil
		case "merge.blocked":
			var episode mergeConflictEpisode
			if err := json.Unmarshal(event.Payload, &episode); err != nil {
				return mergeConflictEpisode{}, false, fmt.Errorf("decode merge conflict episode: %w", err)
			}
			return episode, true, nil
		}
	}
	return mergeConflictEpisode{}, false, nil
}

func sameConflictEpisode(payload json.RawMessage, episode mergeConflictEpisode) bool {
	var candidate mergeConflictEpisode
	return json.Unmarshal(payload, &candidate) == nil && candidate == episode
}

func (d *Dispatcher) conflictDispatchState(ctx context.Context, taskID string, episode mergeConflictEpisode, orders []core.WorkOrder) (mergeConflictDispatchState, error) {
	events, err := d.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return mergeConflictDispatchState{}, err
	}
	state := store.MergeConflictDispatchState(events, episode.ApprovedHead, episode.NewHead, orders)
	return mergeConflictDispatchState{Failures: state.Failures, NextRetryAt: state.NextRetryAt, Exhausted: state.Exhausted, RecoveryBlocked: state.RecoveryBlocked}, nil
}

// terminalConflictFixAttempt reports a fix order that ended. A stored stale
// order is a waiting order the clock returns to the queue, so it never ends an
// attempt (component-work-orders invariant 5).
func terminalConflictFixAttempt(order core.WorkOrder) bool {
	switch order.State {
	case core.WorkOrderCancelled, core.WorkOrderTimedOut:
		return true
	case core.WorkOrderQueued, core.WorkOrderCompleted:
		return order.RetrySuppressed || order.LastAttemptOutcome != "" || order.LastFailureMessage != ""
	default:
		return false
	}
}

func (d *Dispatcher) recordMergeConflictBlocked(ctx context.Context, task core.Task, approvedHead, newHead, reasonCode string) error {
	episode, active, err := d.currentMergeConflictEpisode(ctx, task.ID)
	if err != nil {
		return err
	}
	if active && episode.ApprovedHead == approvedHead && episode.NewHead == newHead {
		return nil
	}
	return d.Store.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": task.ID, "reason_code": reasonCode, "approved_head": approvedHead, "new_head": newHead})})
}

func (d *Dispatcher) clearMergeConflictEpisode(ctx context.Context, task core.Task, readiness, head string) error {
	episode, active, err := d.currentMergeConflictEpisode(ctx, task.ID)
	if err != nil || !active {
		return err
	}
	return d.Store.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.conflict_cleared", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": task.ID, "reason_code": "merge-conflict", "approved_head": episode.ApprovedHead, "new_head": episode.NewHead, "readiness": readiness, "observed_head": head})})
}

func (d *Dispatcher) DispatchConflictFix(ctx context.Context, task core.Task) (core.WorkOrder, error) {
	current, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return core.WorkOrder{}, err
	}
	repo, ok := cfg.Repo(current.Repo)
	if !ok || repo.GitHub == "" {
		return core.WorkOrder{}, store.Refusef("repository %q does not configure GitHub", current.Repo)
	}
	pr, err := d.ViewPullRequest(ctx, repo.GitHub, current.Branch)
	if err != nil {
		return core.WorkOrder{}, store.Refuse(err)
	}
	// The forge operation above is observational. Re-enter the task lock and
	// refresh state before the durable command so watcher and queue paths share
	// one serialized admission decision.
	var result core.WorkOrder
	committed := false
	err = d.withTaskSideEffectLock(ctx, current.ID, func(lockedCtx context.Context) error {
		var lockedErr error
		current, lockedErr = d.Store.GetTask(lockedCtx, current.ID)
		if lockedErr != nil {
			return lockedErr
		}
		approved := current.ApprovedHeadSHA
		if approved == "" {
			approved = current.ReviewedHeadSHA
		}
		// The blocked step appends merge.blocked unless the same episode
		// already stands; only an appended event is this act's commit.
		episode, active, lockedErr := d.currentMergeConflictEpisode(lockedCtx, current.ID)
		if lockedErr != nil {
			return lockedErr
		}
		if lockedErr = d.recordMergeConflictBlocked(lockedCtx, current, approved, pr.HeadSHA, "merge-conflict"); lockedErr != nil {
			return lockedErr
		}
		committed = !(active && episode.ApprovedHead == approved && episode.NewHead == pr.HeadSHA)
		// The delegated dispatch reports its own committed writes, such as
		// the approval binding on a retry of a standing episode.
		result, lockedErr = d.dispatchConflictFixLockedCommitting(lockedCtx, current, pr, cfg, true, "", &committed)
		return lockedErr
	})
	// The operator route retries past the budget and the backoff, so only the
	// interrupted-review block admits no order. The refusal comes after the lock
	// so the recovery-blocked event stands, and the automatic callers of
	// dispatchConflictFixLocked keep their empty result.
	if err == nil && result.ID == "" {
		result, err = core.WorkOrder{}, ErrConflictFixNotDispatched
	}
	if err != nil && committed {
		// The blocked event or a write of the delegated dispatch is
		// committed: the failure carries the act's commit
		// (component-operator-notifications invariant 17).
		return result, &ConflictFixRecordedError{Err: err}
	}
	return result, err
}

// MergeAttemptRecordedError reports an error of a person's merge act that
// followed a committed write of that act: merge.requested, or a recorded
// approval. ConflictFixRecordedError reports an error of a conflict-fix act
// after its blocked event committed. For both, the error text and every
// errors.Is or errors.As match are those of Err, so a route answers it as
// before.
type MergeAttemptRecordedError struct {
	Err error
}

func (e *MergeAttemptRecordedError) Error() string { return e.Err.Error() }
func (e *MergeAttemptRecordedError) Unwrap() error { return e.Err }

type ConflictFixRecordedError struct {
	Err error
}

func (e *ConflictFixRecordedError) Error() string { return e.Err.Error() }
func (e *ConflictFixRecordedError) Unwrap() error { return e.Err }

// dispatchConflictFixLocked admits one conflict-fix implement order under the
// episode budget. An empty baselineHead is the approved-task path: the fix's
// baseline is the approved head, bound first if absent. A non-empty
// baselineHead is the pre-review path (feature-bounded-automatic-recovery
// AR-4): the conflicting submitted head is the baseline and no approval is bound.
func (d *Dispatcher) dispatchConflictFixLocked(ctx context.Context, current core.Task, pr github.PullRequest, cfg *config.Config, operatorRetry bool, baselineHead string) (core.WorkOrder, error) {
	return d.dispatchConflictFixLockedCommitting(ctx, current, pr, cfg, operatorRetry, baselineHead, nil)
}

// dispatchConflictFixLockedCommitting is dispatchConflictFixLocked that sets
// *committed once any of its durable writes succeeds: the blocked event, a
// recovery-blocked or dispatch-exhausted event, the approval binding, the
// conflict-fix order, or the dispatch-failed record. A nil committed tracks
// nothing. The operator route reads it to carry the act's commit through a
// later failure (component-operator-notifications invariant 17).
func (d *Dispatcher) dispatchConflictFixLockedCommitting(ctx context.Context, current core.Task, pr github.PullRequest, cfg *config.Config, operatorRetry bool, baselineHead string, committed *bool) (core.WorkOrder, error) {
	wrote := func() {
		if committed != nil {
			*committed = true
		}
	}
	active, ok, err := d.activeImplementationWorkOrder(ctx, current.ID, "merge-conflict")
	if err != nil {
		return core.WorkOrder{}, err
	}
	if ok {
		return active, nil
	}
	if pr.Mergeable != "CONFLICTING" {
		return core.WorkOrder{}, fmt.Errorf("%w (%s)", ErrPullRequestNotConflicting, pr.Mergeable)
	}
	episode, present, err := d.currentMergeConflictEpisode(ctx, current.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if !present {
		approved, reasonCode := current.ApprovedHeadSHA, "pre-review-conflict"
		if baselineHead == "" {
			reasonCode = "merge-conflict"
			if approved == "" {
				approved = current.ReviewedHeadSHA
			}
		}
		if err = d.recordMergeConflictBlocked(ctx, current, approved, pr.HeadSHA, reasonCode); err != nil {
			return core.WorkOrder{}, err
		}
		// No episode stood, so the blocked event was appended.
		wrote()
		episode = mergeConflictEpisode{ApprovedHead: approved, NewHead: pr.HeadSHA}
	}
	orders, err := d.taskOrders(ctx, current.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	events, err := d.Store.ListCompactEvents(ctx, current.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	dispatchState, err := d.conflictDispatchState(ctx, current.ID, episode, orders)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if recovery := store.InterruptedReviewRecoveryNeeded(current, store.CurrentReviewOrders(orders, events), events); recovery != nil {
		if !dispatchState.RecoveryBlocked {
			err = d.Store.AppendEvent(ctx, core.Event{TaskID: current.ID, Kind: "merge.conflict_recovery_blocked", Payload: core.JSONPayload(map[string]any{"workspace": current.Workspace, "task_id": current.ID, "reason_code": "merge-conflict", "approved_head": episode.ApprovedHead, "new_head": episode.NewHead, "review_round": recovery.ReviewRound, "error": recovery.Reason})})
			if err == nil {
				wrote()
			}
		}
		return core.WorkOrder{}, err
	}
	now := time.Now().UTC()
	if d.Now != nil {
		now = d.Now().UTC()
	}
	if dispatchState.Failures >= 3 && !dispatchState.Exhausted {
		payload := map[string]any{"workspace": current.Workspace, "task_id": current.ID, "reason_code": "merge-conflict", "approved_head": episode.ApprovedHead, "new_head": episode.NewHead, "failure_count": dispatchState.Failures, "retry_suppressed": true, "error": "conflict-fix replacement budget exhausted"}
		if err = d.appendWatched(ctx, core.Event{TaskID: current.ID, Kind: "merge.conflict_dispatch_exhausted", Payload: core.JSONPayload(payload)}); err != nil {
			return core.WorkOrder{}, err
		}
		wrote()
		dispatchState.Exhausted = true
	}
	// Automatic readiness and the merge act keep the episode budget. The
	// operator route retries after exhaustion and during backoff.
	if !operatorRetry && (dispatchState.Exhausted || (!dispatchState.NextRetryAt.IsZero() && now.Before(dispatchState.NextRetryAt))) {
		return core.WorkOrder{}, nil
	}
	if baselineHead == "" && current.ApprovedHeadSHA == "" {
		head := current.ReviewedHeadSHA
		if head == "" {
			head = pr.HeadSHA
		}
		if err = d.Store.BindTaskApproval(ctx, current.ID, head); err != nil {
			return core.WorkOrder{}, err
		}
		wrote()
		current.ApprovedHeadSHA = head
	}
	systemCtx := store.WithActor(ctx, store.SystemActor("system"))
	comment, baseline, newHead := "Merge the base branch into the task branch, resolve conflicts, validate, push, and submit for refresh review.", current.ApprovedHeadSHA, pr.HeadSHA
	if baselineHead != "" {
		comment, baseline, newHead = "Merge the base branch into the task branch, resolve conflicts, validate, push, and submit again for verification and review.", baselineHead, baselineHead
	}
	intervention := core.Intervention{TaskID: current.ID, ActorID: "system", ActorRole: core.ActorSystem, Action: core.InterventionRedirect, ReasonCode: "merge-conflict", Comment: comment}
	if current.SetupContract.HasFrozenPolicy() {
		cfg = cfg.WithPolicy(current.SetupContract)
	}
	if _, err = store.ServedRequirementsForTask(systemCtx, d.Store, current.ID, config.ServedRequirementAuthorityNodes(cfg)); err != nil {
		return core.WorkOrder{}, err
	}
	prior, err := d.Store.ListJobs(systemCtx, current.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	attempt := 1
	for _, job := range prior {
		if job.Stage == core.StageImplement {
			attempt++
		}
	}
	route := cfg.Routing.Stages[string(core.StageImplement)]
	jobID := fmt.Sprintf("%s-%s-%d", current.ID, core.StageImplement, attempt)
	job := core.Job{ID: jobID, TaskID: current.ID, Stage: core.StageImplement, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
	queueTimeout := cfg.WorkOrderQueueTimeout
	if queueTimeout <= 0 {
		queueTimeout = config.DefaultWorkOrderQueueTimeout
	}
	order := core.WorkOrder{ID: jobID, TaskID: current.ID, JobID: jobID, Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true, ReasonCode: "merge-conflict", BaselineSHA: baseline, ExecutionTimeoutText: route.TimeoutText, QueueEnteredAt: now, QueueDeadline: now.Add(queueTimeout), CreatedAt: now}
	request := store.ConflictFixRequest{TaskID: current.ID, Job: job, WorkOrder: order, Intervention: intervention, ApprovedHead: current.ApprovedHeadSHA, NewHead: newHead}
	var result store.ConflictFixResult
	_, err = taskops.ExecuteWorkOrder(systemCtx, d.Store, current.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (bool, error) {
		var commandErr error
		result, commandErr = d.Store.CreateConflictFixCommand(systemCtx, lease, request)
		return result.Created, commandErr
	})
	if errors.Is(err, store.ErrConflictReviewRecovery) {
		if !dispatchState.RecoveryBlocked {
			err = d.Store.AppendEvent(systemCtx, core.Event{TaskID: current.ID, Kind: "merge.conflict_recovery_blocked", Payload: core.JSONPayload(map[string]any{"workspace": current.Workspace, "task_id": current.ID, "reason_code": "merge-conflict", "approved_head": episode.ApprovedHead, "new_head": episode.NewHead, "error": err.Error()})})
			if err == nil {
				wrote()
			}
		}
		return core.WorkOrder{}, err
	}
	if err != nil {
		failures := dispatchState.Failures + 1
		delay := time.Minute << (failures - 1)
		if delay > 15*time.Minute {
			delay = 15 * time.Minute
		}
		nextRetry := now.Add(delay)
		payload := map[string]any{"workspace": current.Workspace, "task_id": current.ID, "reason_code": "merge-conflict", "approved_head": episode.ApprovedHead, "new_head": episode.NewHead, "failure_count": failures, "next_retry_at": nextRetry, "error": err.Error()}
		if eventErr := d.Store.AppendEvent(systemCtx, core.Event{TaskID: current.ID, Kind: "merge.conflict_dispatch_failed", Payload: core.JSONPayload(payload)}); eventErr != nil {
			return core.WorkOrder{}, fmt.Errorf("conflict dispatch failed: %v; record retry: %w", err, eventErr)
		}
		wrote()
		if failures >= 3 && !dispatchState.Exhausted {
			payload["retry_suppressed"] = true
			if eventErr := d.appendWatched(systemCtx, core.Event{TaskID: current.ID, Kind: "merge.conflict_dispatch_exhausted", Payload: core.JSONPayload(payload)}); eventErr != nil {
				return core.WorkOrder{}, fmt.Errorf("conflict dispatch failed: %v; record exhaustion: %w", err, eventErr)
			}
		}
		return core.WorkOrder{}, err
	}
	if result.Created {
		wrote()
		d.Enqueue(systemCtx, current.ID)
	}
	return result.WorkOrder, nil
}

// gateOnConflictMergeError keeps the operator merge act failing closed. A nil
// return on an unmerged task becomes the misleading 409 "merge was not
// confirmed by the forge".
func (d *Dispatcher) gateOnConflictMergeError(ctx context.Context, current core.Task, githubRepo string, number int, order core.WorkOrder) error {
	if order.ID != "" {
		return conflictFixDispatchedRefusal(store.Refusef("pull request %s#%d has merge conflicts; conflict fix %s dispatched", githubRepo, number, order.ID))
	}
	reason := "budget exhausted"
	recoveryBlocked, retryAt := false, time.Time{}
	episode, present, err := d.currentMergeConflictEpisode(ctx, current.ID)
	if err != nil {
		return err
	}
	if present {
		orders, listErr := d.taskOrders(ctx, current.ID)
		if listErr != nil {
			return listErr
		}
		state, stateErr := d.conflictDispatchState(ctx, current.ID, episode, orders)
		if stateErr != nil {
			return stateErr
		}
		switch {
		case state.RecoveryBlocked:
			reason = "interrupted review recovery blocked"
			recoveryBlocked = true
		case state.Exhausted:
			reason = "budget exhausted"
		case !state.NextRetryAt.IsZero():
			reason = "backing off until " + state.NextRetryAt.UTC().Format(time.RFC3339)
			retryAt = state.NextRetryAt
		}
	}
	return conflictFixBlockedRefusal(store.Refusef("pull request %s#%d has merge conflicts; conflict fix not dispatched (%s)", githubRepo, number, reason), current.ID, recoveryBlocked, retryAt)
}

// mergeAct names who asks for a merge. A nil operator is the automatic merge,
// the only act that reads check status (req-review-gates-evidence AC-1.1,
// AC-1.8; component-submission-merge invariant 58).
//
// checkStatus is the status a check-status deadline's read already found, which
// merge.requested carries in place of a second read
// (req-quiet-idle-runtime AC-3.9).
type mergeAct struct {
	operator    *core.Actor
	checkStatus string
}

// MergeApprovedTask is the operator's merge act on an approved task, attributed
// to actor. It reads no check status and refuses nothing because of it. A
// durable-store task lock serializes browser retries across control-plane
// instances; the authoritative pre-merge read makes retries after a process
// restart safe by reconciling a PR that GitHub already merged
// (component-work-orders).
func (d *Dispatcher) MergeApprovedTask(ctx context.Context, task core.Task, actor core.Actor) error {
	return d.withTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		err := store.WithTaskDecisionReplacements(lockedCtx, d.Store, task.ID, func(ctx context.Context) error {
			return d.mergeApprovedTaskLocked(ctx, task, mergeAct{operator: &actor}, readByAct)
		})
		d.syncReviewPolicyStatusAfter(lockedCtx, task, true)
		return err
	})
}

// MergeApprovedTaskAutomatically is the factory's merge of an approved task
// with the merge gate off. It returns ErrCheckStatusUnread when the pull request
// or the approved head's check status goes unanswered, and ErrCheckStatusHeld or
// ErrCheckStatusPending when that status does not let it merge. Every automatic
// caller shares one answer to an unanswered read: it arranges the task's job,
// whose attempts bound the retries.
func (d *Dispatcher) MergeApprovedTaskAutomatically(ctx context.Context, task core.Task) error {
	return d.mergeAutomatically(ctx, task, mergeAct{}, readByAct)
}

func (d *Dispatcher) mergeAutomatically(ctx context.Context, task core.Task, act mergeAct, reader readinessReader) error {
	err := d.readAndMerge(ctx, task, act, reader)
	if errors.Is(err, ErrCheckStatusUnread) {
		if retryErr := d.arrangeCheckReadRetry(ctx, task.ID, err); retryErr != nil {
			return errors.Join(err, fmt.Errorf("arrange check-status retry: %w", retryErr))
		}
	}
	return err
}

// readAndMergeAutomatically is one read and merge, which arranges no retry.
func (d *Dispatcher) readAndMergeAutomatically(ctx context.Context, task core.Task) error {
	return d.readAndMerge(ctx, task, mergeAct{}, readByAct)
}

func (d *Dispatcher) readAndMerge(ctx context.Context, task core.Task, act mergeAct, reader readinessReader) error {
	if err := reader.validate(); err != nil {
		return err
	}
	return d.withTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		err := store.WithTaskDecisionReplacements(lockedCtx, d.Store, task.ID, func(ctx context.Context) error {
			return d.mergeApprovedTaskLocked(ctx, task, act, reader)
		})
		// A merge that is not the task's own says nothing about the task, so
		// the read leaves the policy status alone too.
		var unrecorded *unrecordedMergeReadError
		if !errors.As(err, &unrecorded) {
			d.syncReviewPolicyStatusAfter(lockedCtx, task, true)
		}
		return err
	})
}

// mergeApprovedTaskLocked reads the approved task's pull request and merges it,
// or completes the task from a merge that already happened. reader names who
// asks: a delivery, a start-up read, and a timed read complete the task only
// from its own recorded pull request.
func (d *Dispatcher) mergeApprovedTaskLocked(ctx context.Context, task core.Task, act mergeAct, reader readinessReader) error {
	if err := reader.validate(); err != nil {
		return err
	}
	current, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return err
	}
	if current.State == core.TaskMerged {
		return nil
	}
	if current.State != core.TaskApproved {
		if (current.State != core.TaskQueued && current.State != core.TaskRunning) || current.MergeApproval {
			return notApprovedRefusal(ineligibleMerge(fmt.Errorf("task %s is not approved for merge", task.ID)), task.ID)
		}
		recoverable, evidenceErr := d.hasRecoverableApprovedReview(ctx, current)
		if evidenceErr != nil {
			return evidenceErr
		}
		if !recoverable {
			return noReviewRefusal(ineligibleMerge(fmt.Errorf("task %s has no accepted review evidence for merge recovery", task.ID)), task.ID)
		}
	}
	author := core.ForgeAuthoringIdentity{Class: core.ForgeAuthorWorkspace}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return d.recordMergeFailureWithAuthor(ctx, current, "workspace_config_unavailable", fmt.Errorf("load workspace repository configuration: %w", err), author)
	}
	repo, ok := cfg.Repo(current.Repo)
	if !ok || strings.TrimSpace(repo.GitHub) == "" {
		return d.recordIneligibleMerge(ctx, current, "unsupported_repository", fmt.Errorf("repository %q does not configure GitHub; merge it in its forge and retry reconciliation", current.Repo), author)
	}

	pr, err := d.observePullRequest(ctx, current.ID, repo.GitHub, current.Branch)
	if err != nil {
		if errors.Is(err, github.ErrPullRequestNotFound) {
			return d.recordMergeFailureWithAuthor(ctx, current, "missing_pull_request", store.Refuse(fmt.Errorf("no pull request found for branch %s; push it and submit it for review before merging: %w", current.Branch, err)), author)
		}
		lookupErr := fmt.Errorf("could not read the pull request for branch %s; verify GitHub authentication and retry: %w", current.Branch, err)
		if unreadPullRequestApplies(current, act) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lookupErr = d.recordUnreadPullRequest(ctx, current, act, pullRequestReadFailure(err), lookupErr)
			var unread *unreadPullRequestError
			if !errors.As(lookupErr, &unread) {
				return lookupErr
			}
		}
		// store.Refuse keeps the error chain, so an unread pull request still
		// counts as ErrCheckStatusUnread on the automatic path.
		return d.recordMergeFailureWithAuthor(ctx, current, "pull_request_lookup_failed", store.Refuse(lookupErr), author)
	}
	if pr.Merged {
		if current.ApprovalStale {
			if err = d.refuseUnrecordedReadLocked(ctx, current, repo.GitHub, pr, reader); err != nil {
				return err
			}
			return staleReconciliationRefusal(ineligibleMerge(fmt.Errorf("approval is stale for task %s; refresh review before reconciling the merged pull request", current.ID)), current.ID)
		}
		if reader.needsRecordedPullRequest() {
			if err = d.refuseUnrecordedMergeLocked(ctx, current, repo.GitHub, pr); err != nil {
				if reader != readByDelivery {
					err = &unrecordedMergeReadError{err: err}
				}
				return err
			}
		}
		expected := current.ApprovedHeadSHA
		if expected == "" {
			expected = current.ReviewedHeadSHA
		}
		matched, reconcileErr := d.reconcileForgeMergeLocked(ctx, current, repo.GitHub, pr, expected, "already_merged")
		if reconcileErr != nil {
			return reconcileErr
		}
		if !matched {
			return observedHeadMismatchRefusal(ineligibleMerge(fmt.Errorf("observed merge head %s does not match expected head %s for task %s", pr.HeadSHA, expected, current.ID)), current.ID)
		}
		return nil
	}
	// An enforcing task's required human approvals are read again under the
	// task side-effect lock, so a tier raised after acceptance or an
	// untrusted author holds every automatic merge, retries and check-status
	// deadlines included, and a person's merge records that person's approval
	// and lands only when the approvals meet every requirement
	// (req-risk-based-review AC-8.1, AC-8.2, AC-8.7, AC-9.2;
	// component-submission-merge invariant 64; component-risk-review
	// invariant 22). A pull request GitHub already
	// merged is reconciled above, not merged.
	final, err := d.riskMergeGuardLocked(ctx, current, act, pr)
	if act.operator == nil && errors.Is(err, store.ErrRiskApprovalsRequired) {
		// The hold stops the merge, not the repair of a conflict.
		if repaired, repairErr := d.repairHeldTaskLocked(ctx, cfg, current, pr); repaired || repairErr != nil {
			return repairErr
		}
		return err
	}
	if err != nil {
		return err
	}
	// A queued or claimed conflict-fix order defers conflict clearing,
	// refresh, and merge requests; its own submission drives the refresh
	// round (req-review-gates-evidence AC-4.1, AC-4.2).
	if active, pending, pendingErr := d.activeImplementationWorkOrder(ctx, current.ID, "merge-conflict"); pendingErr != nil {
		return pendingErr
	} else if pending {
		return fmt.Errorf("%w: work order %s is %s", ErrConflictFixPending, active.ID, active.State)
	}
	author, mergeMessage, err := d.mergeActAuthor(ctx, current, act)
	if err != nil {
		return d.recordMergeFailureWithAuthor(ctx, current, "merge_author_unavailable", err, author)
	}
	if pr.State != "open" {
		return d.recordIneligibleMerge(ctx, current, "pull_request_not_open", fmt.Errorf("pull request %s#%d is %s without a merge; reopen or replace it and retry", repo.GitHub, pr.Number, pr.State), author)
	}
	approvedHead := current.ApprovedHeadSHA
	if approvedHead == "" {
		approvedHead = current.ReviewedHeadSHA
	}
	if approvedHead == "" && pr.HeadSHA != "" {
		// One-time compatibility binding for a task approved before it recorded
		// an approved head: approval binds to the reviewed head (DEC-59(6);
		// component-submission-merge).
		approvedHead = pr.HeadSHA
		if err = d.Store.BindTaskApproval(ctx, current.ID, approvedHead); err != nil {
			return err
		}
	}
	if pr.Mergeable == "UNKNOWN" {
		pendingErr := fmt.Errorf("pull request %s#%d %w", repo.GitHub, pr.Number, ErrMergeReadinessPending)
		if unreadPullRequestApplies(current, act) {
			return d.recordUnreadPullRequest(ctx, current, act, pullRequestMergeabilityUnknown, pendingErr)
		}
		return pendingErr
	}
	if pr.Mergeable == "CONFLICTING" {
		if err = d.recordMergeConflictBlocked(ctx, current, approvedHead, pr.HeadSHA, "merge-conflict"); err != nil {
			return err
		}
		order, dispatchErr := d.dispatchConflictFixLocked(ctx, current, pr, cfg, false, "")
		if !current.MergeApproval {
			return dispatchErr
		}
		if dispatchErr != nil {
			return dispatchErr
		}
		return d.gateOnConflictMergeError(ctx, current, repo.GitHub, pr.Number, order)
	}
	if err = d.clearMergeConflictEpisode(ctx, current, pr.Mergeable, pr.HeadSHA); err != nil {
		return err
	}
	if approvedHead != "" && pr.HeadSHA != "" && approvedHead != pr.HeadSHA {
		rebound, refreshErr := d.beginRefreshLocked(ctx, current, pr, "head-changed", false)
		if refreshErr != nil {
			return refreshErr
		}
		if !rebound {
			return headChangedRefreshRefusal(ineligibleMerge(fmt.Errorf("approval is stale: reviewed head %s differs from current head %s; refresh review dispatched", approvedHead, pr.HeadSHA)))
		}
		// The approval now stands at the head just read, so the merge goes on
		// with the task as rebound. Every later guard, the policy status
		// included, reads that head (req-risk-based-review AC-8.9).
		if current, err = d.Store.GetTask(ctx, task.ID); err != nil {
			return err
		}
		if current.State != core.TaskApproved || current.ApprovalStale || current.ApprovedHeadSHA != pr.HeadSHA {
			return approvalChangedRefusal(ineligibleMerge(fmt.Errorf("task %s is no longer approved at head %s", task.ID, pr.HeadSHA)), task.ID)
		}
		approvedHead = current.ApprovedHeadSHA
		// A check status that the caller read belongs to the replaced head, so
		// this head's own checks are read below (AC-1.4).
		act.checkStatus = ""
		// The requirements are read again at the rebound head. A person's
		// final approval then names the head that lands, never the one it
		// replaced (req-risk-based-review AC-8.6, AC-8.7).
		if final, err = d.riskMergeGuardLocked(ctx, current, act, pr); err != nil {
			return err
		}
	}
	if pr.Mergeable != "MERGEABLE" {
		mergeErr := d.recordIneligibleMerge(ctx, current, "pull_request_not_mergeable", fmt.Errorf("pull request %s#%d is not mergeable (%s); update the branch or resolve required checks and retry", repo.GitHub, pr.Number, pr.Mergeable), author)
		return pullRequestNotMergeable(mergeErr, current.ID, repo.GitHub, pr.Number, pr.Mergeable)
	}
	if pr.MergeableState == "behind" && current.State == core.TaskApproved && !current.ApprovalStale && approvedHead == pr.HeadSHA {
		if updating, updateErr := d.updateBehindCrateBranchLocked(ctx, current, repo.GitHub, pr, author); updateErr != nil || updating {
			return updateErr
		}
	}
	requestPayload := map[string]any{"repository": repo.GitHub, "pull_request": pr.Number, "url": pr.URL}
	addForgeAuthor(requestPayload, author)
	var held bool
	switch {
	case act.operator != nil:
		// The operator's act reads no check status. Whether a hold stands comes
		// from the ledger, so the act can record the override it makes.
		if held, err = d.checkHoldStands(ctx, current, approvedHead); err != nil {
			return err
		}
		requestPayload["operator_act"], requestPayload["head_sha"] = true, approvedHead
	case act.checkStatus != "":
		requestPayload["check_status"] = act.checkStatus
	case !current.MergeApproval:
		status, checkErr := d.applyCheckStatusLocked(ctx, current, repo.GitHub, approvedHead)
		if checkErr != nil {
			if errors.Is(checkErr, ErrCheckStatusHeld) {
				d.observeKitChanges(ctx, current, repo.GitHub, pr)
			}
			return checkErr
		}
		requestPayload["check_status"] = status
	}
	// An enforcing task's merge request follows GitHub's acceptance of the
	// conveyor/review-policy success on the head it lands. A person's merge
	// counts that person's provisional final approval, which is recorded only
	// with the confirmed merge. A failed publication sends no request and
	// leaves the task approved for a later readiness read
	// (req-risk-based-review AC-10.2; component-submission-merge invariant
	// 65).
	if err := d.refuseUnsettledDecisions(ctx, current); err != nil {
		return err
	}
	if err := d.refuseKitChangesLocked(ctx, current, act, repo.GitHub, pr); err != nil {
		return err
	}
	prospective := ""
	if act.operator != nil {
		prospective = actorUserID(ctx, *act.operator)
	}
	if err := d.publishPolicySuccessBeforeMergeLocked(ctx, current, repo.GitHub, approvedHead, prospective, author); err != nil {
		return err
	}
	if err := d.Store.AppendEvent(ctx, core.Event{TaskID: current.ID, Kind: "merge.requested", Payload: core.JSONPayload(requestPayload)}); err != nil {
		return err
	}
	// merge.requested is committed: every later failure, merge.failed,
	// refused, and unconfirmed outcomes included, carries the merge act's
	// commit (MergeAttemptRecordedError; component-operator-notifications
	// invariant 17).
	requestMerge := d.RequestMerge
	// The forge merges only the approved head (DEC-64(5); component-submission-merge step 6).
	ctx = github.WithExpectedHead(github.WithMergeMessage(ctx, mergeMessage), approvedHead)
	var confirmed github.PullRequest
	requestErr := requestMerge(ctx, repo.GitHub, pr.Number)
	startupPRRunFrom(ctx).noteLimit(requestErr)
	if requestErr != nil {
		if github.MergeRefused(requestErr) {
			return &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "forge_merge_failed", store.Refuse(fmt.Errorf("GitHub could not merge pull request %s#%d; resolve required checks or branch protection and retry: %w", repo.GitHub, pr.Number, requestErr)), author)}
		}
		// Any other failure can hide a landed merge, so one read settles the
		// request and nothing repeats it (DEC-64(6);
		// req-delivery-and-forge AC-3.6; component-submission-merge, State and
		// failure).
		var reason string
		if confirmed, reason, err = d.readUncertainMerge(ctx, current, repo.GitHub, pr.Number, approvedHead, requestErr); err != nil {
			return &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, reason, err, author)}
		}
	} else {
		confirmed, err = d.ViewPullRequest(ctx, repo.GitHub, current.Branch)
		startupPRRunFrom(ctx).noteLimit(err)
		if err != nil {
			return &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "merge_verification_failed", store.Refuse(fmt.Errorf("GitHub accepted the merge request but Conveyor could not verify pull request %s#%d; inspect it and retry reconciliation: %w", repo.GitHub, pr.Number, err)), author)}
		}
		if !confirmed.Merged {
			return &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "merge_unconfirmed", store.Refusef("GitHub did not confirm pull request %s#%d as merged; inspect checks or merge-queue status and retry", repo.GitHub, pr.Number), author)}
		}
	}
	if held {
		// The override is written before the confirmation. A crash before it
		// leaves merge.requested naming the operator, which the observed-merge
		// path turns into the same event.
		if err := d.recordCheckOverrideLocked(ctx, current, approvedHead, author.UserID, author.DisplayName); err != nil {
			return &MergeAttemptRecordedError{Err: err}
		}
	}
	confirmedPayload := map[string]any{"repository": repo.GitHub, "pull_request": confirmed.Number, "url": confirmed.URL, "base_sha": confirmed.BaseSHA, "head_sha": confirmed.HeadSHA, "merged_by": confirmed.MergedBy, "merge_commit_sha": confirmed.MergeCommitSHA}
	addForgeAuthor(confirmedPayload, author)
	if err := d.Store.AppendEvent(ctx, core.Event{TaskID: current.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(confirmedPayload)}); err != nil {
		return &MergeAttemptRecordedError{Err: err}
	}
	d.observeConfirmedMerge(ctx, current, repo.GitHub, confirmed, "merge.confirmed")
	if err := d.confirmTaskMergedWithApproval(ctx, current.ID, final); err != nil {
		return &MergeAttemptRecordedError{Err: err}
	}
	d.deleteMergedTaskBranch(ctx, current, repo.GitHub, confirmed)
	return nil
}

// repairHeldTaskLocked keeps the conflict episode of an approved gate-off task
// whose automatic merge waits for a person's approval. The person approves only
// a pull request that can merge, so a conflict gets its bounded fix without
// them, and a mergeable answer ends an open episode. It requests no merge, reads
// no check status, binds no approval, and starts no refresh of a moved head. A
// task without a recorded approved commit stays as it is, because the fix needs
// one to start from. repaired reports a conflict, which the caller answers as it
// does without the hold.
func (d *Dispatcher) repairHeldTaskLocked(ctx context.Context, cfg *config.Config, task core.Task, pr github.PullRequest) (repaired bool, err error) {
	if task.State != core.TaskApproved || task.MergeApproval || task.ApprovedHeadSHA == "" || pr.State != "open" {
		return false, nil
	}
	if _, active, activeErr := d.activeImplementationWorkOrder(ctx, task.ID, "merge-conflict"); activeErr != nil || active {
		return false, activeErr
	}
	switch pr.Mergeable {
	case "CONFLICTING":
		if err = d.recordMergeConflictBlocked(ctx, task, task.ApprovedHeadSHA, pr.HeadSHA, "merge-conflict"); err != nil {
			return false, err
		}
		_, err = d.dispatchConflictFixLocked(ctx, task, pr, cfg, false, "")
		return true, err
	case "MERGEABLE":
		return false, d.clearMergeConflictEpisode(ctx, task, pr.Mergeable, pr.HeadSHA)
	}
	return false, nil
}

// riskMergeGuardLocked applies an enforcing task's human approval
// requirements to one merge act at the task's reviewed head. An automatic
// merge is refused while any person is required. A person's merge returns the
// approval that the confirmed merge will record, or nil when none is due.
func (d *Dispatcher) riskMergeGuardLocked(ctx context.Context, task core.Task, act mergeAct, pr github.PullRequest) (*core.TaskApproval, error) {
	if act.operator == nil {
		return nil, d.riskMergeRefusal(ctx, task, true)
	}
	final, err := d.riskOperatorMergeLocked(ctx, task, *act.operator, pr)
	if err == nil {
		return final, nil
	}
	// An approval recorded before the failure is a committed merge act
	// (component-operator-notifications invariant 17). A pending result keeps
	// its own Recorded flag.
	var recorded *ApprovalRecordedError
	if errors.As(err, &recorded) {
		return nil, &MergeAttemptRecordedError{Err: err}
	}
	return nil, err
}

// updateBehindCrateBranchLocked asks GitHub to update an approved pull request
// that is strictly behind its crate branch, instead of sending the task back
// to an implementer (req-review-gates-evidence AC-4.5). updating is false, with
// no error, only when the pull request does not merge into the task's crate
// branch, and the merge then goes on as for any other branch. Otherwise the act ends here with an error and
// never reaches the merge request:
//
//   - ErrMergeReadinessPending when GitHub accepted the update, now or within
//     the cooldown. GitHub updates the branch later, and the next read meets
//     the new head.
//   - a recorded merge.failed when the update failed. GitHub's refusal is
//     definitive; any other failure is retried.
func (d *Dispatcher) updateBehindCrateBranchLocked(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest, author core.ForgeAuthoringIdentity) (updating bool, err error) {
	crate, err := d.targetsCrateBranch(ctx, task, pr)
	if err != nil {
		return false, fmt.Errorf("read crate branches for pull request %s#%d: %w", githubRepo, pr.Number, err)
	}
	if !crate {
		return false, nil
	}
	pending := crateUpdatePendingRefusal(fmt.Errorf("pull request %s#%d is behind crate branch %s, and GitHub accepted a request to update it: %w", githubRepo, pr.Number, task.BaseBranch, ErrMergeReadinessPending))
	key := branchUpdateKey{workspace: task.Workspace, taskID: task.ID, headSHA: pr.HeadSHA}
	now := time.Now()
	if d.Now != nil {
		now = d.Now()
	}
	if !d.branchUpdates.reserve(key, now) {
		return true, pending
	}
	updateErr := errors.New("the branch update is not configured")
	if d.UpdatePullRequestBranch != nil {
		updateErr = d.UpdatePullRequestBranch(ctx, githubRepo, pr.Number, pr.HeadSHA)
		startupPRRunFrom(ctx).noteLimit(updateErr)
	}
	if updateErr == nil {
		return true, pending
	}
	d.branchUpdates.release(key)
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	failure := store.Refuse(fmt.Errorf("GitHub did not update pull request %s#%d, which is behind crate branch %s. Update the branch and then retry the merge: %w", githubRepo, pr.Number, task.BaseBranch, updateErr))
	if github.MergeRefused(updateErr) {
		return true, d.recordIneligibleMerge(ctx, task, "branch_update_failed", failure, author)
	}
	return true, d.recordMergeFailureWithAuthor(ctx, task, "branch_update_failed", failure, author)
}

const (
	// branchUpdateCooldownWindow is how long one accepted update of a head
	// holds back a second request. GitHub normally moves the head within
	// seconds, so a head that is still behind afterwards is asked for again.
	branchUpdateCooldownWindow = 5 * time.Minute
	// maxBranchUpdateCooldowns bounds the remembered heads.
	maxBranchUpdateCooldowns = 1024
)

type branchUpdateKey struct{ workspace, taskID, headSHA string }

// branchUpdateCooldown remembers when each task's head was last asked to
// update. It lives in one process and only saves requests: the expected head
// pins every request, so a second one from another process is harmless. The
// zero value is ready to use.
type branchUpdateCooldown struct {
	mu    sync.Mutex
	asked map[branchUpdateKey]time.Time
}

// reserve records a request at now and reports whether it can be sent. It
// answers false while an earlier request for the same key is inside the
// window. At the bound, expired entries go first and then the oldest one.
func (c *branchUpdateCooldown) reserve(key branchUpdateKey, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at, ok := c.asked[key]; ok && now.Sub(at) < branchUpdateCooldownWindow {
		return false
	}
	if c.asked == nil {
		c.asked = map[branchUpdateKey]time.Time{}
	}
	delete(c.asked, key)
	if len(c.asked) >= maxBranchUpdateCooldowns {
		maps.DeleteFunc(c.asked, func(_ branchUpdateKey, at time.Time) bool { return now.Sub(at) >= branchUpdateCooldownWindow })
	}
	for len(c.asked) >= maxBranchUpdateCooldowns {
		var oldest branchUpdateKey
		first := true
		for candidate, at := range c.asked {
			if first || at.Before(c.asked[oldest]) {
				oldest, first = candidate, false
			}
		}
		delete(c.asked, oldest)
	}
	c.asked[key] = now
	return true
}

// release forgets a request that GitHub did not accept.
func (c *branchUpdateCooldown) release(key branchUpdateKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.asked, key)
}

// MergeVerifiedRefresh goes on with a task whose verification rebound its
// approval to a clean rebase. That approval came from no verdict, so nothing
// else evaluates the policy status or merges the task at that moment
// (req-risk-based-review AC-8.9). Any other task is left alone. The sealed
// result stands whatever happens here: a failure is recorded on the task or
// logged, and the readiness sweep tries again.
func (d *Dispatcher) MergeVerifiedRefresh(ctx context.Context, taskID string) {
	task, err := d.Store.GetTask(ctx, taskID)
	if err != nil {
		log.Printf("[task %s] read task after verification: %v", taskID, err)
		return
	}
	if task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval {
		d.syncReviewPolicyStatusAfter(ctx, task, false)
		return
	}
	if task.State != core.TaskApproved {
		return
	}
	d.syncReviewPolicyStatusAfter(ctx, task, false)
	if task.MergeApproval {
		return
	}
	if err := d.MergeApprovedTaskAutomatically(ctx, task); err != nil {
		log.Printf("[task %s] automatic merge after verification: %v", taskID, err)
	}
}

// readUncertainMerge reads the pull request once after a merge request failed
// with no definitive refusal. It returns the pull request when GitHub merged it
// at expectedHead with a merge commit, and otherwise the merge.failed reason
// code and the error to record. An empty expectedHead binds no head, as for a
// task approved before it recorded one. The error wraps requestErr and only
// prints a read failure, so the recorded forge category stays the merge
// request's (req-delivery-and-forge AC-2.3). Neither reason code ends
// the in-flight merge.requested (monitor.EndsMergeFlight).
func (d *Dispatcher) readUncertainMerge(ctx context.Context, task core.Task, githubRepo string, number int, expectedHead string, requestErr error) (github.PullRequest, string, error) {
	confirmed, readErr := d.ViewPullRequest(ctx, githubRepo, task.Branch)
	// The error below only quotes readErr, so a start keeps the raw limit.
	startupPRRunFrom(ctx).noteLimit(readErr)
	switch {
	// Each cause keeps its recorded reason and text; uncertain names which
	// one it is, so its refusal states that cause (req-refusal-next-step
	// AC-1.3).
	case readErr != nil:
		return confirmed, "merge_unconfirmed", uncertain(uncertainReadFailed, store.Refuse(&unreadConfirmationError{repository: githubRepo, number: number, request: requestErr, read: readErr}))
	case !confirmed.Merged:
		return confirmed, "merge_unconfirmed", uncertain(uncertainNotMerged, store.Refuse(fmt.Errorf("GitHub did not confirm the merge. The pull request can already be merged. Merge request for %s#%d: %w", githubRepo, number, requestErr)))
	case expectedHead != "" && confirmed.HeadSHA != expectedHead:
		return confirmed, "merge_verification_failed", uncertain(uncertainHeadMismatch, store.Refuse(fmt.Errorf("GitHub merged pull request %s#%d at head %q, not at approved head %s. Merge request: %w", githubRepo, number, confirmed.HeadSHA, expectedHead, requestErr)))
	case confirmed.MergeCommitSHA == "":
		return confirmed, "merge_verification_failed", uncertain(uncertainCommitMissing, store.Refuse(fmt.Errorf("GitHub reports pull request %s#%d as merged but names no merge commit. Merge request: %w", githubRepo, number, requestErr)))
	}
	return confirmed, "", nil
}

// unreadConfirmationError reports a merge request that failed and a
// confirmation read that failed after it. It unwraps to the request's error
// alone, because that error names the recorded forge category. A start-up pass
// takes the two apart to report a read once.
type unreadConfirmationError struct {
	repository    string
	number        int
	request, read error
}

func (e *unreadConfirmationError) Error() string {
	return fmt.Sprintf("GitHub did not confirm the merge. The pull request can already be merged. Merge request for %s#%d: %v. Pull request read: %v", e.repository, e.number, e.request, e.read)
}
func (e *unreadConfirmationError) Unwrap() error { return e.request }

// ReconcileObservedPullRequest records a forge merge at the reviewed head.
// Lineage accepts any head Conveyor recorded for the pull request
// (monitor.RecordedPullRequestHead); completion still needs an eligible
// expected head. The monitor reports evidence; the dispatcher retains
// transition authority (AC-3.5; component-submission-merge "Observed merges").
func (d *Dispatcher) ReconcileObservedPullRequest(ctx context.Context, repository, githubRepo, taskID string, pr github.PullRequest) (bool, error) {
	reconciled := false
	err := d.withTaskSideEffectLock(ctx, taskID, func(lockedCtx context.Context) error {
		task, err := d.Store.GetTask(lockedCtx, taskID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !pr.Merged {
			return nil
		}
		events, err := d.Store.ListCompactEvents(lockedCtx, taskID)
		if err != nil {
			return err
		}
		cfg, err := d.currentConfig(lockedCtx)
		if err != nil {
			return err
		}
		repo, ok := cfg.Repo(repository)
		if !ok || repo.GitHub != githubRepo || !monitor.RecordedLineage(task, events, repository, githubRepo, taskID, pr.HeadRef, pr.Number, pr.HeadSHA) {
			return nil
		}
		if pr.MergeCommitSHA == "" {
			return nil
		}
		if task.State == core.TaskMerged {
			// A merge reconciled through the review-event head fallback leaves
			// ReviewedHeadSHA empty; its merge.reconciled record still matches (AC-3.5).
			if pr.HeadSHA != "" && (pr.HeadSHA == task.ApprovedHeadSHA || pr.HeadSHA == task.ReviewedHeadSHA || forgeMergeReconciled(events, githubRepo, pr) || forgeMergeConfirmed(events, githubRepo, pr)) {
				reconciled = true
			}
			return nil
		}
		head, eligible, err := d.observedMergeExpectedHead(lockedCtx, task)
		if err != nil {
			return err
		}
		if !eligible {
			return nil
		}
		matched, matchErr := d.reconcileForgeMergeLocked(lockedCtx, task, githubRepo, pr, head, "merged_outside_conveyor")
		if matchErr != nil {
			return matchErr
		}
		reconciled = matched
		if matched {
			d.syncReviewPolicyStatusAfter(lockedCtx, task, true)
		}
		return nil
	})
	return reconciled, err
}

// observeConfirmedMerge is deliberately non-gating: merge confirmation stays
// authoritative when GitHub file retrieval or drift evaluation fails. The
// observation commit is the PR head SHA recorded in the causal merge event,
// even when the landed squash or merge-commit SHA differs.
func (d *Dispatcher) observeConfirmedMerge(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest, eventKind string) {
	if d.ObserveDesignMerge == nil {
		return
	}
	events, err := d.Store.ListCompactEvents(ctx, task.ID)
	eventID := int64(0)
	if err == nil {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Kind == eventKind {
				eventID = events[i].ID
				break
			}
		}
	}
	if err == nil && eventID == 0 {
		err = fmt.Errorf("causal %s event was not readable after append", eventKind)
	}
	var paths []string
	if err == nil {
		paths, err = d.ListPullRequestFiles(ctx, githubRepo, pr.Number)
		startupPRRunFrom(ctx).noteLimit(err)
	}
	if err == nil {
		err = d.ObserveDesignMerge(ctx, monitor.Observation{
			Repository: task.Repo, Kind: monitor.LineagedMerge, OccurrenceID: "pr:" + strconv.Itoa(pr.Number),
			SourceURL: pr.URL, CommitSHA: pr.HeadSHA, PullRequestNumber: pr.Number,
			ChangedPaths: paths, CausalEventID: eventID,
		}, task.ID)
	}
	if err != nil {
		if auditor, ok := d.Store.(interface {
			AuditMonitor(context.Context, string, map[string]any) error
		}); ok {
			_ = auditor.AuditMonitor(ctx, "system_design.drift_evaluation_failed", map[string]any{
				"task_id": task.ID, "merge_event_id": eventID, "repository": task.Repo,
				"github_repository": githubRepo, "pull_request": pr.Number, "reason": err.Error(),
			})
		}
	}
}

// kitRejectionStands reports whether a person rejected the task's kit change
// and no review round has completed since.
func (d *Dispatcher) kitRejectionStands(ctx context.Context, taskID string) (bool, error) {
	events, err := d.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Kind {
		case store.VerificationKitChangeRejectedEvent:
			return true, nil
		case "review.round_completed":
			return false, nil
		}
	}
	return false, nil
}

func (d *Dispatcher) hasRecoverableApprovedReview(ctx context.Context, task core.Task) (bool, error) {
	if task.PolishFastCloseActive || task.PolishFallbackDelta {
		// The latest completed round approved the commit before the polish
		// pass, and the reviewed head is already the polished commit. That
		// approval must not merge a commit that still waits for verification or
		// for the round that follows a failed one.
		return false, nil
	}
	if task.ApprovedHeadSHA == "" && task.ReviewedHeadSHA == "" {
		return false, nil
	}
	events, err := d.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == store.VerificationKitChangeRejectedEvent {
			// A person sent the reviewed content back, so the review that came
			// before approves nothing that may merge.
			return false, nil
		}
		if events[i].Kind != "review.round_completed" {
			continue
		}
		var payload struct {
			Verdict string `json:"verdict"`
		}
		if err := json.Unmarshal(events[i].Payload, &payload); err != nil {
			return false, fmt.Errorf("decode latest review resolution for %s: %w", task.ID, err)
		}
		return payload.Verdict == "approve", nil
	}
	return false, nil
}

// mergeReadinessTaskStates are the states ReconcileMergeReadiness reads: the
// gate-on pass's approved and awaiting tasks and the gate-off pass's live
// tasks.
var mergeReadinessTaskStates = []core.TaskState{core.TaskClaiming, core.TaskQueued, core.TaskRunning, core.TaskAwaiting, core.TaskApproved}

// ReconcileMergeReadiness sweeps gate-on approved and merge-gate tasks for an
// already-merged pull request, an approved task's conflict and a moved head at
// the merge gate, then recovers gate-off accepted reviews whose
// approved-to-merge edge was interrupted. The gate-on pass never requests a
// merge. Every candidate is revalidated under the task side-effect lock. A
// failed task is logged and the sweep continues.
func (d *Dispatcher) ReconcileMergeReadiness(ctx context.Context) (int, error) {
	return d.reconcileMergeReadiness(ctx, readBySweep)
}

// reconcileMergeReadiness runs the ReconcileMergeReadiness sweep for reader,
// which decides whether a merged pull request must be the task's recorded one.
// For the timed GitHub fallback, the first task whose read GitHub answers rate
// limited ends the sweep, and that error is returned, because every later
// GitHub read for the workspace would fail until GitHub's reset
// (component-runtime, Timed GitHub fallback). Eligibility and every other
// failure are handled as the sweep handles them. A start-up pass is told by its
// context record instead: the sweep then skips each task this start already
// read, and a rate limit ends it without an error, because the record has
// written the line and no retry may follow.
func (d *Dispatcher) reconcileMergeReadiness(ctx context.Context, reader readinessReader) (int, error) {
	if err := reader.validate(); err != nil {
		return 0, err
	}
	stopOnRateLimit := reader == readByTimer
	// Neither pass acts on a merged, closed, or parked task, so the store
	// selects only the states either pass can act on (component-runtime,
	// Reconcile tick).
	tasks, err := d.Store.ListTasksFiltered(ctx, store.TaskFilter{States: mergeReadinessTaskStates})
	if err != nil {
		return 0, err
	}
	run := startupPRRunFrom(ctx)
	reconciled := 0
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return reconciled, err
		}
		if run.alreadyRead(task.ID) {
			continue
		}
		// A gate-on read failure is logged per task and never aborts the
		// sweep: later tasks and the daemon's later steps still run.
		changed, err := d.gateOnMergeReadinessFor(ctx, task, reader)
		if changed {
			reconciled++
		}
		ended, err := run.settle(task.ID, err)
		if err != nil {
			if stopOnRateLimit && rateLimited(err) {
				return reconciled, fmt.Errorf("task %s gate-on merge readiness: %w", task.ID, err)
			}
			log.Printf("[task %s] gate-on merge readiness: %v", task.ID, err)
		}
		if ended {
			return reconciled, nil
		}
	}
	for _, task := range tasks {
		if !gateOffMergeReadinessCandidate(task) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return reconciled, err
		}
		if run.alreadyRead(task.ID) {
			continue
		}
		changed, err := d.gateOffMergeReadinessFor(ctx, task, reader)
		if changed {
			reconciled++
		}
		ended, err := run.settle(task.ID, err)
		if err != nil {
			if stopOnRateLimit && rateLimited(err) {
				return reconciled, fmt.Errorf("task %s merge readiness: %w", task.ID, err)
			}
			log.Printf("[task %s] merge readiness: %v", task.ID, err)
		}
		if ended {
			return reconciled, nil
		}
	}
	return reconciled, nil
}

// reconcileMergeReadinessTask runs both passes of ReconcileMergeReadiness for
// one task as a delivery reads it. A check delivery applies it to each task
// whose head matches, and a push to a base branch applies it to each approved
// task on that branch. Either pass can start the conflict fix of an approved
// task. It reports whether the task's state changed and the error of the pass that
// failed, prefixed as the sweep logs it.
func (d *Dispatcher) reconcileMergeReadinessTask(ctx context.Context, task core.Task) (bool, error) {
	changed, err := d.gateOnMergeReadinessFor(ctx, task, readByDelivery)
	if err != nil {
		return false, fmt.Errorf("gate-on merge readiness: %w", err)
	}
	if changed || !gateOffMergeReadinessCandidate(task) {
		return changed, nil
	}
	changed, err = d.gateOffMergeReadinessFor(ctx, task, readByDelivery)
	if err != nil {
		return false, fmt.Errorf("merge readiness: %w", err)
	}
	return changed, nil
}

// gateOnMergeReadinessFor runs reader's background read for a gate-on approved or
// merge-gate task under the task side-effect lock and reports whether the
// task's state changed. The read completes a merge that already happened,
// starts the conflict fix of an approved task, and applies the gate step to a
// task at the merge gate. It never requests a merge. A failure is returned for
// the caller to log or retry.
func (d *Dispatcher) gateOnMergeReadinessFor(ctx context.Context, task core.Task, reader readinessReader) (bool, error) {
	// A task waiting at the merge gate takes the gate-on read whatever its
	// frozen gate: an enforcing gate-off task that needs a person waits there
	// too (req-risk-based-review AC-8.2; component-review invariant 21).
	atGate := task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval
	if !atGate && (!task.MergeApproval || task.State != core.TaskApproved) {
		return false, nil
	}
	before, beforeHead := task.State, strings.TrimSpace(task.ReviewedHeadSHA)
	if err := d.withTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		_, lockedErr := d.readMergeReadinessLocked(lockedCtx, task, reader)
		return lockedErr
	}); err != nil {
		return false, err
	}
	after, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return false, err
	}
	// A clean-update skip at the gate moves only the reviewed head, and the
	// sweep counts it as a change (req-review-gates-evidence AC-4.7).
	return before != after.State || beforeHead != strings.TrimSpace(after.ReviewedHeadSHA), nil
}

// rateLimited reports whether err carries a rate-limited GitHub answer.
func rateLimited(err error) bool {
	_, limited := github.RateLimitRetryAt(err)
	return limited
}

func gateOffMergeReadinessCandidate(task core.Task) bool {
	return !task.MergeApproval && task.State != core.TaskMerged && task.State != core.TaskClosed && task.State != core.TaskParked && task.State != core.TaskAwaiting
}

// gateOffMergeReadinessFor recovers or merges a gate-off task with an accepted
// review through the automatic merge and reports whether the task's
// state changed. A pending conflict fix, a check-status hold or wait, and a
// refresh the merge began are handled outcomes; any other failure, an
// unanswered check-status read included, is returned for the caller to log or
// retry.
func (d *Dispatcher) gateOffMergeReadinessFor(ctx context.Context, task core.Task, reader readinessReader) (bool, error) {
	if task.State != core.TaskApproved {
		recoverable, err := d.hasRecoverableApprovedReview(ctx, task)
		if err != nil || !recoverable {
			return false, err
		}
	}
	before := task.State
	if mergeErr := d.mergeAutomatically(ctx, task, mergeAct{}, reader); mergeErr != nil {
		if errors.Is(mergeErr, ErrConflictFixPending) || errors.Is(mergeErr, ErrCheckStatusHeld) || errors.Is(mergeErr, ErrCheckStatusPending) || errors.Is(mergeErr, store.ErrRiskApprovalsRequired) || errors.Is(mergeErr, ErrKitChangeHeld) {
			return false, nil
		}
		// A stale approval or a queued task is no work of a read that met
		// another pull request, so the refusal goes to the log.
		var unrecorded *unrecordedMergeReadError
		if errors.As(mergeErr, &unrecorded) {
			return false, mergeErr
		}
		after, err := d.Store.GetTask(ctx, task.ID)
		if err != nil {
			return false, err
		}
		if after.ApprovalStale || (after.State == core.TaskQueued && after.State != before) {
			return true, nil
		}
		return false, mergeErr
	}
	after, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return false, err
	}
	return before != after.State || after.State == core.TaskMerged, nil
}

// ErrMergeReadinessPending reports that GitHub has not settled the pull
// request's mergeability; a webhook delivery retries it
// (component-submission-merge, Merge readiness from webhook deliveries).
var ErrMergeReadinessPending = errors.New("merge readiness is still pending")

// errMergeIneligible marks a definitive merge refusal: the merge path has
// recorded it, and only a later change can make the task mergeable.
var errMergeIneligible = errors.New("merge is not eligible")

type ineligibleMergeError struct{ err error }

func (e *ineligibleMergeError) Error() string        { return e.err.Error() }
func (e *ineligibleMergeError) Unwrap() error        { return e.err }
func (e *ineligibleMergeError) Is(target error) bool { return target == errMergeIneligible }

// MergeRouteRefusal reports whether a merge or conflict-fix error is a refusal
// or a forge failure, which the route answers with 409 and the error's text so
// its remedy stands (req-delivery-and-forge AC-1.4, AC-1.8). Any other error is
// a store failure, which answers the generic 500 (DEC-105(1), (2)).
func MergeRouteRefusal(err error) bool {
	if err == nil || errors.Is(err, store.ErrBackendOperation) {
		return false
	}
	var invalid *core.ErrInvalidTransition
	var notReady *ErrGateMergeNotReady
	var refusal *core.Refusal
	switch {
	case errors.As(err, &invalid), errors.As(err, &notReady), errors.As(err, &refusal), github.ErrorCategory(err) != "":
		return true
	}
	for _, refusal := range []error{
		errMergeIneligible, store.ErrRefusal, ErrConflictFixPending, ErrMergeReadinessPending,
		ErrCheckStatusHeld, ErrCheckStatusPending, ErrCheckStatusUnread,
		ErrPullRequestNotConflicting, ErrConflictFixNotDispatched, ErrGateMergeRefused, ErrGateMergeUnconfirmed,
		ErrReviewedHeadUnavailable, store.ErrConflictReviewRecovery, store.ErrDispatchJobConflict, store.ErrTaskTerminal, store.ErrNotFound,
	} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// PullRequestNotMergeableCode is the stable code of a merge refused because
// the forge reports the pull request in a state other than mergeable
// (req-refusal-next-step AC-1.3).
const PullRequestNotMergeableCode = "pull_request_not_mergeable"

// pullRequestNotMergeable wraps the recorded ineligible merge error in its
// refusal: the forge's state, that Conveyor did not merge, and the task status
// read as the next step (req-refusal-next-step AC-1.1, AC-1.5; DEC-184(1);
// feature-refusal-next-step change 1). Only a definitive ineligible result is
// wrapped, so a failed merge.failed write stays a store failure.
func pullRequestNotMergeable(mergeErr error, taskID, repository string, number int, state string) error {
	var ineligible *ineligibleMergeError
	if !errors.As(mergeErr, &ineligible) {
		return mergeErr
	}
	if state == "" {
		state = "no mergeable state"
	}
	return core.NewRefusal(mergeErr, PullRequestNotMergeableCode,
		fmt.Sprintf("The forge reports %s for pull request %s#%d.", state, repository, number),
		"Conveyor did not merge the pull request.",
		store.TaskStatusStep(taskID))
}

func ineligibleMerge(err error) error {
	if err == nil {
		return nil
	}
	return &ineligibleMergeError{err}
}

// recordIneligibleMerge records a definitive refusal as merge.failed and
// marks it ineligible; a failed record stays a retryable store failure.
func (d *Dispatcher) recordIneligibleMerge(ctx context.Context, task core.Task, reason string, mergeErr error, author core.ForgeAuthoringIdentity) error {
	err := d.recordMergeFailureEvent(ctx, task, reason, mergeErr, author)
	if err == mergeErr {
		return mergeFailureRefusal(reason, task.ID, ineligibleMerge(err))
	}
	return err
}

func (d *Dispatcher) confirmTaskMerged(ctx context.Context, taskID string) error {
	return d.confirmTaskMergedWithApproval(ctx, taskID, nil)
}

// confirmTaskMergedWithApproval completes a confirmed merge and, when final
// is set, records the approval that completes an enforcing task's count in
// the same transaction (req-risk-based-review AC-8.7).
func (d *Dispatcher) confirmTaskMergedWithApproval(ctx context.Context, taskID string, final *core.TaskApproval) error {
	return d.confirmTaskMergedWith(ctx, taskID, final, nil)
}

// confirmTaskMergedWith completes a confirmed or observed merge. bypass, when
// set, is appended as merge.bypass_recorded in the completing transaction;
// such a completion carries no final approval.
func (d *Dispatcher) confirmTaskMergedWith(ctx context.Context, taskID string, final *core.TaskApproval, bypass *core.MergeBypass) error {
	// The task transition atomically resumes dependent queue clocks. Worker
	// polling discovers the now-claimable order; the old durable-queue nudge
	// was a no-op because the existing stage order already owns dispatch.
	current, err := d.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	command := core.TaskMergeConfirm
	if current.State != core.TaskApproved {
		command = core.TaskMergeRecover
	}
	if bypass != nil {
		_, err = taskops.New(d.Store).Perform(ctx, taskID, taskops.Command{Kind: command, ProjectStages: true, Bypass: bypass})
		return observedDecisionsRefusal(err)
	}
	if final == nil {
		return observedDecisionsRefusal(d.transition(ctx, taskID, command, "", ""))
	}
	final.TaskID = taskID
	if final.UserID != "" {
		// The approval event names the approving person as its actor.
		ctx = store.WithActor(ctx, core.Actor{ID: store.UserActorID(final.UserID), Role: core.ActorUser})
	}
	_, err = taskops.New(d.Store).Perform(ctx, taskID, taskops.Command{Kind: command, ProjectStages: true, FinalApproval: final})
	return observedDecisionsRefusal(err)
}

func (d *Dispatcher) recordMergeFailureWithAuthor(ctx context.Context, task core.Task, reason string, mergeErr error, author core.ForgeAuthoringIdentity) error {
	err := d.recordMergeFailureEvent(ctx, task, reason, mergeErr, author)
	if err == mergeErr {
		// The failure is recorded: a refusal gets its typed shape by the
		// recorded reason, and the event keeps the earlier text
		// (req-refusal-next-step AC-1.1, AC-1.3).
		return mergeFailureRefusal(reason, task.ID, err)
	}
	return err
}

// recordMergeFailureEvent appends merge.failed with mergeErr's text and
// returns mergeErr, or the failed write joined to it.
func (d *Dispatcher) recordMergeFailureEvent(ctx context.Context, task core.Task, reason string, mergeErr error, author core.ForgeAuthoringIdentity) error {
	payload := map[string]any{"reason_code": reason, "error": mergeErr.Error()}
	if category := github.ErrorCategory(mergeErr); category != "" {
		payload["forge_error_category"] = category
	}
	if author.Class != "" {
		payload["forge_author_class"] = author.Class
	}
	if author.UserID != "" {
		payload["forge_author_user_id"] = author.UserID
		payload["approving_operator_user_id"] = author.UserID
		payload["approving_operator_display_name"] = author.DisplayName
	}
	// A merge failure can open forge_failure (component-operator-
	// notifications invariant 13).
	if err := d.appendWatched(ctx, core.Event{TaskID: task.ID, Kind: "merge.failed", Payload: core.JSONPayload(payload)}); err != nil {
		return &unrecordedMergeFailureError{failure: mergeErr, err: err}
	}
	return mergeErr
}

// unrecordedMergeFailureError reports a merge failure whose merge.failed event
// could not be written. It unwraps to the failed write alone, so the caller
// answers it as a store failure. A start-up pass takes the two apart to report a
// read once.
type unrecordedMergeFailureError struct{ failure, err error }

func (e *unrecordedMergeFailureError) Error() string {
	return fmt.Sprintf("%v; record merge failure: %v", e.failure, e.err)
}
func (e *unrecordedMergeFailureError) Unwrap() error { return e.err }

func addForgeAuthor(payload map[string]any, author core.ForgeAuthoringIdentity) {
	payload["forge_author_class"] = author.Class
	if author.UserID != "" {
		payload["forge_author_user_id"] = author.UserID
		payload["approving_operator_user_id"] = author.UserID
		payload["approving_operator_display_name"] = author.DisplayName
	}
}

func (d *Dispatcher) mergeAuthor(ctx context.Context, task core.Task) (core.ForgeAuthoringIdentity, string, error) {
	author := core.ForgeAuthoringIdentity{Class: core.ForgeAuthorWorkspace}
	userID, ok, err := store.ApprovingOperatorUserID(ctx, d.Store, task.ID)
	if err != nil {
		return author, "", fmt.Errorf("resolve approving operator: %w", err)
	}
	if !ok || strings.TrimSpace(userID) == "" {
		if task.MergeApproval {
			return author, "", github.PermissionError(fmt.Errorf("merge requires the approving operator identity"))
		}
		return author, "", nil
	}
	identities, ok := d.Store.(store.CallerIdentityStore)
	if !ok {
		return author, "", fmt.Errorf("approving operator identity store is unavailable")
	}
	identity, err := store.GitAuthorForUser(ctx, identities, userID)
	if err != nil {
		return author, "", err
	}
	if strings.ContainsAny(identity.Name+identity.Email, "\r\n") {
		return author, "", store.Refusef("approving operator identity contains a newline")
	}
	author.UserID, author.DisplayName = userID, identity.Name
	return author, fmt.Sprintf("Approved-by: %s <%s>", identity.Name, identity.Email), nil
}

// riskMergeRefusal reads an enforcing task's ratings, authors, and live
// trust list and returns the refusal of the factory's automatic merge, or
// nil. Any required human approval refuses it, and so does any untrusted
// author at every tier (req-risk-based-review AC-8.2, AC-9.2). A task whose
// frozen mode is not enforce reads nothing (AC-1.1). A person's merge is
// decided by riskOperatorMergeLocked instead.
func (d *Dispatcher) riskMergeRefusal(ctx context.Context, task core.Task, automatic bool) error {
	if !task.SetupContract.Risk.Enforcing() || !automatic {
		return nil
	}
	evaluation, err := d.EvaluateApprovals(ctx, task, "")
	if err != nil {
		return err
	}
	if evaluation.Status.Required < 1 {
		return nil
	}
	// A hold is a definitive answer: no automatic retry merges past it.
	return ineligibleMerge(&store.RiskApprovalsRequiredError{Required: evaluation.Status.Required, Tier: evaluation.Tier, Automatic: true})
}
