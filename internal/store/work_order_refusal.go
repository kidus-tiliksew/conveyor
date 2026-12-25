package store

// Coded refusals of claim_work_order, renew_work_order, and
// release_work_order (req-refusal-next-step AC-1.1, AC-1.2, AC-1.3, AC-1.5;
// DEC-184(1), (2); feature-refusal-next-step change 2). Every backend and the
// work-order service build these refusals through the constructors in this
// file, so one cause has one code and one text on every store. Each
// constructor wraps the error the branch returned before, so every errors.Is
// and errors.As check keeps its result. A resource the caller may not see
// keeps its earlier answer (AC-1.6; DEC-19), and a store failure never
// becomes a refusal (DEC-105(1)).

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Stable codes of the claim, renew, and release refusals. The codes are
// names, not message fragments. A client branches on them; no code reads a
// message.
const (
	// Input and lost-claim causes, shared by the three tools.
	RefusalSessionRequired         = "session_required"
	RefusalClientTokenRequired     = "client_token_required"
	RefusalClaimantIdentityMissing = "claimant_identity_missing"
	RefusalOrderIDRequired         = "order_id_required"
	RefusalLeaseExpired            = "lease_expired"
	RefusalClaimReassigned         = "claim_reassigned"
	RefusalExecutionDeadlinePassed = "execution_deadline_passed"
	// RefusalOrderUnknown stays internal: an unknown order and an order the
	// caller may not see keep one answer (AC-1.6; DEC-19).
	RefusalOrderUnknown          = "order_unknown"
	RefusalClaimSessionMismatch  = "claim_session_mismatch"
	RefusalClaimNotHeld          = "claim_not_held"
	RefusalOrderCancelled        = "order_cancelled"
	RefusalClaimPreempted        = "claim_preempted"
	RefusalReleasedAtCheckpoint  = "work_order_released_checkpoint"
	RefusalOrderSubmitted        = "order_submitted"
	RefusalOrderCompleted        = "order_completed"
	RefusalReviewVerdictRecorded = "review_verdict_recorded"

	// Claim admission.
	RefusalSameStageClaimActive       = "same_stage_claim_active"
	RefusalExecutorClaimConflict      = "executor_claim_conflict"
	RefusalDependenciesUnmerged       = "dependencies_unmerged"
	RefusalPlanRevisionPending        = "plan_revision_pending"
	RefusalPlanRevisionUnreadable     = "plan_revision_unreadable"
	RefusalOrderSuperseded            = "order_superseded"
	RefusalTaskTerminal               = "task_terminal"
	RefusalMergeGateReached           = "merge_gate_reached"
	RefusalPlanGatePassed             = "plan_gate_passed"
	RefusalVerifySuperseded           = "verify_superseded"
	RefusalImplementationPassedVerify = "implementation_passed_verify"
	RefusalImplementationPassedReview = "implementation_passed_review"
	RefusalVerifyDisabled             = "verify_disabled"
	RefusalVerifyNotNext              = "verify_not_next"
	RefusalVerifyHeadMissing          = "verify_head_missing"
	RefusalVerifyHeadChanged          = "verify_head_changed"
	RefusalOrderNotClaimable          = "order_not_claimable"
	RefusalInvalidOrderStage          = "invalid_order_stage"
	RefusalTimeoutSnapshotInvalid     = "timeout_snapshot_invalid"
	RefusalTimeoutUnavailable         = "timeout_unavailable"

	// Claim of an order that waits for a retry or a recovery.
	RefusalRetryBackoff               = "retry_backoff"
	RefusalPlainReleaseWait           = "plain_release_wait"
	RefusalAutomaticRecoveryExhausted = "automatic_recovery_exhausted"
	RefusalAuthorityConflict          = "authority_conflict"
	RefusalOperatorCheckpoint         = "operator_checkpoint"
	RefusalRevisionRelease            = "revision_release"
	RefusalReviewRoundWait            = "review_round_wait"
	RefusalReviewRoundExhausted       = "review_round_exhausted"
	RefusalAttemptRetriesExhausted    = "attempt_retries_exhausted"
	RefusalLegacyLeaseWait            = "legacy_lease_wait"
	RefusalRecoveryDisabled           = "recovery_disabled"
	RefusalRecoveryNotAdmitted        = "recovery_not_admitted"
	RefusalRetrySuppressedOther       = "retry_suppressed_other"

	// Session independence and reported models.
	RefusalReviewNotIndependent       = "review_not_independent"
	RefusalRiskNotIndependent         = "risk_not_independent"
	RefusalReviewModelMissing         = "review_model_missing"
	RefusalReviewSeatModelNotDistinct = "review_seat_model_not_distinct"

	// Crate branch of a claim.
	RefusalCrateStoreUnavailable        = "crate_store_unavailable"
	RefusalCrateRepositoryUnconfigured  = "crate_repository_unconfigured"
	RefusalCrateBranchUnavailable       = "crate_branch_unavailable"
	RefusalAssignedElsewhere            = "assigned_elsewhere"
	RefusalCompanionIncomplete          = "companion_incomplete"
	RefusalCompanionStoreUnavailable    = "companion_store_unavailable"
	RefusalCompanionRevoked             = "companion_revoked"
	RefusalCompanionOwnerInactive       = "companion_owner_inactive"
	RefusalCompanionClaimCapability     = "companion_claim_capability_missing"
	RefusalCompanionStageDenied         = "companion_stage_denied"
	RefusalCompanionHandleUnknown       = "companion_handle_unknown"
	RefusalCheckpointInvalid            = "checkpoint_invalid"
	RefusalCheckpointRequestRequired    = "checkpoint_request_required"
	RefusalCheckpointRequestTooLong     = "checkpoint_request_too_long"
	RefusalCheckpointClassInvalid       = "checkpoint_class_invalid"
	RefusalCheckpointClassRequired      = "checkpoint_class_required"
	RefusalCheckpointCitationsRequired  = "checkpoint_citations_required"
	RefusalCitationDocumentRequired     = "citation_document_required"
	RefusalCitationVersionInvalid       = "citation_version_invalid"
	RefusalCitationDocumentUnknown      = "citation_document_unknown"
	RefusalCitationClauseRequired       = "citation_clause_required"
	RefusalReleaseCauseInvalid          = "release_cause_invalid"
	RefusalReleaseOutcomeInvalid        = "release_outcome_invalid"
	refusalOrderNotClaimableStateFormat = "Work order %s is %s, so no agent can claim it."
)

