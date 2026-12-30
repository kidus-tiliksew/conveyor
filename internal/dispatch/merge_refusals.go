package dispatch

// Typed refusals of the merge acts: the one-act gate merge, the approve and
// approvals acts at the merge gate, the approved-task merge, and the conflict
// fix (req-refusal-next-step AC-1.1, AC-1.2, AC-1.3, AC-1.5; DEC-184(1), (2);
// feature-refusal-next-step change 4). Each refusal wraps the error it
// replaces, so every errors.Is and errors.As check keeps its result, and only
// an error that the merge route already answers as a refusal is given a
// shape: a store failure stays a store failure (DEC-105(1)).

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	github "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// Stable codes of the merge refusals.
const (
	MergeReviewStartedCode        = "merge_review_started"
	MergeReviewUpdatedCode        = "merge_review_updated"
	MergeHeadChangedCode          = "merge_head_changed"
	MergeConflictingCode          = "merge_conflicting"
	MergeReadinessUnknownCode     = "merge_readiness_unknown"
	MergeRepoUnavailableCode      = "merge_repo_unavailable"
	MergePRUnreadableCode         = "merge_pr_unreadable"
	MergeFixPendingCode           = "merge_fix_pending"
	MergeHeadMissingCode          = "merge_head_missing"
	MergeMergedHeadMismatchCode   = "merge_merged_head_mismatch"
	MergeAlreadyMergedCode        = "merge_already_merged"
	MergeStaleReconciliationCode  = "merge_stale_reconciliation"
	MergeApprovalChangedCode      = "merge_approval_changed"
	MergeFixDispatchedCode        = "merge_fix_dispatched"
	MergeFixBlockedCode           = "merge_fix_blocked"
	MergeConfirmationUnreadCode   = "merge_confirmation_unread"
	MergeCommitMissingCode        = "merge_commit_missing"
	MergeNotApprovedCode          = "merge_not_approved"
	MergeNoReviewCode             = "merge_no_review"
	MergeUnsupportedRepoCode      = "merge_unsupported_repository"
	MergeMissingPRCode            = "merge_missing_pr"
	MergeLookupFailedCode         = "merge_lookup_failed"
	MergePRClosedCode             = "merge_pr_closed"
	MergeForgeRefusedCode         = "merge_forge_refused"
	MergeVerificationFailedCode   = "merge_verification_failed"
	MergeUnconfirmedCode          = "merge_unconfirmed"
	MergeCrateUpdateFailedCode    = "merge_crate_update_failed"
	MergeCrateUpdatePendingCode   = "merge_crate_update_pending"
	MergeInvalidAuthorCode        = "merge_invalid_author"
	MergeReadinessPendingCode     = "merge_readiness_pending"
	MergeNotConflictingCode       = "merge_not_conflicting"
	MergeFixNotDispatchedCode     = "merge_fix_not_dispatched"
	MergeChecksFailedCode         = "merge_checks_failed"
	MergeChecksStuckCode          = "merge_checks_stuck"
	MergeChecksPermissionCode     = "merge_checks_permission"
	MergeChecksPendingCode        = "merge_checks_pending"
	MergeChecksUnreadCode         = "merge_checks_unread"
	MergeChecksReadHoldCode       = "merge_checks_read_hold"
	MergeDecisionPendingCode      = "merge_decision_pending"
	ApprovalNotRecordedCode       = "approval_not_recorded"
	mergeUnchangedMerge           = "Conveyor did not merge the pull request."
	mergeUnchangedApproval        = "Conveyor did not record your approval."
	mergeUnchangedStale           = "Conveyor recorded no approval and did not merge."
	mergeUnchangedUncertain       = "Conveyor did not record the merge."
	mergeUnchangedConflictFix     = "Conveyor did not start a conflict fix."
	mergeRefreshReturnStepText    = "Conveyor reviews the new commits and brings the merge card back after the review passes."
	mergeCheckRerunStepText       = "Rerun or fix the named check on GitHub, or merge past it from the merge card."
	mergeConflictRequestChanges   = "Request changes on the task, so that an agent resolves the conflict."
	mergeStalePassiveMessage      = "New commits need review. Conveyor will review them and bring this card back when they pass."
	mergeReadinessUnknownMessage  = "Conveyor cannot tell whether the pull request can merge now."
	mergeMergedHeadMismatchString = "GitHub merged the pull request at a commit that is not the reviewed commit."
)

