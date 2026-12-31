package dispatch

// The one-act operator merge at the merge_approval gate (DEC-64(1)-(7),(9);
// component-submission-merge; component-task-lifecycle).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	github "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// ErrGateMergeNotReady refuses a one-act gate merge whose readiness peek is
// not MERGEABLE. Nothing is appended and the gate stays pending (DEC-64(2,3)).
//
// Refresh names what a STALE refusal started: the act found a pull request
// head that moved past the reviewed head, recorded no approval, and started
// the review of the new commits, or moved the reviewed head under a frozen
// refresh scope none (req-review-gates-evidence AC-4.7; DEC-185(3)). An
// empty Refresh started nothing.
//
// Cause names what made an UNKNOWN readiness unknown when the act knows it, so
// its refusal states that cause (req-refusal-next-step AC-1.3). It changes no
// readiness state and no peek.
type ErrGateMergeNotReady struct {
	State   string
	Refresh GateRefreshOutcome
	Cause   GateUnknownCause
	// Kits is the comparison behind a KIT_CHANGE_HELD state.
	Kits *VerificationKitChanges
	// causeErr is the failed read that left Cause empty. It never reaches the
	// caller's answer; it only keeps the act from queueing a policy status.
	causeErr error
}

func (e *ErrGateMergeNotReady) Error() string {
	switch e.Refresh {
	case GateRefreshStarted:
		return GateRefreshStartedMessage
	case GateRefreshSkipped:
		return GateRefreshSkippedMessage
	}
	return "merge is not offered: readiness " + e.State
}

// ErrGateMergeRefused marks a definitive forge refusal of a one-act gate
// merge, recorded as merge.failed{forge_merge_failed} (DEC-64(6)).
var ErrGateMergeRefused = errors.New("the forge refused the merge")

// ErrGateMergeUnconfirmed marks a one-act gate merge the forge did not
// confirm at the reviewed head, recorded as merge.failed{merge_unconfirmed}
// or {merge_verification_failed}; the gate stays pending (DEC-64(6)).
var ErrGateMergeUnconfirmed = errors.New("merge was not confirmed by the forge")

// gateMergeRequest is the operator act a pending merge.requested records at
// the current merge_approval gate episode (DEC-64(7)).
type gateMergeRequest struct {
	OperatorUserID string
	DisplayName    string
	HeadSHA        string
}

// pendingGateMergeRequest returns the latest merge.requested at the current
// merge_approval gate episode: after the latest task.state_changed with
// command gate.merge. A later merge.failed{forge_merge_failed} answers it;
// unconfirmed and verification failures leave it pending, so a later forge
// observation at its head still credits the requester (DEC-64(6,7); R4).
func pendingGateMergeRequest(events []core.Event) (gateMergeRequest, bool) {
	start := -1
	for i := len(events) - 1; i >= 0 && start < 0; i-- {
		if events[i].Kind != "task.state_changed" {
			continue
		}
		var changed struct {
			Command core.TaskCommand `json:"command"`
		}
		if json.Unmarshal(events[i].Payload, &changed) == nil && changed.Command == core.TaskGateMerge {
			start = i
		}
	}
	if start < 0 {
		return gateMergeRequest{}, false
	}
	var request gateMergeRequest
	pending := false
	for _, event := range events[start+1:] {
		switch event.Kind {
		case "merge.requested":
			var payload struct {
				GateKind    core.GateKind `json:"gate_kind"`
				Head        string        `json:"head_sha"`
				UserID      string        `json:"approving_operator_user_id"`
				DisplayName string        `json:"approving_operator_display_name"`
			}
			if json.Unmarshal(event.Payload, &payload) != nil || payload.GateKind != core.GateKindMergeApproval || payload.Head == "" || payload.UserID == "" {
				continue
			}
			request, pending = gateMergeRequest{OperatorUserID: payload.UserID, DisplayName: payload.DisplayName, HeadSHA: payload.Head}, true
		case "merge.failed":
			var payload struct {
				Reason string `json:"reason_code"`
			}
			if pending && json.Unmarshal(event.Payload, &payload) == nil && payload.Reason == "forge_merge_failed" {
				pending = false
			}
		}
	}
	return request, pending
}