// WorkOrderCallOp names the refused tool: claim, renew, or release.
type WorkOrderCallOp string

const (
	OpClaim   WorkOrderCallOp = "claim_work_order"
	OpRenew   WorkOrderCallOp = "renew_work_order"
	OpRelease WorkOrderCallOp = "release_work_order"
)

// Unchanged states what the refused call did not do. It never says that a
// lost lease is still live or that the clock stood still.
func (op WorkOrderCallOp) Unchanged() string {
	switch op {
	case OpRenew:
		return "This call did not extend a lease."
	case OpRelease:
		return "This call did not release the order."
	}
	return "This call did not grant a claim."
}

// stopUnchanged is the unchanged text of a refusal with no next step for
// this agent. It names the task status read with the real task ID
// (req-refusal-next-step AC-1.2, AC-1.5).
func stopUnchanged(op WorkOrderCallOp, taskID string) string {
	return op.Unchanged() + " This agent must stop. There is no next step for this agent. Read " +
		taskStatusTool(taskID) + " to see what the task awaits."
}

func taskStatusTool(taskID string) string {
	return `get_task_status({"task_id":"` + taskID + `"})`
}

func orderTool(op WorkOrderCallOp, orderID string) string {
	return string(op) + `({"work_order_id":"` + orderID + `"})`
}

// takeTool is a claim of the order followed by the contract read of the same
// order (the plan's "Take").
func takeTool(orderID string) string {
	return orderTool(OpClaim, orderID) + " then " + `get_work_order({"work_order_id":"` + orderID + `"})`
}

// readStep sends this agent to the task status read with its own text.
func readStep(taskID, text string) *core.RefusalStep {
	step := TaskStatusStep(taskID)
	step.Text = text
	return step
}

func takeStep(actor core.RefusalActor, orderID, text string) *core.RefusalStep {
	return &core.RefusalStep{Actor: actor, Text: text, Tool: takeTool(orderID)}
}

func operatorStep(text, command string) *core.RefusalStep {
	return &core.RefusalStep{Actor: core.RefusalOperator, Text: text, Command: command}
}

func factoryStep(text string, after time.Time) *core.RefusalStep {
	step := &core.RefusalStep{Actor: core.RefusalFactory, Text: text}
	if !after.IsZero() {
		at := after.UTC()
		step.After = &at
	}
	return step
}

func agentStep(text, tool string) *core.RefusalStep {
	return &core.RefusalStep{Actor: core.RefusalThisAgent, Text: text, Tool: tool}
}

// refusal wraps cause. A nil cause is replaced by the message, so the
// refusal still unwraps to an error.
func refusal(cause error, code, message, unchanged string, next *core.RefusalStep) error {
	if cause == nil {
		cause = errors.New(message)
	}
	return core.NewRefusal(cause, code, message, unchanged, next)
}

// stopRefusal is a refusal with no next step for this agent.
func stopRefusal(cause error, op WorkOrderCallOp, code, message, taskID string) error {
	return refusal(cause, code, message, stopUnchanged(op, taskID), nil)
}