// MergeAct names the act a merge refusal refused, which states what did not
// change.
type MergeAct string

const (
	// MergeActMerge is a merge: the one-act gate merge or an approved task's
	// merge.
	MergeActMerge MergeAct = "merge"
	// MergeActApprove is an approve or an approvals act at the merge gate.
	MergeActApprove MergeAct = "approve"
	// MergeActConflictFix is the conflict fix route.
	MergeActConflictFix MergeAct = "conflict_fix"
)

func (a MergeAct) unchanged() string {
	switch a {
	case MergeActApprove:
		return mergeUnchangedApproval
	case MergeActConflictFix:
		return mergeUnchangedConflictFix
	}
	return mergeUnchangedMerge
}

// mergeStatusStep is the operator's status step for taskID.
func mergeStatusStep(taskID string) *core.RefusalStep {
	return core.StatusStep(taskID, core.RefusalOperator)
}

// GateUnknownCause names what made the gate's readiness UNKNOWN, when the act
// knows it. An empty cause is the forge's own unknown answer.
type GateUnknownCause string

const (
	GateUnknownRepoUnavailable GateUnknownCause = "repo_unavailable"
	GateUnknownPRUnreadable    GateUnknownCause = "pr_unreadable"
	GateUnknownFixPending      GateUnknownCause = "fix_pending"
	GateUnknownHeadMissing     GateUnknownCause = "head_missing"
)

// GateNotReadyRefusal is the typed refusal of a merge or approve act that the
// gate readiness refused. A STALE refusal that started the review of the new
// commits names Conveyor's step; a clean-update skip names the status read; a
// passive STALE never says that a round started (req-review-gates-evidence
// AC-4.7; DEC-185(3)). CONFLICTING names the operator's request for changes,
// which the merge card offers; it dispatches no fix at the gate (DEC-64(4)).
// UNKNOWN and MERGED_HEAD_MISMATCH name the status read and never advise
// another merge.
func GateNotReadyRefusal(e *ErrGateMergeNotReady, taskID string, act MergeAct) *core.Refusal {
	unchanged := act.unchanged()
	switch e.State {
	case "STALE":
		switch e.Refresh {
		case GateRefreshStarted:
			return core.NewRefusal(e, MergeReviewStartedCode, GateRefreshStartedMessage, mergeUnchangedStale, core.FactoryStep(mergeRefreshReturnStepText))
		case GateRefreshSkipped:
			return core.NewRefusal(e, MergeReviewUpdatedCode, GateRefreshSkippedMessage, mergeUnchangedStale, mergeStatusStep(taskID))
		}
		return core.NewRefusal(e, MergeHeadChangedCode, mergeStalePassiveMessage, unchanged, core.FactoryStep(mergeRefreshReturnStepText))
	case "CONFLICTING":
		return core.NewRefusal(e, MergeConflictingCode, "The pull request has a merge conflict with its base branch.", unchanged,
			core.OperatorStep(mergeConflictRequestChanges, "conveyor task request-changes "+taskID+" -f <feedback>"))
	case MergeReadinessKitChanges:
		if e.Kits != nil {
			refusal := e.Kits.refusal(unchanged)
			return core.NewRefusal(e, refusal.Code, refusal.Message, refusal.Unchanged, refusal.NextStep)
		}
	case "MERGED":
		return core.NewRefusal(e, MergeAlreadyMergedCode, "The pull request is already merged.", unchanged, mergeStatusStep(taskID))
	case "MERGED_HEAD_MISMATCH":
		return core.NewRefusal(e, MergeMergedHeadMismatchCode, mergeMergedHeadMismatchString, mergeUnchangedUncertain, mergeStatusStep(taskID))
	}
	switch e.Cause {
	case GateUnknownRepoUnavailable:
		return core.NewRefusal(e, MergeRepoUnavailableCode, "The repository of this task has no GitHub repository set.", unchanged, mergeStatusStep(taskID))
	case GateUnknownPRUnreadable:
		return core.NewRefusal(e, MergePRUnreadableCode, "Conveyor could not read the pull request from GitHub.", unchanged, mergeStatusStep(taskID))
	case GateUnknownFixPending:
		return core.NewRefusal(e, MergeFixPendingCode, "A conflict fix for this task is still open.", unchanged,
			core.FactoryStep("Conveyor finishes the open conflict fix and then reads the pull request again."))
	case GateUnknownHeadMissing:
		return core.NewRefusal(e, MergeHeadMissingCode, "Conveyor does not know the head commit of the pull request or the reviewed commit.", unchanged, mergeStatusStep(taskID))
	}
	return core.NewRefusal(e, MergeReadinessUnknownCode, mergeReadinessUnknownMessage, unchanged, mergeStatusStep(taskID))
}