// gateReviewedHead is the head the merge_approval gate offers to merge.
func (d *Dispatcher) gateReviewedHead(ctx context.Context, task core.Task) (string, error) {
	if head := strings.TrimSpace(task.ReviewedHeadSHA); head != "" {
		return head, nil
	}
	head, err := d.reviewedHeadFromEvents(ctx, task.ID)
	return strings.TrimSpace(head), err
}

// peekGateMergeReadinessLocked classifies a merge_approval gate's unmerged
// pull request without side effects: it appends nothing, dispatches nothing,
// and begins no refresh (DEC-64(2,3); DEC-61). An active conflict-fix order
// or an unreadable head is UNKNOWN; a head other than the reviewed head is
// STALE.
//
// A pull request that can merge on GitHub and changes an approved verification
// kit without a person's approval is KIT_CHANGE_HELD, with the comparison.
func (d *Dispatcher) peekGateMergeReadinessLocked(ctx context.Context, task core.Task, pr github.PullRequest) (string, *VerificationKitChanges, error) {
	if _, active, err := d.activeImplementationWorkOrder(ctx, task.ID, "merge-conflict"); err != nil {
		return "", nil, err
	} else if active {
		return "UNKNOWN", nil, nil
	}
	reviewed, err := d.gateReviewedHead(ctx, task)
	if err != nil {
		return "", nil, err
	}
	if reviewed == "" || pr.HeadSHA == "" {
		return "UNKNOWN", nil, nil
	}
	if pr.HeadSHA != reviewed {
		return "STALE", nil, nil
	}
	switch pr.Mergeable {
	case "MERGEABLE":
		kits, err := d.gateKitChanges(ctx, task, pr)
		if err != nil {
			return "", nil, err
		}
		if kits != nil {
			return MergeReadinessKitChanges, kits, nil
		}
		return pr.Mergeable, nil, nil
	case "CONFLICTING":
		return pr.Mergeable, nil, nil
	}
	return "UNKNOWN", nil, nil
}

// gateKitChanges returns the comparison that holds the gate's merge, or nil.
func (d *Dispatcher) gateKitChanges(ctx context.Context, task core.Task, pr github.PullRequest) (*VerificationKitChanges, error) {
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return nil, err
	}
	repo, _ := cfg.Repo(task.Repo)
	changes, err := d.kitChanges(ctx, task, repo.GitHub, pr)
	if err != nil || !changes.Held() {
		return nil, err
	}
	return &changes, nil
}

// MergeAtGate is the one-act operator merge at the merge_approval gate
// (DEC-64(1)-(6); component-submission-merge). Under the task side-effect
// lock it requests the forge merge of the reviewed head and, only once the
// forge confirms that head merged, records the operator's approval, the
// confirmation, and intervention.merge in one store transaction. Every
// failure leaves the gate pending with no intervention.
func (d *Dispatcher) MergeAtGate(ctx context.Context, task core.Task, actor core.Actor) (core.Task, error) {
	var out core.Task
	err := d.withTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		var lockedErr error
		lockedErr = store.WithTaskDecisionReplacements(lockedCtx, d.Store, task.ID, func(ctx context.Context) (err error) {
			out, err = d.mergeAtGateLocked(ctx, task.ID, actor)
			return err
		})
		// The act may record an approval, a merge, or neither; the policy
		// status follows what the head has now (req-risk-based-review
		// AC-10.1).
		d.syncReviewPolicyStatusUnlessUnread(lockedCtx, task, lockedErr)
		return lockedErr
	})
	return out, err
}