// afterText is a time in UTC RFC 3339 with nanoseconds, as the plan asks.
func afterText(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

// SessionRequiredRefusal refuses a call without a session. A claim needs a new
// session, and a renewal or a release needs the session that took the order.
func SessionRequiredRefusal(op WorkOrderCallOp, orderID string, cause error) error {
	text := "Send the session_id that claimed work order " + orderID + "."
	if op == OpClaim {
		text = "Send a new non-empty session_id with the claim."
	}
	return refusal(cause, RefusalSessionRequired, "The call has no session_id.", op.Unchanged(), agentStep(text, orderTool(op, orderID)))
}

// ClientTokenRequiredRefusal refuses a claim without a client token.
func ClientTokenRequiredRefusal(orderID string, cause error) error {
	return refusal(cause, RefusalClientTokenRequired, "The claim has no client_token.", OpClaim.Unchanged(),
		agentStep("Create a new secret client_token and send it with the claim.", orderTool(OpClaim, orderID)))
}

// ClaimantIdentityMissingRefusal refuses a claim whose credential names no
// claimant. The claimant comes from the credential, never from the ignored
// claimant_id argument (component-work-orders invariant 9).
func ClaimantIdentityMissingRefusal(orderID string, cause error) error {
	return refusal(cause, RefusalClaimantIdentityMissing, "The claim has no claimant identity from its credential.", OpClaim.Unchanged(),
		agentStep("Sign in with the credential of the person who claims the work, then claim again. The claimant_id argument is ignored.", orderTool(OpClaim, orderID)))
}

// OrderIDRequiredRefusal refuses a call whose work order ID is blank, where a
// blank ID already failed.
func OrderIDRequiredRefusal(op WorkOrderCallOp, cause error) error {
	return refusal(cause, RefusalOrderIDRequired, "The call has no work_order_id.", op.Unchanged(),
		agentStep("Send the work_order_id of the order. list_work_orders shows the orders.", "list_work_orders({})"))
}

// ClaimLoss is what one deciding read saw when a renewal or a release found
// no claim of the caller. Order is that row, or nil when the read found none.
// ClaimantID and WorkerID are the caller's own identity; an order that holds
// the caller's session under another identity keeps the generic answer.
type ClaimLoss struct {
	Op         WorkOrderCallOp
	OrderID    string
	Order      *core.WorkOrder
	SessionID  string
	ClaimantID string
	WorkerID   string
	Now        time.Time
	Cause      error
}

// Refusal names the one cause of a lost claim (feature-refusal-next-step
// change 2). The deadline is judged before lease expiry, and the current
// holder before an earlier expiry. An unknown order, an order the caller may
// not see, an identity mismatch, and an order a former worker holds keep the
// generic lost-claim answer, so the refusal adds no detail (AC-1.6; DEC-19).
func (l ClaimLoss) Refusal() error {
	cause := l.Cause
	if cause == nil {
		cause = ErrWorkOrderClaimLost
	}
	if strings.TrimSpace(l.SessionID) == "" {
		return SessionRequiredRefusal(l.Op, l.OrderID, cause)
	}
	if strings.TrimSpace(l.OrderID) == "" && l.Order == nil {
		return OrderIDRequiredRefusal(l.Op, cause)
	}
	if l.Order == nil {
		return cause
	}
	raw := *l.Order
	if raw.WorkerID != l.WorkerID {
		return cause
	}
	if raw.SessionID == l.SessionID && l.ClaimantID != "" && raw.ClaimantID != "" && raw.ClaimantID != l.ClaimantID {
		return cause
	}
	now := l.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	order := ProjectWorkOrderAt(raw, now)
	// A claim that another person's credential holds keeps the generic
	// answer whatever session the caller presents: the refusal names no
	// cause for an unauthorized credential (plan: no new code for
	// unauthorized credentials or foreign sessions; AC-1.6). The projected
	// row is compared, so every backend judges the same holder.
	if order.ClaimantID != "" && l.ClaimantID != "" && order.ClaimantID != l.ClaimantID {
		return cause
	}
	switch {
	case order.State == core.WorkOrderTimedOut:
		return ExecutionDeadlineRefusal(l.Op, raw, cause)
	case order.State == core.WorkOrderCancelled:
		return OrderCancelledRefusal(l.Op, raw, cause)
	case order.State == core.WorkOrderClaimed && order.SessionID == l.SessionID:
		// The claim is live and the session matches, so another check
		// refused the caller; the answer stays generic.
		return cause
	case order.State == core.WorkOrderClaimed:
		return stopRefusal(cause, l.Op, RefusalClaimReassigned,
			"Another session now holds the claim on work order "+raw.ID+".", raw.TaskID)
	case order.SessionID == l.SessionID && order.State == core.WorkOrderSubmitted:
		return stopRefusal(cause, l.Op, RefusalOrderSubmitted,
			"Work order "+raw.ID+" is already submitted, so its claim has ended.", raw.TaskID)
	case order.SessionID == l.SessionID && order.State == core.WorkOrderCompleted:
		return stopRefusal(cause, l.Op, RefusalOrderCompleted,
			"Work order "+raw.ID+" is already complete, so its claim has ended.", raw.TaskID)
	case order.State == core.WorkOrderQueued && order.LastAttemptOutcome == core.WorkOrderOutcomeExpired && order.Claimable:
		return LeaseExpiredRefusal(l.Op, raw, cause)
	}
	return stopRefusal(cause, l.Op, RefusalClaimNotHeld,
		"This session does not hold a claim on work order "+raw.ID+".", raw.TaskID)
}

// LeaseExpiredRefusal states that the lease lapsed, nobody else claimed the
// order, and the order is claimable now. The caller can take it again.
func LeaseExpiredRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalLeaseExpired,
		"The lease on work order "+order.ID+" expired, and Conveyor returned the order to the queue. No other session holds it.",
		op.Unchanged(),
		takeStep(core.RefusalThisAgent, order.ID, "Claim work order "+order.ID+" again now with a new session. After the claim succeeds, read the order again."))
}

// ClaimExpiredLeaseRefusal refuses a claim whose transaction found and
// committed the expiry of another session's lease. It states the outcome of
// that expiry: an order Conveyor returned as claimable at once can be claimed
// again now, and an earlier worker's lease waits for recovery.
func ClaimExpiredLeaseRefusal(order core.WorkOrder, now time.Time, cause error) error {
	expired := ProjectWorkOrderAt(order, now)
	if expired.State == core.WorkOrderQueued && expired.Claimable {
		return LeaseExpiredRefusal(OpClaim, order, cause)
	}
	return refusal(cause, RefusalLegacyLeaseWait,
		"The lease on work order "+order.ID+" expired, and the order waits for recovery.", OpClaim.Unchanged(),
		recoveryTimeStep(expired, "Conveyor recovers the order at the scheduled time when it is eligible."))
}

// ExecutionDeadlineRefusal states that the attempt's fixed deadline passed.
// This attempt ends; no new claim is the next step of this agent.
func ExecutionDeadlineRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	return stopRefusal(cause, op, RefusalExecutionDeadlinePassed,
		"The execution deadline of work order "+order.ID+" has passed, so this attempt has ended.", order.TaskID)
}

// OrderCancelledRefusal states that the order was cancelled.
func OrderCancelledRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	return stopRefusal(cause, op, RefusalOrderCancelled, "Work order "+order.ID+" was cancelled.", order.TaskID)
}

// ClaimPreemptedRefusal states that an operator took the claim back.
func ClaimPreemptedRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	return stopRefusal(cause, op, RefusalClaimPreempted, "An operator took back the claim on work order "+order.ID+".", order.TaskID)
}

// ReleasedAtCheckpointRefusal states that this session already released the
// order at an operator checkpoint.
func ReleasedAtCheckpointRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	return stopRefusal(cause, op, RefusalReleasedAtCheckpoint,
		"This session already released work order "+order.ID+" at an operator checkpoint.", order.TaskID)
}

