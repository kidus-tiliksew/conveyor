package store

import (
	"fmt"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ReviewAcceptAdmitted reports whether an accepted review round leaves
// running through core.TaskReviewAccept (running -> approved) instead of the
// merge_approval gate (DEC-64(8); component-task-lifecycle v13,
// component-submission-merge v6). verdict is the round's aggregate verdict;
// the merge approval gate is the task row's, frozen at intake with the rest
// of the pipeline policy (DEC-125(1)).
//
// Admitted: any refresh round, gate on or off; a policy >0 task with the merge
// gate off; a legacy policy-0 task at L0. Every backend's
// AcceptReviewDecisionCommand uses this one rule.
//
// riskHold is RiskAcceptanceHold's answer for the task, read in the acceptance
// transaction. An enforcing task that requires one or more human approvals,
// the one an untrusted author makes necessary included, is never admitted,
// refresh rounds included, so its approval takes the existing gate.merge edge
// to the merge gate (req-risk-based-review AC-8.2, AC-8.6, AC-9.2;
// component-review invariant 21; component-task-lifecycle invariant 5).
// riskHold is false for every task whose frozen mode is not enforce, which
// keeps DEC-64(8) unchanged for them.
func ReviewAcceptAdmitted(decision core.ReviewDecision, verdict string, riskHold bool) bool {
	if verdict == "changes_requested" || riskHold {
		return false
	}
	return decision.ReviewKind == "refresh" ||
		(decision.PolicyVersion > 0 && !decision.MergeApproval) ||
		(decision.PolicyVersion == 0 && decision.Level == core.L0)
}

// A refresh started at the merge_approval gate (req-review-gates-evidence
// AC-4.7; DEC-185(3); feature-stops-clear-themselves change 3). When a task
// waits at merge_approval and its pull request head differs from the
// reviewed head, the refresh review of the new commits starts from the
// reviewed head. It records no approval and binds no approved head. Its
// approved round takes gate.merge and returns the task to merge_approval at
// the new reviewed head.

// ValidateGateRefresh checks the stale mark a gate refresh commits with its
// transition: distinct baseline and head, and a scope that reviews the head.
// A frozen scope none never transitions; it skips through SkipTaskRefresh.
func ValidateGateRefresh(refresh *taskops.GateRefresh) error {
	if refresh == nil {
		return fmt.Errorf("refresh.review at the merge approval gate requires the gate refresh stale mark")
	}
	baseline, head := strings.TrimSpace(refresh.Baseline), strings.TrimSpace(refresh.Head)
	if baseline == "" || head == "" || baseline == head {
		return fmt.Errorf("gate refresh requires distinct reviewed and new head SHAs")
	}
	switch refresh.Scope {
	case "delta", "full":
	default:
		return fmt.Errorf("gate refresh scope %q does not review the new head", refresh.Scope)
	}
	return nil
}

// prepareGateRefresh is PrepareTaskCommand's rule for refresh.review: from
// awaiting_human it applies only at merge_approval and carries a valid stale
// mark; from approved it carries none.
func prepareGateRefresh(command taskops.Command, state core.TaskState, gate core.GateKind) error {
	if command.GateRefresh == nil && (command.Kind != core.TaskRefreshReview || state != core.TaskAwaiting) {
		return nil
	}
	if command.Kind != core.TaskRefreshReview {
		return fmt.Errorf("a gate refresh stale mark requires %s, not %s", core.TaskRefreshReview, command.Kind)
	}
	if state == "" {
		return nil
	}
	if _, err := core.TransitionGateRefresh(state, gate); err != nil {
		return err
	}
	if state != core.TaskAwaiting {
		return fmt.Errorf("a gate refresh stale mark applies only at the merge approval gate, not from %s", state)
	}
	return ValidateGateRefresh(command.GateRefresh)
}

// GateRefreshDue reports whether a gate refresh still applies to the task
// row read under the task-operation lock: the task still waits at
// merge_approval, its reviewed head is still the refresh baseline, and this
// exact stale pair is not already marked. A task that a competing act or
// another observer moved on answers false, and the command is a no-op
// (component-submission-merge invariants 21 and 31).
func GateRefreshDue(task core.Task, refresh *taskops.GateRefresh) bool {
	if refresh == nil {
		return true
	}
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval {
		return false
	}
	if reviewed := strings.TrimSpace(task.ReviewedHeadSHA); reviewed != "" && reviewed != refresh.Baseline {
		return false
	}
	return !(task.ApprovalStale && task.RefreshBaselineSHA == refresh.Baseline && task.RefreshHeadSHA == refresh.Head)
}

// ApplyGateRefreshMark sets the stale pair of a gate refresh on task: the
// reviewed baseline and the new head, the refresh scope, and the new head as
// the reviewed candidate. It leaves the approved head empty, because no
// approval exists at the gate and the refresh binds none.
func ApplyGateRefreshMark(task core.Task, refresh taskops.GateRefresh) core.Task {
	task.ApprovedHeadSHA, task.ApprovalStale = "", true
	task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = refresh.Baseline, refresh.Head, refresh.Scope
	task.ReviewedHeadSHA = refresh.Head
	return task
}

// GateRefreshStaleEvent is the approval.stale event of a gate refresh. Its
// approved_head names the reviewed baseline, as a refresh of an approved
// task names its approved head, and gate_kind names the gate it started at.
func GateRefreshStaleEvent(workspace, taskID string, refresh taskops.GateRefresh) core.Event {
	return core.Event{TaskID: taskID, Kind: "approval.stale", Payload: core.JSONPayload(map[string]any{
		"workspace": workspace, "task_id": taskID, "reason_code": refresh.Reason,
		"approved_head": refresh.Baseline, "new_head": refresh.Head, "review_scope": refresh.Scope,
		"gate_kind": core.GateKindMergeApproval,
	})}
}

// GateOriginRefresh reports whether the locked task row holds a refresh that
// started at the merge_approval gate: a stale mark with a nonempty refresh
// pair and no approved head. A refresh of an approved task always holds its
// approved head.
func GateOriginRefresh(task core.Task) bool {
	return task.ApprovalStale && task.RefreshBaselineSHA != "" && task.RefreshHeadSHA != "" && task.ApprovedHeadSHA == ""
}

// GateRefreshRound reports whether decision settles a refresh round that
// started at the merge_approval gate. Such a round is never admitted to
// review.accept, even when the task requires no person: an approved round
// takes gate.merge back to merge_approval, and it never binds an approval or
// merges (req-review-gates-evidence AC-4.7).
func GateRefreshRound(task core.Task, decision core.ReviewDecision) bool {
	return decision.ReviewKind == "refresh" && GateOriginRefresh(task)
}

// ReturnToGateAfterRefresh projects an approved gate refresh round onto the
// task: the new reviewed head, with the stale mark and every refresh field
// cleared and the approved head left empty.
func ReturnToGateAfterRefresh(task core.Task, reviewedHead string) core.Task {
	task.ReviewedHeadSHA, task.ApprovedHeadSHA, task.ApprovalStale = reviewedHead, "", false
	task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = "", "", ""
	return task
}

// GateRefreshSkipDue reports whether a frozen refresh scope none that skips
// as clean-update applies at the merge_approval gate: the task waits there
// and its reviewed head is not already head. The skip moves the reviewed
// head only; the task stays at the gate with no approved head, stale mark,
// or review order.
func GateRefreshSkipDue(task core.Task, head string) bool {
	return task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval &&
		strings.TrimSpace(head) != "" && strings.TrimSpace(task.ReviewedHeadSHA) != strings.TrimSpace(head)
}

// AtMergeApprovalGate reports whether the task waits at merge_approval.
func AtMergeApprovalGate(task core.Task) bool {
	return task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval
}