// gateUnknownCause names what made a readiness peek UNKNOWN, by the peek's
// own conditions: an open conflict fix, or a reviewed or pull request head
// that Conveyor does not know. It returns empty for any other state and for
// the forge's own unknown answer. A failed read names no cause: the refusal
// stands without one, the log keeps the failure, and the returned error lets
// the act leave the policy status alone.
func (d *Dispatcher) gateUnknownCause(ctx context.Context, task core.Task, pr github.PullRequest, state string) (GateUnknownCause, error) {
	if state != "UNKNOWN" {
		return "", nil
	}
	_, active, err := d.activeImplementationWorkOrder(ctx, task.ID, "merge-conflict")
	if err != nil {
		log.Printf("gate readiness cause for %s: read the open conflict fix: %s", task.ID, store.DriverLogMessage(err.Error()))
		return "", err
	}
	if active {
		return GateUnknownFixPending, nil
	}
	reviewed, err := d.gateReviewedHead(ctx, task)
	if err != nil {
		log.Printf("gate readiness cause for %s: %s", task.ID, store.DriverLogMessage(err.Error()))
		return "", err
	}
	if reviewed == "" || pr.HeadSHA == "" {
		return GateUnknownHeadMissing, nil
	}
	return "", nil
}

func (d *Dispatcher) mergeAtGateLocked(ctx context.Context, taskID string, actor core.Actor) (core.Task, error) {
	current, err := d.Store.GetTask(ctx, taskID)
	if err != nil {
		return core.Task{}, err
	}
	if current.State == core.TaskMerged {
		// A repeated act answers the merged task and appends nothing (R3).
		return current, nil
	}
	if _, err = core.TransitionGateMerge(current.State, current.GateKind); err != nil {
		return core.Task{}, err
	}
	author, message, err := d.gateMergeAuthor(ctx, actor)
	if err != nil {
		return core.Task{}, err
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return core.Task{}, err
	}
	repo, ok := cfg.Repo(current.Repo)
	if !ok || strings.TrimSpace(repo.GitHub) == "" {
		return core.Task{}, &ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownRepoUnavailable}
	}
	pr, err := d.readPullRequestMergeability(ctx, repo.GitHub, current.Branch)
	if err != nil {
		log.Printf("gate merge readiness for %s: %v", current.ID, err)
		return core.Task{}, &ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownPRUnreadable}
	}
	if pr.Merged {
		return d.reconcileGateMergedLocked(ctx, current, repo.GitHub, pr)
	}
	// A head that moved past the reviewed head starts the review of the new
	// commits before any risk count or merge request, and the act records
	// nothing (req-review-gates-evidence AC-4.7; DEC-185(3)).
	if err = d.refuseMovedGateHeadLocked(ctx, current, pr); err != nil {
		return core.Task{}, err
	}
	state, kits, err := d.peekGateMergeReadinessLocked(ctx, current, pr)
	if err != nil {
		return core.Task{}, err
	}
	if state != "MERGEABLE" {
		cause, causeErr := d.gateUnknownCause(ctx, current, pr, state)
		return core.Task{}, &ErrGateMergeNotReady{State: state, Cause: cause, Kits: kits, causeErr: causeErr}
	}
	// An enforcing task counts approvals after the readiness peek: a merge
	// short of the required number records the person's approval and lands
	// nothing, and only an approval that completes every requirement goes on
	// to the forge (req-risk-based-review AC-8.7; req-review-gates-evidence
	// AC-1.3; DEC-124).
	final, err := d.riskOperatorMergeLocked(ctx, current, actor, pr)
	if err != nil {
		// An approval recorded before the failure is a committed merge act
		// (component-operator-notifications invariant 17). A pending result
		// keeps its own Recorded flag.
		var recorded *ApprovalRecordedError
		if errors.As(err, &recorded) {
			return core.Task{}, &MergeAttemptRecordedError{Err: err}
		}
		return core.Task{}, err
	}
	if err = d.refuseUnsettledDecisions(ctx, current); err != nil {
		return core.Task{}, err
	}
	head := pr.HeadSHA
	// The policy status success precedes the merge request, evaluated with
	// the acting person's provisional final approval. A failed publication
	// sends no request, records no approval, and leaves the gate pending
	// (req-risk-based-review AC-10.2, AC-8.7; component-submission-merge
	// invariant 65).
	if err = d.publishPolicySuccessBeforeMergeLocked(ctx, current, repo.GitHub, head, actorUserID(ctx, actor), author); err != nil {
		return core.Task{}, err
	}
	requestPayload := map[string]any{"repository": repo.GitHub, "pull_request": pr.Number, "url": pr.URL, "head_sha": head, "gate_kind": core.GateKindMergeApproval}
	addForgeAuthor(requestPayload, author)
	if err = d.Store.AppendEvent(ctx, core.Event{TaskID: current.ID, Kind: "merge.requested", Payload: core.JSONPayload(requestPayload)}); err != nil {
		return core.Task{}, err
	}
	// merge.requested is committed: every later failure, merge.failed,
	// refused, and unconfirmed outcomes included, carries the merge act's
	// commit (MergeAttemptRecordedError; component-operator-notifications
	// invariant 17).
	// The forge merges only the reviewed head (DEC-64(5)).
	mergeCtx := github.WithExpectedHead(github.WithMergeMessage(ctx, message), head)
	if err = d.RequestMerge(mergeCtx, repo.GitHub, pr.Number); err != nil {
		// Only a definitive refusal answers the request; a transport or 5xx
		// failure may hide a landed merge, so the request stays pending (R2).
		if github.MergeRefused(err) {
			return core.Task{}, &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "forge_merge_failed", fmt.Errorf("%w: pull request %s#%d: %w", ErrGateMergeRefused, repo.GitHub, pr.Number, err), author)}
		}
		return core.Task{}, &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "merge_unconfirmed", fmt.Errorf("%w: pull request %s#%d: %w", ErrGateMergeUnconfirmed, repo.GitHub, pr.Number, err), author)}
	}
	confirmed, err := d.ViewPullRequest(ctx, repo.GitHub, current.Branch)
	if err != nil {
		return core.Task{}, &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "merge_unconfirmed", fmt.Errorf("%w: could not re-read pull request %s#%d: %w", ErrGateMergeUnconfirmed, repo.GitHub, pr.Number, err), author)}
	}
	if !confirmed.Merged {
		return core.Task{}, &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "merge_unconfirmed", fmt.Errorf("%w: pull request %s#%d is not merged", ErrGateMergeUnconfirmed, repo.GitHub, pr.Number), author)}
	}
	if confirmed.HeadSHA != head || confirmed.MergeCommitSHA == "" {
		// The kind names which cause the read found; the recorded reason
		// and text are unchanged (req-refusal-next-step AC-1.3).
		kind := uncertainCommitMissing
		if confirmed.HeadSHA != head {
			kind = uncertainHeadMismatch
		}
		return core.Task{}, &MergeAttemptRecordedError{Err: d.recordMergeFailureWithAuthor(ctx, current, "merge_verification_failed", uncertain(kind, fmt.Errorf("%w: pull request %s#%d merged at %q with merge commit %q, not reviewed head %s", ErrGateMergeUnconfirmed, repo.GitHub, pr.Number, confirmed.HeadSHA, confirmed.MergeCommitSHA, head)), author)}
	}
	merged, err := d.completeGateMergeLocked(ctx, current, repo.GitHub, confirmed, author, final)
	if err != nil {
		return merged, &MergeAttemptRecordedError{Err: err}
	}
	return merged, nil
}