// ReviewVerdictRecordedRefusal states that the review seat already has an
// accepted verdict.
func ReviewVerdictRecordedRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	return stopRefusal(cause, op, RefusalReviewVerdictRecorded,
		"Review seat "+order.ID+" already has an accepted verdict.", order.TaskID)
}

// ClaimSessionMismatchRefusal refuses a release whose claim and release name
// different sessions.
func ClaimSessionMismatchRefusal(orderID string, cause error) error {
	return refusal(cause, RefusalClaimSessionMismatch, "The release names a session that does not match its claim.", OpRelease.Unchanged(),
		agentStep("Release work order "+orderID+" with the session_id that claimed it.", orderTool(OpRelease, orderID)))
}

// ActiveClaimConflictRefusal refuses a claim while another order of the
// task holds a claim that excludes it: an order of the same stage, or the
// implement or verify order beside a verify or implement claim. The stage of
// the other order picks the code, so every backend names the same cause.
func ActiveClaimConflictRefusal(order core.WorkOrder, otherStage core.Stage, cause error) error {
	code, message := RefusalSameStageClaimActive, "Another "+string(order.Stage)+" order of task "+order.TaskID+" has a live claim."
	if otherStage != order.Stage {
		code, message = RefusalExecutorClaimConflict, "The "+string(otherStage)+" order of task "+order.TaskID+" has a live claim, so its "+string(order.Stage)+" order cannot be claimed now."
	}
	return refusal(cause, code, message, OpClaim.Unchanged(),
		readStep(order.TaskID, "Read the task status to see which stage is active."))
}

// DependenciesUnmergedRefusal refuses an implement or verify claim while a
// dependency has not merged. Every backend uses this wording, with no list.
func DependenciesUnmergedRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalDependenciesUnmerged,
		"Task "+order.TaskID+" waits for dependencies that have not merged.", OpClaim.Unchanged(),
		readStep(order.TaskID, "Read the task status to see the dependencies that still block it."))
}

// OrderNotClaimableRefusal refuses a claim of an order in a state that no
// claim accepts. It names the state.
func OrderNotClaimableRefusal(order core.WorkOrder, cause error) error {
	return stopRefusal(cause, OpClaim, RefusalOrderNotClaimable,
		fmt.Sprintf(refusalOrderNotClaimableStateFormat, order.ID, order.State), order.TaskID)
}

// RetryBackoffRefusal refuses a claim before the order's retry time.
func RetryBackoffRefusal(order core.WorkOrder, cause error) error {
	step := agentStep("Claim work order "+order.ID+" again after "+afterText(order.NextRetryAt)+".", orderTool(OpClaim, order.ID))
	at := order.NextRetryAt.UTC()
	step.After = &at
	return refusal(cause, RefusalRetryBackoff,
		"Work order "+order.ID+" waits before its next retry.", OpClaim.Unchanged(), step)
}

// InvalidOrderStageRefusal refuses a claim of an order whose stage is not a
// work-order stage.
func InvalidOrderStageRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalInvalidOrderStage,
		"Work order "+order.ID+" has stage "+string(order.Stage)+", which is not a work-order stage.", OpClaim.Unchanged(),
		operatorStep("Inspect the stage of work order "+order.ID+" of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
}

// TimeoutSnapshotInvalidRefusal refuses a claim whose stored timeout cannot
// be read.
func TimeoutSnapshotInvalidRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalTimeoutSnapshotInvalid,
		"The stored execution timeout of work order "+order.ID+" is not valid.", OpClaim.Unchanged(),
		operatorStep("Inspect the stage timeout settings of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
}

// TimeoutUnavailableRefusal refuses a claim whose stage has no timeout.
func TimeoutUnavailableRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalTimeoutUnavailable,
		"The "+string(order.Stage)+" stage of work order "+order.ID+" has no execution timeout.", OpClaim.Unchanged(),
		operatorStep("Inspect the stage timeout settings of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
}

// ReviewNotIndependentRefusal refuses a review seat claim by a session or
// client token that already claimed this task's implementation or another
// seat of the round, now or earlier.
func ReviewNotIndependentRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalReviewNotIndependent,
		"This session or client token already claimed the implementation or another seat of this review round of task "+order.TaskID+".",
		OpClaim.Unchanged(),
		takeStep(core.RefusalAnyAgent, order.ID, "An independent session with a new session_id and a new client_token can claim review seat "+order.ID+"."))
}

// RiskNotIndependentRefusal wraps the risk ledger's refusal at a claim site.
// The ledger itself is unchanged.
func RiskNotIndependentRefusal(order core.WorkOrder, cause error) error {
	if !errors.Is(cause, ErrRiskOrderNotIndependent) {
		return cause
	}
	return refusal(cause, RefusalRiskNotIndependent,
		"This session or client token already claimed a plan, implementation, or review order of task "+order.TaskID+".",
		OpClaim.Unchanged(),
		takeStep(core.RefusalAnyAgent, order.ID, "A session with its own session_id and client_token that did not plan, implement, or review this task can claim risk order "+order.ID+"."))
}