// ApprovalNotRecorded is the approvals act's refusal at a gate whose
// readiness refused it. It keeps the public code approval_not_recorded and
// states the readiness cause in its message (req-risk-based-review AC-8.7).
func ApprovalNotRecorded(e *ErrGateMergeNotReady, taskID string) *core.Refusal {
	gate := GateNotReadyRefusal(e, taskID, MergeActApprove)
	unchanged := gate.Unchanged
	if e.Refresh == "" {
		unchanged = mergeUnchangedApproval
	}
	return core.NewRefusal(e, ApprovalNotRecordedCode, gate.Message, unchanged, gate.NextStep)
}

// mergeFailureRefusal gives a recorded merge failure its typed refusal, by
// the merge.failed reason it recorded. It wraps err only when the merge route
// already answers err as a refusal, so a failed event write and every other
// store failure keep their answer; an err that already carries a typed
// refusal keeps it.
func mergeFailureRefusal(reason, taskID string, err error) error {
	if err == nil || !MergeRouteRefusal(err) {
		return err
	}
	var typed *core.Refusal
	if errors.As(err, &typed) {
		return err
	}
	status := mergeStatusStep(taskID)
	// An uncertain merge names which of its causes the read found before the
	// recorded reason maps it, so a failed read, an unmerged pull request, a
	// different merged head, and a missing merge commit read apart. None of
	// them shows that Conveyor recorded the merge.
	var uncertain *uncertainMergeError
	if errors.As(err, &uncertain) {
		return uncertainMergeRefusal(uncertain.kind, err, taskID)
	}
	switch reason {
	case "unsupported_repository":
		return core.NewRefusal(err, MergeUnsupportedRepoCode, "The repository of this task does not use GitHub, so Conveyor cannot merge it.", mergeUnchangedMerge, status)
	case "missing_pull_request":
		return core.NewRefusal(err, MergeMissingPRCode, "Conveyor found no pull request for the task branch.", mergeUnchangedMerge, status)
	case "pull_request_lookup_failed":
		return core.NewRefusal(err, MergeLookupFailedCode, "Conveyor could not read the pull request from GitHub.", mergeUnchangedMerge, status)
	case "pull_request_not_open":
		return core.NewRefusal(err, MergePRClosedCode, "The pull request is closed and not merged.", mergeUnchangedMerge, status)
	case "forge_merge_failed":
		return core.NewRefusal(err, MergeForgeRefusedCode, "GitHub refused the merge.", mergeUnchangedMerge, status)
	case "merge_verification_failed":
		return core.NewRefusal(err, MergeVerificationFailedCode, "GitHub accepted the merge request, but Conveyor could not confirm the merged commit.", mergeUnchangedUncertain, status)
	case "merge_unconfirmed":
		return core.NewRefusal(err, MergeUnconfirmedCode, "GitHub did not confirm the merge.", mergeUnchangedUncertain, status)
	case "branch_update_failed":
		return core.NewRefusal(err, MergeCrateUpdateFailedCode, "GitHub did not update the pull request, which is behind its crate branch.", mergeUnchangedMerge,
			core.OperatorStep("Update the pull request branch on GitHub, then merge again.", ""))
	case "merge_author_unavailable":
		return core.NewRefusal(err, MergeInvalidAuthorCode, "Conveyor cannot name the person who merges.", mergeUnchangedMerge, status)
	}
	return err
}