// reconcileGateMergedLocked runs the shared observed-merge reconcile for a
// gate whose pull request is already merged when the act arrives.
func (d *Dispatcher) reconcileGateMergedLocked(ctx context.Context, current core.Task, githubRepo string, pr github.PullRequest) (core.Task, error) {
	head, eligible, err := d.observedMergeExpectedHead(ctx, current)
	if err != nil {
		return core.Task{}, err
	}
	if !eligible || pr.MergeCommitSHA == "" {
		return core.Task{}, &ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownHeadMissing}
	}
	matched, err := d.reconcileForgeMergeLocked(ctx, current, githubRepo, pr, head, "merged_outside_conveyor")
	if err != nil {
		return core.Task{}, err
	}
	if !matched {
		return core.Task{}, &ErrGateMergeNotReady{State: "MERGED_HEAD_MISMATCH"}
	}
	return d.Store.GetTask(ctx, current.ID)
}

// gateMergeAuthor resolves the acting operator, not the latest approver, as
// the forge author and Approved-by trailer (DEC-64(4); DEC-59). An agent
// credential acts only as its owning operator (DEC-45; DEC-64(9)).
func (d *Dispatcher) gateMergeAuthor(ctx context.Context, actor core.Actor) (core.ForgeAuthoringIdentity, string, error) {
	author := core.ForgeAuthoringIdentity{Class: core.ForgeAuthorApprovingOperator}
	userID := ""
	if id, ok := strings.CutPrefix(actor.ID, "user:"); ok {
		userID = strings.TrimSpace(id)
	} else if credential, ok := store.CredentialFromContext(ctx); ok {
		userID = strings.TrimSpace(credential.OwnerUserID)
	}
	if userID == "" {
		return author, "", github.PermissionError(fmt.Errorf("merge requires an operator identity"))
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

// completeGateMergeLocked commits a confirmed gate merge in one store
// transaction: the operator's approve intervention bound to the merged
// reviewed head, merge.confirmed, and intervention.merge (DEC-64(1,7)).
// The intervention carries the operator as its actor.
//
// final, when set, is the approval that completes an enforcing task's count;
// it commits in the same transaction (req-risk-based-review AC-8.7).
func (d *Dispatcher) completeGateMergeLocked(ctx context.Context, current core.Task, githubRepo string, pr github.PullRequest, author core.ForgeAuthoringIdentity, final *core.TaskApproval) (core.Task, error) {
	payload := map[string]any{
		"repository": githubRepo, "pull_request": pr.Number, "url": pr.URL,
		"base_sha": pr.BaseSHA, "head_sha": pr.HeadSHA, "merged_by": pr.MergedBy,
		"merge_commit_sha": pr.MergeCommitSHA, "gate_kind": core.GateKindMergeApproval,
	}
	addForgeAuthor(payload, author)
	operatorCtx := store.WithActor(ctx, core.Actor{ID: store.UserActorID(author.UserID), Role: core.ActorUser})
	intervention := core.Intervention{TaskID: current.ID, Action: core.InterventionApprove, ReasonCode: "merge-at-gate"}
	if final != nil {
		final.TaskID = current.ID
	}
	out, err := taskops.New(d.Store).MergeAtGateWithApproval(operatorCtx, intervention, pr.HeadSHA, core.Event{TaskID: current.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(payload)}, final)
	if err != nil {
		return core.Task{}, err
	}
	d.observeConfirmedMerge(ctx, out, githubRepo, pr, "merge.confirmed")
	d.deleteMergedTaskBranch(ctx, out, githubRepo, pr)
	return out, nil
}

// creditPendingGateMergeLocked completes an observed merge_approval gate
// merge through intervention.merge when a pending request at the merged
// reviewed head exists (DEC-64(7)). It reports false when the DEC-66 recover
// path must run instead.
func (d *Dispatcher) creditPendingGateMergeLocked(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest, events []core.Event) (bool, error) {
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval || pr.MergeCommitSHA == "" {
		return false, nil
	}
	request, pending := pendingGateMergeRequest(events)
	if !pending || request.HeadSHA != pr.HeadSHA {
		return false, nil
	}
	// Answering "no credit" after a failed read would record the person's own
	// merge as one made outside Conveyor.
	reviewed, err := d.gateReviewedHead(ctx, task)
	if err != nil {
		return false, err
	}
	if request.HeadSHA != reviewed {
		return false, nil
	}
	author := core.ForgeAuthoringIdentity{Class: core.ForgeAuthorApprovingOperator, UserID: request.OperatorUserID, DisplayName: request.DisplayName}
	// The requester's approval completes the count with the reconciled merge
	// (req-risk-based-review AC-8.7).
	final, err := d.pendingFinalApproval(ctx, task, request.OperatorUserID, pr.HeadSHA)
	if err != nil {
		return false, err
	}
	if _, err := d.completeGateMergeLocked(ctx, task, githubRepo, pr, author, final); err != nil {
		return false, err
	}
	return true, nil
}

// creditVisibleGateMergeLocked reads the pull request only when the gate has
// a pending one-act request, and credits that request when its head merged.
func (d *Dispatcher) creditVisibleGateMergeLocked(ctx context.Context, task core.Task) (bool, error) {
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval {
		return false, nil
	}
	events, err := d.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return false, err
	}
	request, pending := pendingGateMergeRequest(events)
	if !pending {
		return false, nil
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return false, err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || repo.GitHub == "" {
		return false, nil
	}
	pr, err := d.ViewPullRequest(ctx, repo.GitHub, task.Branch)
	if err != nil || !pr.Merged {
		return false, nil
	}
	if !task.SetupContract.Risk.Enforcing() {
		return d.creditPendingGateMergeLocked(ctx, task, repo.GitHub, pr, events)
	}
	// An enforcing task completes through the shared observed-merge path,
	// which evaluates the requirements at the merged head before any credit
	// and records a bypass when they are unmet (component-submission-merge
	// invariants 49 and 66).
	head, eligible, err := d.observedMergeExpectedHead(ctx, task)
	if err != nil {
		return false, err
	}
	if !eligible || pr.MergeCommitSHA == "" || request.HeadSHA != pr.HeadSHA || head != pr.HeadSHA {
		return false, nil
	}
	return d.reconcileForgeMergeLocked(ctx, task, repo.GitHub, pr, head, "merged_outside_conveyor")
}

// The refresh started at the merge_approval gate (req-review-gates-evidence
// AC-4.2, AC-4.7; DEC-185(3); feature-stops-clear-themselves change 3). When
// a task waits at merge_approval and its pull request head differs from the
// reviewed head, the sweep, a check delivery, a push to the base branch, and
// a refused merge or approve act start the refresh review of the new commits
// from the reviewed head. The refresh records no approval and binds no
// approved head. The gate peek and every read start nothing, and a conflict
// at the gate starts no fix (DEC-64(4)).

// GateRefreshOutcome names what a moved head at the merge_approval gate
// started. The empty outcome started nothing.
type GateRefreshOutcome string

const (
	// GateRefreshStarted marks the review, or the verification first, of
	// the new commits as started: the task left the gate for the queue.
	GateRefreshStarted GateRefreshOutcome = "review_started"
	// GateRefreshSkipped marks a frozen refresh scope none that skipped as
	// clean-update: the reviewed head moved and the task stays at the gate.
	GateRefreshSkipped GateRefreshOutcome = "reviewed_head_updated"
)

// GateRefreshStartedMessage is the refusal of a merge or approve act that
// found a moved head and started its review (req-review-gates-evidence
// AC-4.7).
const GateRefreshStartedMessage = "The pull request changed. Conveyor started reviewing the new commits. The merge card will return after review passes."

// GateRefreshSkippedMessage is the refusal of a merge or approve act that
// found a moved head under a frozen refresh scope none: no review ran, and
// the gate now offers the new head.
const GateRefreshSkippedMessage = "The pull request changed. Conveyor updated the reviewed head without another review. Check the merge card again."

// gateRefreshRefusal is the refusal of a merge or approve act that found a
// moved head: readiness STALE with what the act started.
func gateRefreshRefusal(outcome GateRefreshOutcome) *ErrGateMergeNotReady {
	return &ErrGateMergeNotReady{State: "STALE", Refresh: outcome}
}

// refreshMovedGateHeadLocked is the one locked gate step that the sweep, a
// check delivery, a push to the base branch, and the merge and approve acts
// share. The caller holds the task side-effect lock and passes the task and
// the pull request it read under that lock. It starts the refresh only for
// an unmerged task waiting at merge_approval whose nonempty pull request
// head differs from the nonempty reviewed head, and only while no
// conflict-fix order is active. A moved head comes before mergeability, and
// a conflict alone starts nothing.
func (d *Dispatcher) refreshMovedGateHeadLocked(ctx context.Context, task core.Task, pr github.PullRequest) (GateRefreshOutcome, error) {
	if !store.AtMergeApprovalGate(task) || pr.Merged {
		return "", nil
	}
	if _, active, err := d.activeImplementationWorkOrder(ctx, task.ID, "merge-conflict"); err != nil {
		return "", err
	} else if active {
		return "", nil
	}
	reviewed, err := d.gateReviewedHead(ctx, task)
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(pr.HeadSHA)
	if reviewed == "" || head == "" || reviewed == head {
		return "", nil
	}
	_, outcome, err := d.beginRefreshOutcomeLocked(ctx, task, pr, "head-changed", false)
	return outcome, err
}

// beginGateRefreshLocked completes beginRefreshOutcomeLocked for a task at
// the merge_approval gate, after the documentation evidence, the path
// rating, and the risk order of a reviewing scope are recorded.
//
// A frozen scope none that skips as clean-update moves the reviewed head
// only. Under enforce the new head still gets its risk order, so approvals
// of the old head stop counting.
//
// Otherwise one lifecycle command marks the reviewed head stale and leaves
// the gate for the queue in the same transaction (refresh.review with the
// gate stale mark). The round or the verification of the new head is then
// dispatched as for an approved task; a dispatch failure leaves durable
// queued work for the queue to retry.
func (d *Dispatcher) beginGateRefreshLocked(ctx context.Context, cfg *config.Config, task core.Task, observed github.PullRequest, rated refreshPathRead, refresh taskops.GateRefresh, skipped bool) (GateRefreshOutcome, error) {
	if task.SetupContract.Risk.Enforcing() && strings.TrimSpace(observed.BaseSHA) == "" {
		// An enforcing head change needs the pull request base for its risk
		// order; without it nothing proceeds (req-risk-based-review AC-5.8).
		return "", fmt.Errorf("task %s: the pull request base is unavailable for the risk order of head %s", task.ID, observed.HeadSHA)
	}
	if skipped {
		if task.SetupContract.Risk.Enforcing() {
			if err := d.ensureRefreshHeadRiskOrder(ctx, cfg, task, observed, rated); err != nil {
				return "", err
			}
		}
		if err := d.Store.SkipTaskRefresh(ctx, task.ID, refresh.Head, "clean-update"); err != nil {
			return "", err
		}
		return GateRefreshSkipped, nil
	}
	nextStage := core.StageReview
	if task.SetupContract.VerifyStage {
		nextStage = core.StageVerify
	}
	outcome, err := taskops.New(d.Store).Perform(ctx, task.ID, taskops.Command{
		Kind: core.TaskRefreshReview, NextStage: nextStage, ProjectStages: true, GateRefresh: &refresh,
	})
	if err != nil {
		return "", err
	}
	if outcome.NoOp {
		// Another observer or a competing act moved the gate on first.
		return "", nil
	}
	if !outcome.Enqueued {
		d.Enqueue(ctx, task.ID)
	}
	current, err := d.Store.GetTask(ctx, task.ID)
	if err != nil {
		return GateRefreshStarted, err
	}
	if current.State != core.TaskQueued {
		return GateRefreshStarted, nil
	}
	if current.NextStage == core.StageVerify {
		// The caller observed this head under the task lock, so the
		// pre-dispatch base check is skipped here.
		return GateRefreshStarted, d.dispatchSnapshot(ctx, current, false)
	}
	return GateRefreshStarted, d.createReviewRound(ctx, cfg, current, cfg.Routing.Stages[string(core.StageReview)])
}

// refuseMovedGateHeadLocked is the merge and approve acts' step: when the
// pull request head moved past the reviewed head of a task at the gate, it
// starts the refresh and returns the act's STALE refusal. It returns nil when
// it started nothing, and the act's own readiness check then answers. A
// refresh that started and then failed to dispatch its round is still the
// started refusal: the queue retries the dispatch.
func (d *Dispatcher) refuseMovedGateHeadLocked(ctx context.Context, task core.Task, pr github.PullRequest) error {
	outcome, err := d.refreshMovedGateHeadLocked(ctx, task, pr)
	if err != nil {
		if outcome == "" {
			return err
		}
		log.Printf("[task %s] gate refresh of head %s started; its dispatch failed and the queue retries it: %v", task.ID, pr.HeadSHA, err)
	}
	if outcome == "" {
		return nil
	}
	return gateRefreshRefusal(outcome)
}

// refuseApproveOnMovedHeadLocked is the ordinary approve act's gate step.
// At merge_approval it reads the pull request even without a pending merge
// request, before any approval is written. A moved head starts the refresh
// and refuses the act; an unreadable pull request or head fails closed and
// records nothing. A repository without GitHub has no pull request head to
// compare, and a merged pull request takes the act's merged handling.
func (d *Dispatcher) refuseApproveOnMovedHeadLocked(ctx context.Context, task core.Task) error {
	if !store.AtMergeApprovalGate(task) {
		return nil
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || strings.TrimSpace(repo.GitHub) == "" {
		return nil
	}
	pr, err := d.readPullRequestMergeability(ctx, repo.GitHub, task.Branch)
	if err != nil {
		log.Printf("approve readiness for %s: %v", task.ID, err)
		return &ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownPRUnreadable}
	}
	if pr.Merged {
		return nil
	}
	head := strings.TrimSpace(pr.HeadSHA)
	if head == "" {
		return &ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownHeadMissing}
	}
	if err = d.refuseMovedGateHeadLocked(ctx, task, pr); err != nil {
		return err
	}
	// A moved head that started nothing, as while an active conflict-fix
	// order keeps the gate, still never lets approve bind the old reviewed
	// head. The act answers UNKNOWN, as the merge act's readiness peek does,
	// and the fix stays in control (req-review-gates-evidence AC-4.7).
	reviewed, err := d.gateReviewedHead(ctx, task)
	if err != nil {
		return err
	}
	if reviewed != head {
		return &ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownFixPending}
	}
	kits, err := d.gateKitChanges(ctx, task, pr)
	if err != nil {
		return err
	}
	if kits != nil {
		return &ErrGateMergeNotReady{State: MergeReadinessKitChanges, Kits: kits}
	}
	return nil
}