// ReviewSeatModelClaimRefusal wraps ReviewSeatModelRefusal at a claim site:
// a blank model and a model another seat of the round holds are two causes.
// The model sentinel stays in the chain. Both steps tell this agent to stop
// and name no tool, because the session that started it decides who takes the
// seat next. The second sentence is for that session.
func ReviewSeatModelClaimRefusal(order core.WorkOrder, model string, cause error) error {
	if cause == nil || !errors.Is(cause, ErrReviewSeatModelNotDistinct) {
		return cause
	}
	holds := "The other seats of the round report no model."
	var typed *reviewSeatModelError
	if errors.As(cause, &typed) && len(typed.held) > 0 {
		holds = "The other seats of the round report " + strings.Join(typed.held, ", ") + "."
	}
	if strings.TrimSpace(model) == "" {
		return refusal(cause, RefusalReviewModelMissing,
			fmt.Sprintf("Review round %d of task %s needs the reported model of each seat, and this claim reports none. %s", order.ReviewRound, order.TaskID, holds),
			OpClaim.Unchanged(),
			agentStep("Stop, report this refusal to the session that started you, and exit without releasing anything. For the starting session: a reviewer whose harness reports its model can claim review seat "+order.ID+".", ""))
	}
	return refusal(cause, RefusalReviewSeatModelNotDistinct,
		fmt.Sprintf("Model %s repeats the model of another seat of review round %d of task %s. %s", strings.TrimSpace(model), order.ReviewRound, order.TaskID, holds),
		OpClaim.Unchanged(),
		agentStep("Stop, report this refusal to the session that started you, and exit without releasing anything. For the starting session: a reviewer on a different model can claim review seat "+order.ID+".", ""))
}

// AssignedElsewhereRefusal wraps MemberClaimRefusal at a claim site. The
// message keeps the sentence the dashboard matches, with its optional task
// ID (claimRefusalPattern in web/src/lib/activity.ts).
func AssignedElsewhereRefusal(op WorkOrderCallOp, order core.WorkOrder, cause error) error {
	if cause == nil {
		return nil
	}
	return refusal(cause, RefusalAssignedElsewhere, strings.TrimSuffix(cause.Error(), ".")+".", op.Unchanged(),
		takeStep(core.RefusalAnyAgent, order.ID, assignedStepText(op, order)))
}

// assignedStepText names who may take the work. A renewal never tells
// another agent to renew someone else's lease.
func assignedStepText(op WorkOrderCallOp, order core.WorkOrder) string {
	if op == OpRenew {
		return "Only an agent of the task's assignee can claim eligible work of task " + order.TaskID + "."
	}
	return "Only an agent of the task's assignee can claim work order " + order.ID + "."
}

// AssignedElsewhereClaim codes the member assignee refusal of a claim and
// passes every other error unchanged. MemberClaimRefusal keeps its plain
// error for the reads that only test it.
func AssignedElsewhereClaim(order core.WorkOrder, err error) error {
	var assigned *memberAssignedError
	if err == nil || !errors.As(err, &assigned) {
		return err
	}
	var typed *core.Refusal
	if errors.As(err, &typed) {
		return err
	}
	return AssignedElsewhereRefusal(OpClaim, order, err)
}

// CompanionAssignedRefusal is the Companion refusal of a task that the
// assignee reserves for another identity.
func CompanionAssignedRefusal(assignee *core.TaskAssignee) error {
	return WithCompanionCause(CompanionCauseAssigned, companionClaimRefused("%s", assignedRefusalText(assignee)))
}

// CrateStoreUnavailableRefusal refuses a claim whose store keeps no crates.
func CrateStoreUnavailableRefusal(order core.WorkOrder, crateID string, cause error) error {
	return refusal(cause, RefusalCrateStoreUnavailable,
		"Conveyor cannot read crate "+crateID+" of task "+order.TaskID+" because this store keeps no crates.", OpClaim.Unchanged(),
		operatorStep("Check that the workspace store supports crates.", ""))
}

// CrateRepositoryUnconfiguredRefusal refuses a claim whose crate branch has
// no GitHub repository to live in.
func CrateRepositoryUnconfiguredRefusal(order core.WorkOrder, repo string, cause error) error {
	return refusal(cause, RefusalCrateRepositoryUnconfigured,
		"Repository "+repo+" of task "+order.TaskID+" has no GitHub repository, so Conveyor cannot make its crate branch.", OpClaim.Unchanged(),
		operatorStep("Configure the GitHub repository of repository "+repo+".", ""))
}

// CrateBranchUnavailableRefusal refuses a claim whose crate branch could not
// be ensured.
func CrateBranchUnavailableRefusal(order core.WorkOrder, branch, repo string, cause error) error {
	message := "Conveyor could not make crate branch " + branch + " on " + repo + "."
	if access, ok := core.AppRepositoryAccessSentence(cause); ok {
		return refusal(cause, RefusalCrateBranchUnavailable, message+" "+access, OpClaim.Unchanged(), operatorStep(core.AppRepositoryAccessStep, ""))
	}
	return refusal(cause, RefusalCrateBranchUnavailable, message, OpClaim.Unchanged(),
		operatorStep("Check crate branch "+branch+" and the access of Conveyor to "+repo+".", ""))
}

// CompanionClaimCause names why a Companion claim or renewal was refused.
type CompanionClaimCause int

const (
	CompanionCauseOpaque CompanionClaimCause = iota
	CompanionCauseIncomplete
	CompanionCauseStoreUnavailable
	CompanionCauseRevoked
	CompanionCauseOwnerInactive
	CompanionCauseCapabilityMissing
	CompanionCauseStageDenied
	CompanionCauseAssigned
	CompanionCauseHandleUnknown
)

// companionCauseError carries the cause of a Companion refusal beside the
// error the policy returned before. Its text is that error's text.
type companionCauseError struct {
	cause CompanionClaimCause
	err   error
}

func (e *companionCauseError) Error() string { return e.err.Error() }
func (e *companionCauseError) Unwrap() error { return e.err }

// WithCompanionCause names the cause of a Companion refusal beside err. The
// text and the errors.Is result stay those of err.
func WithCompanionCause(cause CompanionClaimCause, err error) error {
	return &companionCauseError{cause: cause, err: err}
}