// MergeRouteRefusalFor is the typed refusal of a merge route's error for
// taskID and act, or nil when err is not a refusal the route answers or holds
// no cause that this file names. A refusal that err already carries is
// returned as it is. The causes are typed errors and sentinels, never text.
func MergeRouteRefusalFor(err error, taskID string, act MergeAct) *core.Refusal {
	if err == nil || !MergeRouteRefusal(err) {
		return nil
	}
	var typed *core.Refusal
	if errors.As(err, &typed) {
		return nil
	}
	unchanged := act.unchanged()
	status := mergeStatusStep(taskID)
	var notReady *ErrGateMergeNotReady
	if errors.As(err, &notReady) {
		return GateNotReadyRefusal(notReady, taskID, act)
	}
	switch {
	case errors.Is(err, ErrGateMergeRefused):
		return core.NewRefusal(err, MergeForgeRefusedCode, "GitHub refused the merge.", unchanged, status)
	case errors.Is(err, ErrGateMergeUnconfirmed):
		return core.NewRefusal(err, MergeUnconfirmedCode, "GitHub did not confirm the merge.", mergeUnchangedUncertain, status)
	case errors.Is(err, ErrConflictFixPending):
		return core.NewRefusal(err, MergeFixPendingCode, "A conflict fix for this task is still open.", unchanged,
			core.FactoryStep("Conveyor finishes the open conflict fix and then reads the pull request again."))
	case errors.Is(err, ErrPullRequestNotConflicting):
		return core.NewRefusal(err, MergeNotConflictingCode, "The pull request has no merge conflict.", unchanged, status)
	case errors.Is(err, ErrConflictFixNotDispatched):
		return core.NewRefusal(err, MergeFixNotDispatchedCode, "The recovery of an interrupted review owns the conflict fix of this task.", unchanged, status)
	case errors.Is(err, ErrReviewedHeadUnavailable):
		return core.NewRefusal(err, MergeHeadMissingCode, "Conveyor does not know the reviewed commit of this task.", unchanged, status)
	case errors.Is(err, ErrMergeReadinessPending):
		return core.NewRefusal(err, MergeReadinessPendingCode, "GitHub has not decided yet whether the pull request can merge.", unchanged,
			core.FactoryStep("Conveyor reads the merge readiness again at its next scheduled read."))
	}
	return nil
}