// ApplyBasePushDelivery applies a push to refs/heads/<base> to the tasks of
// the repository whose base branch is exactly that branch, because a new base
// commit is what makes an open pull request conflict:
//
//   - An approved task gets the per-task read that a check delivery gives it
//     (reconcileMergeReadinessTask). That read starts the fix of a conflict,
//     gate on or off. With the gate on it requests no merge. With the gate off
//     it is the sweep's own read, which can merge an eligible task.
//   - A task waiting at merge_approval gets the gate step alone, which starts
//     the refresh of a moved head and no conflict fix.
//
// A failure on one task is logged and the remaining tasks still apply. The
// retryable failures are returned joined, so the webhook applier retries the
// delivery.
func (d *Dispatcher) ApplyBasePushDelivery(ctx context.Context, githubRepo, ref string) error {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" {
		return nil
	}
	repo, ok, err := d.webhookRepository(ctx, githubRepo)
	if err != nil || !ok {
		return err
	}
	tasks, err := d.Store.ListTasksFiltered(ctx, store.TaskFilter{States: []core.TaskState{core.TaskApproved, core.TaskAwaiting}, Repositories: []string{repo.Name}})
	if err != nil {
		return err
	}
	var failures []error
	for _, task := range tasks {
		approved := task.State == core.TaskApproved
		if (!approved && !store.AtMergeApprovalGate(task)) || task.Repo != repo.Name || task.BaseBranch != branch {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if approved {
			_, err = d.reconcileMergeReadinessTask(ctx, task)
		} else {
			err = d.gateMergeReadinessFromPush(ctx, task, repo.GitHub)
		}
		if err != nil {
			log.Printf("[task %s] base push: %v", task.ID, err)
			if retryableMergeError(err) {
				failures = append(failures, fmt.Errorf("task %s: %w", task.ID, err))
			}
		}
	}
	return errors.Join(failures...)
}

// gateMergeReadinessFromPush reads one gate task's pull request under the
// task side-effect lock and applies the gate step.
func (d *Dispatcher) gateMergeReadinessFromPush(ctx context.Context, task core.Task, githubRepo string) error {
	return d.withTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		current, err := d.Store.GetTask(lockedCtx, task.ID)
		if err != nil {
			return err
		}
		if !store.AtMergeApprovalGate(current) {
			return nil
		}
		pr, err := d.readPullRequestMergeability(lockedCtx, githubRepo, current.Branch)
		if err != nil {
			return err
		}
		if pr.Merged {
			// A merged pull request takes the sweep's merged short-circuit.
			_, err = d.readMergeReadinessLocked(lockedCtx, current, readByDelivery)
			return err
		}
		_, err = d.refreshMovedGateHeadLocked(lockedCtx, current, pr)
		return err
	})
}