// CompanionRefusal turns a Companion claim or renewal refusal into its coded
// refusal. A connection that is missing, foreign, or mismatched keeps its
// opaque answer (component-companions invariant 2; AC-1.6). A non-Companion
// error passes unchanged.
func CompanionRefusal(op WorkOrderCallOp, order core.WorkOrder, err error) error {
	if err == nil || !errors.Is(err, ErrCompanionClaimRefused) {
		return err
	}
	var typed *core.Refusal
	if errors.As(err, &typed) {
		return err
	}
	var carrier *companionCauseError
	cause := CompanionCauseOpaque
	if errors.As(err, &carrier) {
		cause = carrier.cause
	}
	unchanged := op.Unchanged()
	switch cause {
	case CompanionCauseIncomplete:
		return refusal(err, RefusalCompanionIncomplete, "The companion connection did not send its full registered identity.", unchanged,
			agentStep("Reconnect with the registered companion identity, then call "+string(op)+" again.", orderTool(op, order.ID)))
	case CompanionCauseStoreUnavailable:
		return refusal(err, RefusalCompanionStoreUnavailable, "This store keeps no companion connections.", unchanged,
			operatorStep("Check that the workspace store supports companion connections.", ""))
	case CompanionCauseRevoked:
		return refusal(err, RefusalCompanionRevoked, "The companion connection is revoked.", unchanged,
			operatorStep("Select an active companion connection for this work.", ""))
	case CompanionCauseOwnerInactive:
		return refusal(err, RefusalCompanionOwnerInactive, "The owner of the companion connection is not an active operator of the workspace.", unchanged,
			operatorStep("Check the operator membership of the owner of the companion connection.", ""))
	case CompanionCauseCapabilityMissing:
		return refusal(err, RefusalCompanionClaimCapability, "The companion connection does not hold the claim_work permission.", unchanged,
			operatorStep("Check the claim_work permission of the companion connection.", ""))
	case CompanionCauseStageDenied:
		return refusal(err, RefusalCompanionStageDenied, "The companion connection may not work the "+string(order.Stage)+" stage.", unchanged,
			takeStep(core.RefusalAnyAgent, order.ID, "An agent allowed to work the "+string(order.Stage)+" stage can claim work order "+order.ID+"."))
	case CompanionCauseAssigned:
		return AssignedElsewhereRefusal(op, order, err)
	case CompanionCauseHandleUnknown:
		return refusal(err, RefusalCompanionHandleUnknown, "The companion connection does not register this agent handle.", unchanged,
			agentStep("Use an agent handle that the companion connection registers, then call "+string(op)+" again.", orderTool(op, order.ID)))
	}
	return err
}

// recoveryRefusalCause is the claim code of one WorkOrderRecoveryRefusal
// branch. Recover and redispatch keep the uncoded error.
type recoveryRefusalCause struct {
	code string
	err  error
}

// ClaimRecoveryRefusal is WorkOrderRecoveryRefusal for a claim: the same
// predicate, with the branch's coded refusal around the same error.
// Recover, redispatch, and the projected reads keep WorkOrderRecoveryRefusal.
func ClaimRecoveryRefusal(task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder) error {
	cause := workOrderRecoveryCause(task, order, taskOrders)
	if cause.err == nil {
		return nil
	}
	err := Refuse(cause.err)
	switch cause.code {
	case RefusalOrderSuperseded:
		successor := supersedingOrderID(order, taskOrders)
		return stopRefusal(err, OpClaim, RefusalOrderSuperseded,
			"Work order "+order.ID+" was replaced by work order "+successor+" of the same stage.", order.TaskID)
	case RefusalTaskTerminal:
		return stopRefusal(err, OpClaim, RefusalTaskTerminal,
			"Task "+task.ID+" is "+string(task.State)+", so its work orders take no claims.", order.TaskID)
	case RefusalMergeGateReached:
		return stopRefusal(err, OpClaim, RefusalMergeGateReached,
			"Task "+task.ID+" has reached the merge gate, so review seat "+order.ID+" takes no claims.", order.TaskID)
	case RefusalInvalidOrderStage:
		return InvalidOrderStageRefusal(order, err)
	case RefusalPlanGatePassed:
		return stopRefusal(err, OpClaim, RefusalPlanGatePassed,
			"Task "+task.ID+" has passed the plan gate, so plan order "+order.ID+" takes no claims.", order.TaskID)
	case RefusalVerifySuperseded:
		return stopRefusal(err, OpClaim, RefusalVerifySuperseded,
			"Task "+task.ID+" has moved past verify order "+order.ID+".", order.TaskID)
	case RefusalImplementationPassedVerify:
		return stopRefusal(err, OpClaim, RefusalImplementationPassedVerify,
			"Task "+task.ID+" has moved on to verification, so implement order "+order.ID+" takes no claims.", order.TaskID)
	case RefusalImplementationPassedReview:
		return stopRefusal(err, OpClaim, RefusalImplementationPassedReview,
			"Task "+task.ID+" has moved on to review, so implement order "+order.ID+" takes no claims.", order.TaskID)
	case RefusalVerifyDisabled:
		return stopRefusal(err, OpClaim, RefusalVerifyDisabled,
			"The frozen policy of task "+task.ID+" turns the verify stage off.", order.TaskID)
	case RefusalVerifyNotNext:
		return stopRefusal(err, OpClaim, RefusalVerifyNotNext,
			"The next stage of task "+task.ID+" is "+string(task.NextStage)+", not verify.", order.TaskID)
	case RefusalVerifyHeadMissing:
		return stopRefusal(err, OpClaim, RefusalVerifyHeadMissing,
			"Verify order "+order.ID+" names no head commit.", order.TaskID)
	case RefusalVerifyHeadChanged:
		return stopRefusal(err, OpClaim, RefusalVerifyHeadChanged,
			"Verify order "+order.ID+" names a head commit that is no longer the head to verify.", order.TaskID)
	}
	return err
}