// checkNames joins the names of checks for a refusal message, or names the
// checks in general when none has a name.
func checkNames(checks []github.Check) string {
	var names []string
	for _, check := range checks {
		if name := strings.TrimSpace(check.Name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "a check"
	}
	return strings.Join(names, ", ")
}

// checkHoldRefusal is the refusal of a merge that a failed or stuck check
// holds: the operator reruns the named check or merges past it.
func checkHoldRefusal(cause error, taskID string, stuck bool, checks []github.Check) error {
	if stuck {
		return core.NewRefusal(cause, MergeChecksStuckCode, "A check on the pull request is stuck: "+checkNames(checks)+".", mergeUnchangedMerge,
			core.OperatorStep(mergeCheckRerunStepText, "conveyor task status "+taskID))
	}
	return core.NewRefusal(cause, MergeChecksFailedCode, "A check on the pull request failed: "+checkNames(checks)+".", mergeUnchangedMerge,
		core.OperatorStep(mergeCheckRerunStepText, "conveyor task status "+taskID))
}

// checkPermissionRefusal is the refusal of a merge whose check read GitHub
// refused: the operator grants the App Checks read. When the App has no access
// to the repository, no read reached GitHub, so the message says that instead.
func checkPermissionRefusal(cause error) error {
	message := "GitHub refused to show the checks of the pull request to Conveyor."
	if text, ok := core.AppRepositoryAccessSentence(cause); ok {
		message = text
	}
	return core.NewRefusal(cause, MergeChecksPermissionCode, message, mergeUnchangedMerge,
		core.OperatorStep(CheckReadRemedy, ""))
}

// checkPendingRefusal is the refusal of a merge that waits on a pending
// check: Conveyor checks again when the result arrives.
func checkPendingRefusal(cause error) error {
	return core.NewRefusal(cause, MergeChecksPendingCode, "A check on the pull request is still running.", mergeUnchangedMerge,
		core.FactoryStep("Conveyor checks again when the check reports its result."))
}

// checkUnreadRefusal is the refusal of a merge whose check read had no
// answer: Conveyor reads again at its next scheduled read.
func checkUnreadRefusal(cause error) error {
	return core.NewRefusal(cause, MergeChecksUnreadCode, "Conveyor could not read the checks of the pull request.", mergeUnchangedMerge,
		core.FactoryStep("Conveyor reads the checks again at its next scheduled read."))
}

// checkReadHoldRefusal is the refusal of a merge whose check read stayed
// unanswered past its deadline, so a hold stands: the operator checks the
// named check or the approved head on GitHub, or merges past it from the
// merge card, as the hold's statement offers.
func checkReadHoldRefusal(cause error, taskID string, checks []github.Check) error {
	text := "Check the approved head on GitHub, or merge past the hold from the merge card."
	if len(checks) > 0 {
		text = "Check " + checkNames(checks) + " on GitHub, or merge past the hold from the merge card."
	}
	return core.NewRefusal(cause, MergeChecksReadHoldCode, "Conveyor still could not read the checks of the pull request at the deadline, so the merge is held.", mergeUnchangedMerge,
		core.OperatorStep(text, "conveyor task status "+taskID))
}

// checksFromHold names the checks a standing hold named, if any.
func checksFromHold(hold *nextaction.CheckHold) []github.Check {
	if hold == nil {
		return nil
	}
	return checksFromRefs(hold.Checks)
}

// crateUpdatePendingRefusal is the refusal of a merge whose pull request
// GitHub is updating from its crate branch.
func crateUpdatePendingRefusal(cause error) error {
	return core.NewRefusal(cause, MergeCrateUpdatePendingCode, "GitHub is updating the pull request from its crate branch.", mergeUnchangedMerge,
		core.FactoryStep("Conveyor tries the merge again after GitHub finishes the update."))
}

// notApprovedRefusal is the refusal of a merge of a task that is not
// approved; noReviewRefusal of one with no accepted review evidence.
func notApprovedRefusal(cause error, taskID string) error {
	return MergeNotApprovedRefusal(cause, taskID)
}

func noReviewRefusal(cause error, taskID string) error {
	return core.NewRefusal(cause, MergeNoReviewCode, "The task has no accepted review for this merge.", mergeUnchangedMerge, mergeStatusStep(taskID))
}

// uncertainMergeKind names what a merge whose outcome Conveyor could not
// establish found when it read the pull request.
type uncertainMergeKind string

const (
	// uncertainReadFailed: the merge request failed and the confirming read
	// of the pull request failed too.
	uncertainReadFailed uncertainMergeKind = "read_failed"
	// uncertainNotMerged: the merge request failed and the pull request is
	// not merged.
	uncertainNotMerged uncertainMergeKind = "not_merged"
	// uncertainHeadMismatch: GitHub reports the pull request merged at a head
	// other than the one Conveyor asked to merge.
	uncertainHeadMismatch uncertainMergeKind = "head_mismatch"
	// uncertainCommitMissing: GitHub reports the pull request merged but names
	// no merge commit.
	uncertainCommitMissing uncertainMergeKind = "commit_missing"
)

// uncertainMergeError marks the cause of an uncertain merge. Its text is the
// wrapped error's text, so the merge.failed event records the same text and
// reason as before, and errors.Is and errors.As see through it.
type uncertainMergeError struct {
	kind uncertainMergeKind
	err  error
}

func (e *uncertainMergeError) Error() string { return e.err.Error() }
func (e *uncertainMergeError) Unwrap() error { return e.err }

// uncertain marks err with kind.
func uncertain(kind uncertainMergeKind, err error) error {
	return &uncertainMergeError{kind: kind, err: err}
}

// uncertainMergeRefusal is the refusal of each uncertain merge cause. Each
// states that Conveyor did not record the merge and names the status read,
// never another merge (req-refusal-next-step AC-1.1, AC-1.3).
func uncertainMergeRefusal(kind uncertainMergeKind, cause error, taskID string) error {
	status := mergeStatusStep(taskID)
	switch kind {
	case uncertainReadFailed:
		return core.NewRefusal(cause, MergeConfirmationUnreadCode, "The merge request failed, and Conveyor could not read the pull request after it, so Conveyor does not know whether GitHub merged it.", mergeUnchangedUncertain, status)
	case uncertainNotMerged:
		return core.NewRefusal(cause, MergeUnconfirmedCode, "The merge request failed, and GitHub reports that the pull request is not merged.", mergeUnchangedUncertain, status)
	case uncertainHeadMismatch:
		return core.NewRefusal(cause, MergeMergedHeadMismatchCode, "GitHub reports the pull request merged at a commit that is not the approved commit.", mergeUnchangedUncertain, status)
	}
	return core.NewRefusal(cause, MergeCommitMissingCode, "GitHub reports the pull request as merged, but it names no merge commit.", mergeUnchangedUncertain, status)
}

// MergeNotApprovedRefusal is the refusal of a merge of a task that is not
// approved for merge. The merge route answers it before any merge act, and
// the merge act answers it when the task left the approved state.
func MergeNotApprovedRefusal(cause error, taskID string) *core.Refusal {
	return core.NewRefusal(cause, MergeNotApprovedCode, "The task is not approved for merge.", mergeUnchangedMerge, mergeStatusStep(taskID))
}

// staleReconciliationRefusal is the refusal to record a pull request that
// GitHub merged while the task's approval is stale.
func staleReconciliationRefusal(cause error, taskID string) error {
	return core.NewRefusal(cause, MergeStaleReconciliationCode, "GitHub merged the pull request, but the approval of the task is stale.", mergeUnchangedUncertain, mergeStatusStep(taskID))
}

// observedHeadMismatchRefusal is the refusal to record a pull request that
// GitHub merged at a head other than the approved one.
func observedHeadMismatchRefusal(cause error, taskID string) error {
	return core.NewRefusal(cause, MergeMergedHeadMismatchCode, "GitHub merged the pull request at a commit that is not the approved commit.", mergeUnchangedUncertain, mergeStatusStep(taskID))
}

// headChangedRefreshRefusal is the refusal of a merge whose pull request
// moved past the approved head, after Conveyor started the review of the
// new commits.
func headChangedRefreshRefusal(cause error) error {
	return core.NewRefusal(cause, MergeHeadChangedCode, "New commits reached the pull request after approval. Conveyor started reviewing them.", mergeUnchangedMerge,
		core.FactoryStep("Conveyor reviews the new commits. The task returns for merge after the review passes."))
}

// approvalChangedRefusal is the refusal of a merge whose task is no longer
// approved at the pull request's current head.
func approvalChangedRefusal(cause error, taskID string) error {
	return core.NewRefusal(cause, MergeApprovalChangedCode, "The task is no longer approved at the current head of the pull request.", mergeUnchangedMerge, mergeStatusStep(taskID))
}

// refuseUnsettledDecisions refuses a merge while one of the task's own decisions
// cannot take effect. The forge merge cannot be undone, so both merge paths ask
// this before they send anything to the forge.
func (d *Dispatcher) refuseUnsettledDecisions(ctx context.Context, task core.Task) error {
	err := store.CheckTaskDecisionsMerge(ctx, d.Store, task)
	if err == nil || errors.Is(err, store.ErrBackendOperation) || !store.IsTaskDecisionRefusal(err) {
		return err
	}
	return taskDecisionsRefusal(err, mergeUnchangedMerge, "Then merge again.")
}

// taskDecisionsRefusal names each blocked decision with the acts that clear it.
// Adoption answers a missing authority only. It does not stand in for a review,
// and it does not free a predecessor that a person owns or that something else
// already replaced.
func taskDecisionsRefusal(err error, unchanged, after string) error {
	var blocked *store.TaskDecisionsBlockedError
	if !errors.As(err, &blocked) {
		return core.NewRefusal(ineligibleMerge(err), MergeDecisionPendingCode, "A decision that this task recorded needs a person before the merge.", unchanged,
			core.OperatorStep("Dismiss the decision. "+after, ""))
	}
	var adopt, dismiss, all []string
	for _, decision := range blocked.Blocked {
		all = append(all, decision.ID)
		if decision.Adoptable {
			adopt = append(adopt, decision.ID)
		} else {
			dismiss = append(dismiss, decision.ID)
		}
	}
	var steps []string
	if len(adopt) > 0 {
		steps = append(steps, "Adopt "+strings.Join(adopt, ", ")+" to keep the choice, or dismiss it.")
	}
	if len(dismiss) > 0 {
		steps = append(steps, "Dismiss "+strings.Join(dismiss, ", ")+". Adoption does not clear this refusal.")
	}
	return core.NewRefusal(ineligibleMerge(err), MergeDecisionPendingCode, "Decisions that this task recorded need a person before the merge: "+strings.Join(all, ", ")+".", unchanged,
		core.OperatorStep(strings.Join(append(steps, after), " "), ""))
}

// observedDecisionsRefusal answers a merge that GitHub already holds when the
// task's decisions keep Conveyor from recording it. The merge itself stands.
func observedDecisionsRefusal(err error) error {
	if err == nil || errors.Is(err, store.ErrBackendOperation) || !store.IsTaskDecisionRefusal(err) {
		return err
	}
	return taskDecisionsRefusal(err, mergeUnchangedUncertain, "Then read the task again, so that Conveyor records the merge that GitHub holds.")
}

// conflictFixDispatchedRefusal is the refusal of a merge whose pull request
// has merge conflicts, after Conveyor started a conflict fix.
func conflictFixDispatchedRefusal(cause error) error {
	return core.NewRefusal(cause, MergeFixDispatchedCode, "The pull request has merge conflicts. Conveyor started a conflict fix.", mergeUnchangedMerge,
		core.FactoryStep("Conveyor runs the conflict fix that it started."))
}

// conflictFixBlockedRefusal is the refusal of a merge whose pull request has
// merge conflicts when Conveyor started no conflict fix. A recovery that owns
// the fix keeps its code; a scheduled retry names Conveyor's step at its
// time; an exhausted budget names the status read.
func conflictFixBlockedRefusal(cause error, taskID string, recoveryBlocked bool, retryAt time.Time) error {
	if recoveryBlocked {
		return core.NewRefusal(cause, MergeFixNotDispatchedCode, "The recovery of an interrupted review owns the conflict fix of this task.", mergeUnchangedMerge, mergeStatusStep(taskID))
	}
	if !retryAt.IsZero() {
		at := retryAt.UTC()
		step := core.FactoryStep("Conveyor tries the conflict fix again at its scheduled time.")
		step.After = &at
		return core.NewRefusal(cause, MergeFixBlockedCode, "The pull request has merge conflicts, and Conveyor waits before it tries the conflict fix again.", mergeUnchangedMerge, step)
	}
	return core.NewRefusal(cause, MergeFixBlockedCode, "The pull request has merge conflicts, and the task has used all of its conflict fix attempts.", mergeUnchangedMerge, mergeStatusStep(taskID))
}

// MergeNotConfirmedRefusal is the refusal of a merge act whose task is not
// merged after the act: Conveyor did not record a merge and names the status
// read, never another merge.
func MergeNotConfirmedRefusal(taskID string) *core.Refusal {
	return core.NewRefusal(ErrGateMergeUnconfirmed, MergeUnconfirmedCode, "GitHub did not confirm the merge.", mergeUnchangedUncertain, mergeStatusStep(taskID))
}