// supersedingOrderID is the earliest later same-stage order that replaced
// order, as workOrderRecoveryRefusal finds it.
func supersedingOrderID(order core.WorkOrder, taskOrders []core.WorkOrder) string {
	for _, candidate := range taskOrders {
		if candidate.ID == order.ID || candidate.Stage != order.Stage || candidate.State == core.WorkOrderCancelled {
			continue
		}
		if candidate.CreatedAt.After(order.CreatedAt) || candidate.CreatedAt.Equal(order.CreatedAt) && candidate.ID > order.ID {
			return candidate.ID
		}
	}
	return ""
}

// ClaimPlanRevisionRefusal is WorkOrderPlanRevisionRefusal for a claim.
func ClaimPlanRevisionRefusal(task core.Task, events []core.Event, order core.WorkOrder) error {
	_, pending, readErr := PlanRevisionGateState(task, events)
	err := WorkOrderPlanRevisionRefusal(task, events, order.ID)
	if err == nil || !pending {
		return err
	}
	if readErr != nil {
		return PlanRevisionUnreadableRefusal(order, err)
	}
	return PlanRevisionPendingRefusal(order, err)
}

// PlanRevisionPendingRefusal refuses a claim while the task waits for the
// operator's plan-revision decision.
func PlanRevisionPendingRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalPlanRevisionPending,
		"Task "+order.TaskID+" waits for an operator decision on a plan revision request.", OpClaim.Unchanged(),
		operatorStep("Decide the plan revision request of task "+order.TaskID+" at its gate.", "conveyor task status "+order.TaskID))
}

// PlanRevisionUnreadableRefusal refuses a claim while the task's plan
// revision gate cannot be read.
func PlanRevisionUnreadableRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalPlanRevisionUnreadable,
		"Conveyor cannot read the plan revision request that task "+order.TaskID+" waits on.", OpClaim.Unchanged(),
		operatorStep("Inspect the plan revision request at the gate of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
}

// ClaimStopRefusal refuses a claim of an order whose retry is suppressed. It
// names the one cause the stored order shows: exhaustion and open checkpoints
// first, then the waits that Conveyor clears by itself, then the rest. A
// time is given only when the clock has set it; Conveyor never computes one
// from the release (DEC-185(1); feature-stops-clear-themselves change 1).
func ClaimStopRefusal(order core.WorkOrder, cause error) error {
	unchanged := OpClaim.Unchanged()
	switch {
	case order.Stage == core.StageReview && order.RetrySuppressionReason == core.AutomaticRecoveryExhaustedReason:
		return refusal(cause, RefusalReviewRoundExhausted,
			"Review seat "+order.ID+" has used all of its automatic recoveries.", unchanged,
			operatorStep("Use the review round recovery action of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
	case order.RetrySuppressionReason == core.AutomaticRecoveryExhaustedReason:
		return AutomaticRecoveryExhaustedRefusal(order, cause)
	case order.Checkpoint.Open() && order.Checkpoint.Class == core.WorkOrderCheckpointClassAuthorityConflict:
		return refusal(cause, RefusalAuthorityConflict,
			"Work order "+order.ID+" stopped at an authority conflict checkpoint.", unchanged,
			operatorStep("Resolve the conflict that the checkpoint of task "+order.TaskID+" cites.", "conveyor task status "+order.TaskID))
	case order.Checkpoint.Open():
		return refusal(cause, RefusalOperatorCheckpoint,
			"Work order "+order.ID+" stopped at an operator checkpoint.", unchanged,
			operatorStep("Answer the checkpoint of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
	case order.RetrySuppressionReason == core.WorkOrderReleaseReasonPlanRevisionRequested:
		return RevisionReleaseRefusal(order, cause)
	case order.Stage == core.StageReview && order.State == core.WorkOrderQueued &&
		(order.LastAttemptOutcome == core.WorkOrderOutcomeReleased || order.LastAttemptOutcome == core.WorkOrderOutcomeExpired):
		return refusal(cause, RefusalReviewRoundWait,
			"Review seat "+order.ID+" stopped, and its review round has not recovered it yet.", unchanged,
			factoryStep("Conveyor recovers the seat through its review round when the round is eligible.", time.Time{}))
	case PlainReleaseStop(order):
		return PlainReleaseWaitRefusal(order, cause)
	case order.RetrySuppressionReason == core.AttemptRetriesExhaustedReason:
		return refusal(cause, RefusalAttemptRetriesExhausted,
			"Work order "+order.ID+" has used all of its automatic retries.", unchanged,
			recoveryTimeStep(order, "Conveyor recovers the order at the scheduled time when it is eligible."))
	case order.LastAttemptOutcome == core.WorkOrderOutcomeExpired:
		return refusal(cause, RefusalLegacyLeaseWait,
			"The lease on work order "+order.ID+" expired, and the order waits for recovery.", unchanged,
			recoveryTimeStep(order, "Conveyor recovers the order at the scheduled time when it is eligible."))
	}
	return refusal(cause, RefusalRetrySuppressedOther,
		"Work order "+order.ID+" is held, and no rule lets Conveyor recover it by itself.", unchanged,
		readStep(order.TaskID, "Read the task status to see what holds the order."))
}

// AutomaticRecoveryExhaustedRefusal refuses a claim of an order that has
// used every automatic recovery of its window. The operator inspects the last
// failure and recovers the order.
func AutomaticRecoveryExhaustedRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalAutomaticRecoveryExhausted,
		"Work order "+order.ID+" has used all of its automatic recoveries.", OpClaim.Unchanged(),
		operatorStep("Inspect the last failure of work order "+order.ID+", then use the recovery action of task "+order.TaskID+".", "conveyor task status "+order.TaskID))
}

// recoveryTimeStep is the factory's recovery, at the clock's time when set.
func recoveryTimeStep(order core.WorkOrder, text string) *core.RefusalStep {
	if !order.NextAutomaticRecoveryAt.IsZero() {
		text += " The next recovery is at " + afterText(order.NextAutomaticRecoveryAt) + "."
	}
	return factoryStep(text, order.NextAutomaticRecoveryAt)
}

// PlainReleaseWaitRefusal refuses a claim of a plainly released order before
// Conveyor recovers it. When the clock has set the next recovery time, the
// step gives it as after. Before that, the step says that Conveyor schedules
// the next try at its next check, and names the task status read
// (coordinator answer to the plan's first question).
func PlainReleaseWaitRefusal(order core.WorkOrder, cause error) error {
	text := "Conveyor recovers the order after a short wait."
	if order.NextAutomaticRecoveryAt.IsZero() {
		text += " Conveyor schedules the next try at its next check. Read " + taskStatusTool(order.TaskID) + " to see the time."
	} else {
		text += " The next recovery is at " + afterText(order.NextAutomaticRecoveryAt) + "."
	}
	return refusal(cause, RefusalPlainReleaseWait,
		"An agent released work order "+order.ID+", and Conveyor has not recovered it yet.", OpClaim.Unchanged(),
		factoryStep(text, order.NextAutomaticRecoveryAt))
}

// RevisionReleaseRefusal refuses a claim of an order that a plan revision
// request released.
func RevisionReleaseRefusal(order core.WorkOrder, cause error) error {
	return refusal(cause, RefusalRevisionRelease,
		"A plan revision request released work order "+order.ID+".", OpClaim.Unchanged(),
		readStep(order.TaskID, "Read the task status to see the outcome of the plan revision request."))
}

// RefineClaimStop narrows a claim stop that Conveyor would clear by itself
// with what only the service knows: a plan revision request released the
// order, the workspace turns automatic recovery off, the task state does not
// admit it, or the recovery window of a plain release is used up. Any other
// error passes unchanged.
//
// For a plain release it asks the clock's own decision,
// DecideAutomaticRecoveryAtPlanGate, at now. That call is pure: the refusal
// schedules, writes, and counts nothing. When the clock would stop the order
// as exhausted, the refusal is the exhausted-recovery stop the clock records.
// A window that has rolled counts from zero, so the clock schedules a new
// try and the refusal keeps the plain release wait (DEC-185(1);
// req-refusal-next-step AC-1.1, AC-1.3).
func RefineClaimStop(err error, order core.WorkOrder, task core.Task, policy config.RecoveryPolicy, revisionRelease bool, now time.Time) error {
	var typed *core.Refusal
	if !errors.As(err, &typed) {
		return err
	}
	switch typed.Code {
	case RefusalPlainReleaseWait, RefusalAttemptRetriesExhausted, RefusalLegacyLeaseWait, RefusalReviewRoundWait:
	default:
		return err
	}
	cause := typed.Unwrap()
	if typed.Code == RefusalPlainReleaseWait && revisionRelease {
		return RevisionReleaseRefusal(order, cause)
	}
	// A bound of 0 turns off the order clock and the review round's
	// automatic act alike (DecideAutomaticReviewAct), so no wait names the
	// factory then.
	if policy.AutomaticRecoveries == 0 {
		return refusal(cause, RefusalRecoveryDisabled,
			"Automatic recovery is off in this workspace, so Conveyor does not recover work order "+order.ID+".", OpClaim.Unchanged(),
			readStep(order.TaskID, "Read the task status to see who recovers the order."))
	}
	planGateRiskOrderID := ""
	if order.Stage == core.StageRisk && PlanGateRiskTask(task) {
		planGateRiskOrderID = order.ID
	}
	admitted := AutomaticRecoveryTaskAdmits(task, order, planGateRiskOrderID)
	if !admitted {
		return refusal(cause, RefusalRecoveryNotAdmitted,
			"Task "+task.ID+" is "+string(task.State)+", so Conveyor does not recover work order "+order.ID+" now.", OpClaim.Unchanged(),
			readStep(order.TaskID, "Read the task status to see what the task waits for."))
	}
	if typed.Code == RefusalPlainReleaseWait &&
		DecideAutomaticRecoveryAtPlanGate(policy, task, order, planGateRiskOrderID, now).Kind == AutomaticRecoveryExhausted {
		return AutomaticRecoveryExhaustedRefusal(order, cause)
	}
	return err
}

// ClaimEnforceRefusal is the claim's recheck of the stored order after
// admission. Timed out and cancelled orders get their codes. A stored stale
// state cannot reach here: the snapshot-free read normalizes it first.
func ClaimEnforceRefusal(order core.WorkOrder) error {
	switch order.State {
	case core.WorkOrderTimedOut:
		return ExecutionDeadlineRefusal(OpClaim, order, ErrWorkOrderTimedOut)
	case core.WorkOrderCancelled:
		return OrderCancelledRefusal(OpClaim, order, ErrWorkOrderCancelled)
	}
	return nil
}

// ReleaseInputRefusal codes a release argument that the service refused.
// The caller corrects the named field as fix says and releases again with
// the session that claimed the order.
func ReleaseInputRefusal(orderID, code, message, fix string, cause error) error {
	text := fix + " Then release work order " + orderID + " again with the session_id that claimed it."
	return refusal(cause, code, message, OpRelease.Unchanged(), agentStep(text, orderTool(OpRelease, orderID)))
}

// RefusalCode is the code of the typed refusal in err's chain, or "" when
// err carries none.
func RefusalCode(err error) string {
	var typed *core.Refusal
	if errors.As(err, &typed) {
		return typed.Code
	}
	return ""
}

// RefusalCauseText is the text of the error that the typed refusal in err's
// chain wraps, or err's own text when it carries none. It shows the original
// error a constructor kept.
func RefusalCauseText(err error) string {
	if err == nil {
		return ""
	}
	var typed *core.Refusal
	if errors.As(err, &typed) && typed.Unwrap() != nil {
		return typed.Unwrap().Error()
	}
	return err.Error()
}
