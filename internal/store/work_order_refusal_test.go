package store

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestWorkOrderRefusalTable lists every refusal of claim_work_order,
// renew_work_order, and release_work_order with its code, actor, and next
// step, and every exception that keeps its earlier answer
// (req-refusal-next-step AC-1.1 to AC-1.6; feature-refusal-next-step
// change 2). It is one table test: each row is one cause.
func TestWorkOrderRefusalTable(t *testing.T) {
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	cause := errors.New("original cause")
	base := core.WorkOrder{ID: "ord-1", TaskID: "task-1", Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: now.Add(-time.Hour)}
	with := func(edit func(*core.WorkOrder)) core.WorkOrder {
		order := base
		edit(&order)
		return order
	}
	live := func(o *core.WorkOrder) {
		o.State, o.SessionID, o.ClaimantID = core.WorkOrderClaimed, "s-1", "run:usr_a"
		o.LeaseExpiresAt, o.ExecutionDeadline = now.Add(time.Minute), now.Add(time.Hour)
	}
	loss := func(op WorkOrderCallOp, order *core.WorkOrder, session string) error {
		return ClaimLoss{Op: op, OrderID: "ord-1", Order: order, SessionID: session, ClaimantID: "run:usr_a", Now: now}.Refusal()
	}
	ptr := func(order core.WorkOrder) *core.WorkOrder { return &order }
	scheduled := now.Add(5 * time.Minute)
	task := core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageImplement}
	policy := config.DefaultRecoveryPolicy()
	plainRelease := with(func(o *core.WorkOrder) {
		o.LastAttemptOutcome, o.RetrySuppressed, o.LastAttemptID = core.WorkOrderOutcomeReleased, true, "attempt-1"
	})
	plainScheduled := plainRelease
	plainScheduled.NextAutomaticRecoveryAt = scheduled
	// The window's last recovery is used: the clock's decision at now is
	// exhausted. The same count in a window that has rolled counts from zero.
	releasedSeat := plainRelease
	releasedSeat.Stage = core.StageReview
	exhaustedWindow := plainRelease
	exhaustedWindow.AutomaticRecoveryCount, exhaustedWindow.AutomaticRecoveryWindowStartedAt = policy.AutomaticRecoveries, now.Add(-time.Hour)
	rolledWindow := exhaustedWindow
	rolledWindow.AutomaticRecoveryWindowStartedAt = now.Add(-policy.Window - time.Second)
	successor := with(func(o *core.WorkOrder) { o.ID, o.CreatedAt = "ord-2", now })
	verifyOrder := with(func(o *core.WorkOrder) { o.Stage, o.HeadSHA = core.StageVerify, "old-head" })
	verifyTask := core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "new-head", SetupContract: config.PolicyContract{VerifyStage: true}}
	modelErr := ReviewSeatModelRefusal(core.Task{ID: "task-1", SetupContract: config.PolicyContract{Review: config.ReviewPanel{DistinctModels: true}}},
		with(func(o *core.WorkOrder) { o.Stage, o.ReviewRound, o.ReviewSeat = core.StageReview, 1, 2 }), "", nil, now)
	companion := func(c CompanionClaimCause) error {
		return CompanionRefusal(OpClaim, base, WithCompanionCause(c, companionClaimRefused("detail")))
	}
	stop := core.RefusalActor("")
	rows := []struct {
		name     string
		err      error
		code     string
		actor    core.RefusalActor
		op       WorkOrderCallOp
		wrapped  error
		invoke   string
		after    *time.Time
		contains string
	}{
		// Input and lost-claim causes of the three tools.
		{"claim without session", SessionRequiredRefusal(OpClaim, "ord-1", cause), RefusalSessionRequired, core.RefusalThisAgent, OpClaim, cause, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"renewal without session", loss(OpRenew, ptr(base), ""), RefusalSessionRequired, core.RefusalThisAgent, OpRenew, ErrWorkOrderClaimLost, `renew_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"release without session", loss(OpRelease, nil, ""), RefusalSessionRequired, core.RefusalThisAgent, OpRelease, ErrWorkOrderClaimLost, `release_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"claim without client token", ClientTokenRequiredRefusal("ord-1", cause), RefusalClientTokenRequired, core.RefusalThisAgent, OpClaim, cause, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"claim without claimant identity", ClaimantIdentityMissingRefusal("ord-1", cause), RefusalClaimantIdentityMissing, core.RefusalThisAgent, OpClaim, cause, `claim_work_order({"work_order_id":"ord-1"})`, nil, "credential"},
		{"blank order ID", ClaimLoss{Op: OpRenew, SessionID: "s-1", Now: now}.Refusal(), RefusalOrderIDRequired, core.RefusalThisAgent, OpRenew, ErrWorkOrderClaimLost, "list_work_orders", nil, ""},
		{"lease lapsed, nobody else claimed", loss(OpRenew, ptr(with(func(o *core.WorkOrder) { live(o); o.LeaseExpiresAt = now.Add(-time.Second) })), "s-1"),
			RefusalLeaseExpired, core.RefusalThisAgent, OpRenew, ErrWorkOrderClaimLost, `claim_work_order({"work_order_id":"ord-1"}) then get_work_order({"work_order_id":"ord-1"})`, nil, "returned the order to the queue"},
		{"lease lapse already persisted", loss(OpRelease, ptr(with(func(o *core.WorkOrder) {
			o.LastAttemptOutcome, o.LastAttemptID = core.WorkOrderOutcomeExpired, "attempt-1"
		})), "s-1"), RefusalLeaseExpired, core.RefusalThisAgent, OpRelease, ErrWorkOrderClaimLost, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"reassigned to another session", loss(OpRenew, ptr(with(func(o *core.WorkOrder) { live(o); o.SessionID = "s-2" })), "s-1"), RefusalClaimReassigned, stop, OpRenew, ErrWorkOrderClaimLost, "", nil, "Another session"},
		{"deadline passed before the lease", loss(OpRelease, ptr(with(func(o *core.WorkOrder) {
			live(o)
			o.LeaseExpiresAt, o.ExecutionDeadline = now.Add(-time.Minute), now.Add(-time.Second)
		})), "s-1"), RefusalExecutionDeadlinePassed, stop, OpRelease, ErrWorkOrderClaimLost, "", nil, "execution deadline"},
		{"submitted order", loss(OpRelease, ptr(with(func(o *core.WorkOrder) { live(o); o.State = core.WorkOrderSubmitted })), "s-1"), RefusalOrderSubmitted, stop, OpRelease, ErrWorkOrderClaimLost, "", nil, "submitted"},
		{"completed order", loss(OpRelease, ptr(with(func(o *core.WorkOrder) { live(o); o.State = core.WorkOrderCompleted })), "s-1"), RefusalOrderCompleted, stop, OpRelease, ErrWorkOrderClaimLost, "", nil, "complete"},
		{"cancelled order", loss(OpRenew, ptr(with(func(o *core.WorkOrder) { o.State = core.WorkOrderCancelled })), "s-1"), RefusalOrderCancelled, stop, OpRenew, ErrWorkOrderClaimLost, "", nil, "cancelled"},
		{"no matching claim", loss(OpRenew, ptr(base), "s-1"), RefusalClaimNotHeld, stop, OpRenew, ErrWorkOrderClaimLost, "", nil, "does not hold"},
		{"an earlier worker's lapsed lease", loss(OpRenew, ptr(with(func(o *core.WorkOrder) {
			live(o)
			o.SessionID, o.ClaimantID, o.LeaseExpiresAt = "s-9", "worker", now.Add(-time.Second)
		})), "s-1"), RefusalClaimNotHeld, stop, OpRenew, ErrWorkOrderClaimLost, "", nil, ""},
		{"preempted claim", ClaimPreemptedRefusal(OpRenew, base, ErrWorkOrderPreempted), RefusalClaimPreempted, stop, OpRenew, ErrWorkOrderPreempted, "", nil, "operator"},
		{"released at checkpoint", ReleasedAtCheckpointRefusal(OpRenew, base, ErrWorkOrderReleasedAtCheckpoint), RefusalReleasedAtCheckpoint, stop, OpRenew, ErrWorkOrderReleasedAtCheckpoint, "", nil, "checkpoint"},
		{"cancelled by event", OrderCancelledRefusal(OpRelease, base, ErrWorkOrderCancelled), RefusalOrderCancelled, stop, OpRelease, ErrWorkOrderCancelled, "", nil, ""},
		{"accepted review seat", ReviewVerdictRecordedRefusal(OpRelease, base, cause), RefusalReviewVerdictRecorded, stop, OpRelease, cause, "", nil, "accepted verdict"},
		{"release with another session", ClaimSessionMismatchRefusal("ord-1", ErrWorkOrderClaimLost), RefusalClaimSessionMismatch, core.RefusalThisAgent, OpRelease, ErrWorkOrderClaimLost, `release_work_order({"work_order_id":"ord-1"})`, nil, ""},

		// Claim admission.
		{"live claim", WorkOrderAlreadyClaimed(with(live)), WorkOrderAlreadyClaimedCode, core.RefusalThisAgent, "", nil, `get_task_status({"task_id":"task-1"})`, nil, ""},
		{"same stage claimed", ActiveClaimConflictRefusal(base, core.StageImplement, cause), RefusalSameStageClaimActive, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, ""},
		{"verify claimed beside implement", ActiveClaimConflictRefusal(base, core.StageVerify, cause), RefusalExecutorClaimConflict, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, ""},
		{"unmerged dependencies", DependenciesUnmergedRefusal(base, cause), RefusalDependenciesUnmerged, core.RefusalThisAgent, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"plan revision pending", PlanRevisionPendingRefusal(base, cause), RefusalPlanRevisionPending, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"plan revision unreadable", PlanRevisionUnreadableRefusal(base, cause), RefusalPlanRevisionUnreadable, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"superseded order", ClaimRecoveryRefusal(task, base, []core.WorkOrder{base, successor}), RefusalOrderSuperseded, stop, OpClaim, nil, "", nil, "ord-2"},
		{"terminal task", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskMerged}, with(func(o *core.WorkOrder) { o.LastAttemptOutcome = "released" }), nil), RefusalTaskTerminal, stop, OpClaim, nil, "", nil, "merged"},
		{"review seat at the merge gate", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskApproved}, with(func(o *core.WorkOrder) { o.Stage, o.LastAttemptOutcome = core.StageReview, "released" }), nil), RefusalMergeGateReached, stop, OpClaim, nil, "", nil, "merge gate"},
		{"invalid stage", ClaimRecoveryRefusal(task, with(func(o *core.WorkOrder) { o.Stage = "bogus" }), nil), RefusalInvalidOrderStage, core.RefusalOperator, OpClaim, nil, "conveyor task status task-1", nil, ""},
		{"plan gate passed", ClaimRecoveryRefusal(task, with(func(o *core.WorkOrder) { o.Stage = core.StageSpec }), nil), RefusalPlanGatePassed, stop, OpClaim, nil, "", nil, "plan gate"},
		{"verify superseded", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "old-head", SetupContract: config.PolicyContract{VerifyStage: true}}, verifyOrder, nil),
			RefusalVerifyNotNext, stop, OpClaim, nil, "", nil, "review"},
		{"implementation passed verify", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageVerify}, base, nil), RefusalImplementationPassedVerify, stop, OpClaim, nil, "", nil, "verification"},
		{"implementation passed review", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageReview}, base, nil), RefusalImplementationPassedReview, stop, OpClaim, nil, "", nil, "review"},
		{"verify stage off", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageVerify}, verifyOrder, nil), RefusalVerifyDisabled, stop, OpClaim, nil, "", nil, ""},
		{"verify not next", ClaimRecoveryRefusal(core.Task{ID: "task-1", State: core.TaskRunning, NextStage: core.StageImplement, SetupContract: config.PolicyContract{VerifyStage: true}}, verifyOrder, nil), RefusalVerifyNotNext, stop, OpClaim, nil, "", nil, ""},
		{"verify head missing", ClaimRecoveryRefusal(verifyTask, with(func(o *core.WorkOrder) { o.Stage = core.StageVerify }), nil), RefusalVerifyHeadMissing, stop, OpClaim, nil, "", nil, ""},
		{"verify head changed", ClaimRecoveryRefusal(verifyTask, verifyOrder, nil), RefusalVerifyHeadChanged, stop, OpClaim, nil, "", nil, ""},
		{"state no claim accepts", OrderNotClaimableRefusal(with(func(o *core.WorkOrder) { o.State = core.WorkOrderSubmitted }), cause), RefusalOrderNotClaimable, stop, OpClaim, cause, "", nil, "submitted"},
		{"timed out claim", ExecutionDeadlineRefusal(OpClaim, base, ErrWorkOrderTimedOut), RefusalExecutionDeadlinePassed, stop, OpClaim, ErrWorkOrderTimedOut, "", nil, ""},
		{"stored timeout invalid", TimeoutSnapshotInvalidRefusal(base, cause), RefusalTimeoutSnapshotInvalid, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"stage timeout missing", TimeoutUnavailableRefusal(base, cause), RefusalTimeoutUnavailable, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},

		// Retry and recovery waits; exhaustion and checkpoints come first.
		{"retry backoff", RetryBackoffRefusal(with(func(o *core.WorkOrder) { o.NextRetryAt = scheduled }), cause), RefusalRetryBackoff, core.RefusalThisAgent, OpClaim, cause, `claim_work_order({"work_order_id":"ord-1"})`, &scheduled, ""},
		{"plain release before the clock", ClaimStopRefusal(plainRelease, cause), RefusalPlainReleaseWait, core.RefusalFactory, OpClaim, cause, "", nil, `next check. Read get_task_status({"task_id":"task-1"})`},
		{"plain release scheduled", ClaimStopRefusal(plainScheduled, cause), RefusalPlainReleaseWait, core.RefusalFactory, OpClaim, cause, "", &scheduled, "2026-12-18T14:05:00Z"},
		{"exhausted bound", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			*o = plainRelease
			o.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason
		}), cause), RefusalAutomaticRecoveryExhausted, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"authority conflict checkpoint", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			*o = plainRelease
			o.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "x", Class: core.WorkOrderCheckpointClassAuthorityConflict}
		}), cause), RefusalAuthorityConflict, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"operator checkpoint", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			*o = plainRelease
			o.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "x"}
		}), cause), RefusalOperatorCheckpoint, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"plan revision release", RefineClaimStop(ClaimStopRefusal(plainRelease, cause), plainRelease, task, policy, true, now), RefusalRevisionRelease, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, ""},
		{"released review seat", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			*o = plainRelease
			o.Stage = core.StageReview
		}), cause), RefusalReviewRoundWait, core.RefusalFactory, OpClaim, cause, "", nil, "review round"},
		{"review seat exhausted", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			*o = plainRelease
			o.Stage, o.RetrySuppressionReason = core.StageReview, core.AutomaticRecoveryExhaustedReason
		}), cause), RefusalReviewRoundExhausted, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, ""},
		{"attempt retries exhausted", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			o.RetrySuppressed, o.RetrySuppressionReason, o.NextAutomaticRecoveryAt = true, core.AttemptRetriesExhaustedReason, scheduled
		}), cause), RefusalAttemptRetriesExhausted, core.RefusalFactory, OpClaim, cause, "", &scheduled, ""},
		{"earlier worker's lease", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			o.RetrySuppressed, o.LastAttemptOutcome = true, core.WorkOrderOutcomeExpired
		}), cause), RefusalLegacyLeaseWait, core.RefusalFactory, OpClaim, cause, "", nil, ""},
		{"claim that expired an earlier worker's lease", ClaimExpiredLeaseRefusal(with(func(o *core.WorkOrder) { live(o); o.ClaimantID, o.LeaseExpiresAt = "worker", now.Add(-time.Second) }), now, cause),
			RefusalLegacyLeaseWait, core.RefusalFactory, OpClaim, cause, "", nil, ""},
		{"claim that expired a run lease", ClaimExpiredLeaseRefusal(with(func(o *core.WorkOrder) { live(o); o.LeaseExpiresAt = now.Add(-time.Second) }), now, cause),
			RefusalLeaseExpired, core.RefusalThisAgent, OpClaim, cause, `claim_work_order({"work_order_id":"ord-1"}) then get_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"plain release after the window's last recovery", RefineClaimStop(ClaimStopRefusal(exhaustedWindow, cause), exhaustedWindow, task, policy, false, now),
			RefusalAutomaticRecoveryExhausted, core.RefusalOperator, OpClaim, cause, "conveyor task status task-1", nil, "used all of its automatic recoveries"},
		{"plain release after the window rolled", RefineClaimStop(ClaimStopRefusal(rolledWindow, cause), rolledWindow, task, policy, false, now),
			RefusalPlainReleaseWait, core.RefusalFactory, OpClaim, cause, "", nil, `next check. Read get_task_status({"task_id":"task-1"})`},
		{"recovery off in the workspace", RefineClaimStop(ClaimStopRefusal(plainRelease, cause), plainRelease, task, config.RecoveryPolicy{}, false, now), RefusalRecoveryDisabled, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, "off"},
		{"released review seat with recovery off", RefineClaimStop(ClaimStopRefusal(releasedSeat, cause), releasedSeat, task, config.RecoveryPolicy{}, false, now),
			RefusalRecoveryDisabled, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, "off"},
		{"task does not admit recovery", RefineClaimStop(ClaimStopRefusal(plainRelease, cause), plainRelease, core.Task{ID: "task-1", State: core.TaskAwaiting}, policy, false, now), RefusalRecoveryNotAdmitted, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, ""},
		{"other suppression", ClaimStopRefusal(with(func(o *core.WorkOrder) {
			o.RetrySuppressed, o.RetrySuppressionReason = true, core.IdenticalFailureSuppressionReason
		}), cause), RefusalRetrySuppressedOther, core.RefusalThisAgent, OpClaim, cause, `get_task_status({"task_id":"task-1"})`, nil, ""},

		// Independence and reported models.
		{"self review", ReviewNotIndependentRefusal(base, cause), RefusalReviewNotIndependent, core.RefusalAnyAgent, OpClaim, cause, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"risk independence", RiskNotIndependentRefusal(base, ErrRiskOrderNotIndependent), RefusalRiskNotIndependent, core.RefusalAnyAgent, OpClaim, ErrRiskOrderNotIndependent, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"blank reported model", ReviewSeatModelClaimRefusal(base, " ", modelErr), RefusalReviewModelMissing, core.RefusalThisAgent, OpClaim, ErrReviewSeatModelNotDistinct, "", nil, ""},
		{"model another seat holds", ReviewSeatModelClaimRefusal(base, "model-a", modelErr), RefusalReviewSeatModelNotDistinct, core.RefusalThisAgent, OpClaim, ErrReviewSeatModelNotDistinct, "", nil, "model-a"},

		// Crate branch.
		{"store without crates", CrateStoreUnavailableRefusal(base, "crate-1", cause), RefusalCrateStoreUnavailable, core.RefusalOperator, OpClaim, cause, "", nil, "crate-1"},
		{"no GitHub repository", CrateRepositoryUnconfiguredRefusal(base, "repo-1", cause), RefusalCrateRepositoryUnconfigured, core.RefusalOperator, OpClaim, cause, "", nil, "repo-1"},
		{"crate branch not ensured", CrateBranchUnavailableRefusal(base, "crate/x", "o/r", cause), RefusalCrateBranchUnavailable, core.RefusalOperator, OpClaim, cause, "", nil, "crate/x"},

		// Assignment and Companion connections.
		{"member assignee", AssignedElsewhereClaim(base, MemberClaimRefusal("task-1", &core.TaskAssignee{UserID: "usr_b"}, "usr_a", core.StageImplement)), RefusalAssignedElsewhere, core.RefusalAnyAgent, OpClaim, nil, `claim_work_order({"work_order_id":"ord-1"})`, nil, "task task-1 is assigned to usr_b; only that assignee may claim its work orders."},
		{"companion assignee on renewal", CompanionRefusal(OpRenew, base, CompanionAssignedRefusal(&core.TaskAssignee{UserID: "usr_b"})), RefusalAssignedElsewhere, core.RefusalAnyAgent, OpRenew, ErrCompanionClaimRefused, "", nil, "task is assigned to usr_b; only that assignee may claim its work orders."},
		{"companion identity incomplete", companion(CompanionCauseIncomplete), RefusalCompanionIncomplete, core.RefusalThisAgent, OpClaim, ErrCompanionClaimRefused, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"companion store missing", companion(CompanionCauseStoreUnavailable), RefusalCompanionStoreUnavailable, core.RefusalOperator, OpClaim, ErrCompanionClaimRefused, "", nil, ""},
		{"companion revoked", companion(CompanionCauseRevoked), RefusalCompanionRevoked, core.RefusalOperator, OpClaim, ErrCompanionClaimRefused, "", nil, ""},
		{"companion owner inactive", companion(CompanionCauseOwnerInactive), RefusalCompanionOwnerInactive, core.RefusalOperator, OpClaim, ErrCompanionClaimRefused, "", nil, ""},
		{"companion without claim_work", companion(CompanionCauseCapabilityMissing), RefusalCompanionClaimCapability, core.RefusalOperator, OpClaim, ErrCompanionClaimRefused, "", nil, "claim_work"},
		{"companion stage denied", companion(CompanionCauseStageDenied), RefusalCompanionStageDenied, core.RefusalAnyAgent, OpClaim, ErrCompanionClaimRefused, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"companion handle unknown", companion(CompanionCauseHandleUnknown), RefusalCompanionHandleUnknown, core.RefusalThisAgent, OpClaim, ErrCompanionClaimRefused, `claim_work_order({"work_order_id":"ord-1"})`, nil, ""},

		// Release input.
		{"checkpoint not an object", ReleaseInputRefusal("ord-1", RefusalCheckpointInvalid, "The checkpoint is not a valid object.", "Fix.", cause), RefusalCheckpointInvalid, core.RefusalThisAgent, OpRelease, cause, `release_work_order({"work_order_id":"ord-1"})`, nil, ""},
		{"release cause unsupported", ReleaseInputRefusal("ord-1", RefusalReleaseCauseInvalid, "The release cause is not a supported cause.", "Fix.", cause), RefusalReleaseCauseInvalid, core.RefusalThisAgent, OpRelease, cause, `release_work_order({"work_order_id":"ord-1"})`, nil, ""},
	}
	// The review seat refusals in full. Only the two model refusals tell the
	// refused agent to stop, report, and exit, and they name no tool, so the
	// agent finds nothing to call. The independence and accepted-seat rows
	// keep the texts they had, and the independence row shows that a claim
	// tool is visible in the same rendered texts when a step names one.
	const stopReportExit = "Stop, report this refusal to the session that started you, and exit without releasing anything. "
	exact := map[string]struct {
		body             core.RefusalBody
		toolSays, cliEnd string
	}{
		"blank reported model": {core.RefusalBody{
			Error:     "review_model_missing",
			Message:   "Review round 0 of task task-1 needs the reported model of each seat, and this claim reports none. The other seats of the round report no model.",
			Unchanged: "This call did not grant a claim.",
			NextStep:  &core.RefusalStep{Actor: "this_agent", Text: stopReportExit + "For the starting session: a reviewer whose harness reports its model can claim review seat ord-1."},
		}, "", ""},
		"model another seat holds": {core.RefusalBody{
			Error:     "review_seat_model_not_distinct",
			Message:   "Model model-a repeats the model of another seat of review round 0 of task task-1. The other seats of the round report no model.",
			Unchanged: "This call did not grant a claim.",
			NextStep:  &core.RefusalStep{Actor: "this_agent", Text: stopReportExit + "For the starting session: a reviewer on a different model can claim review seat ord-1."},
		}, "", ""},
		"self review": {core.RefusalBody{
			Error:     "review_not_independent",
			Message:   "This session or client token already claimed the implementation or another seat of this review round of task task-1.",
			Unchanged: "This call did not grant a claim.",
			NextStep: &core.RefusalStep{Actor: "any_agent", Text: "An independent session with a new session_id and a new client_token can claim review seat ord-1.",
				Tool: `claim_work_order({"work_order_id":"ord-1"}) then get_work_order({"work_order_id":"ord-1"})`},
		}, ` (tool claim_work_order({"work_order_id":"ord-1"}) then get_work_order({"work_order_id":"ord-1"}))`,
			` (claim_work_order({"work_order_id":"ord-1"}) then get_work_order({"work_order_id":"ord-1"}))`},
		"accepted review seat": {core.RefusalBody{
			Error:     "review_verdict_recorded",
			Message:   "Review seat ord-1 already has an accepted verdict.",
			Unchanged: `This call did not release the order. This agent must stop. There is no next step for this agent. Read get_task_status({"task_id":"task-1"}) to see what the task awaits.`,
		}, "", ""},
	}
	messages := map[string]string{}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var refusal *core.Refusal
			if !errors.As(row.err, &refusal) {
				t.Fatalf("err = %v, want a typed refusal", row.err)
			}
			if refusal.Code != row.code {
				t.Fatalf("code = %q, want %q", refusal.Code, row.code)
			}
			if row.wrapped != nil && !errors.Is(row.err, row.wrapped) {
				t.Fatalf("errors.Is(%v) lost the original error", row.wrapped)
			}
			if strings.TrimSpace(refusal.Message) == "" || row.err.Error() != refusal.Message {
				t.Fatalf("message = %q, error = %q", refusal.Message, row.err.Error())
			}
			// The merged live-claim refusal keeps its own unchanged text
			// (261218-ab4fe5); every refusal of this table names its tool.
			if row.op != "" && !strings.HasPrefix(refusal.Unchanged, row.op.Unchanged()) {
				t.Fatalf("unchanged = %q, want it to start with %q", refusal.Unchanged, row.op.Unchanged())
			}
			body := refusal.Body()
			text := body.ToolText("")
			for _, placeholder := range []string{"…", "<id>", "<task", "<order", "%!"} {
				if strings.Contains(text, placeholder) {
					t.Fatalf("text holds placeholder %q: %s", placeholder, text)
				}
			}
			if row.contains != "" && !strings.Contains(text, row.contains) {
				t.Fatalf("text = %q, want %q", text, row.contains)
			}
			if row.actor == stop {
				// AC-1.2: no step; the text says this agent stops and names
				// the task status read with the real task ID.
				if refusal.NextStep != nil {
					t.Fatalf("stop refusal has a step: %+v", refusal.NextStep)
				}
				if !strings.Contains(refusal.Unchanged, `This agent must stop. There is no next step for this agent. Read get_task_status({"task_id":"task-1"})`) {
					t.Fatalf("stop text = %q", refusal.Unchanged)
				}
			} else {
				if refusal.NextStep == nil || refusal.NextStep.Actor != row.actor || strings.TrimSpace(refusal.NextStep.Text) == "" {
					t.Fatalf("step = %+v, want actor %q", refusal.NextStep, row.actor)
				}
				if !strings.Contains(text, "Next: "+row.actor.Words()+": ") {
					t.Fatalf("tool text names no actor: %s", text)
				}
			}
			if row.invoke != "" && !strings.Contains(text, row.invoke) {
				t.Fatalf("text = %q, want invocation %q", text, row.invoke)
			}
			if (row.after == nil) != (refusal.NextStep == nil || refusal.NextStep.After == nil) {
				t.Fatalf("after = %+v, want %v", refusal.NextStep, row.after)
			}
			if row.after != nil && !refusal.NextStep.After.Equal(*row.after) {
				t.Fatalf("after = %v, want %v", refusal.NextStep.After, row.after)
			}
			if strings.Contains(refusal.Message+refusal.Unchanged+text, "claimant_id is required") || strings.Contains(text, "requires redispatch") || strings.Contains(text, "operator recovery is required") {
				t.Fatalf("text keeps a retired sentence: %s", text)
			}
			// Every other refusal has its own step, so the stop, report, and
			// exit text must not spread to one of them.
			if carries := strings.Contains(text, strings.TrimSpace(stopReportExit)); carries != (row.code == RefusalReviewModelMissing || row.code == RefusalReviewSeatModelNotDistinct) {
				t.Fatalf("code %s carries the stop, report, and exit text = %t: %s", row.code, carries, text)
			}
			want, ok := exact[row.name]
			if !ok {
				return
			}
			delete(exact, row.name)
			if !reflect.DeepEqual(body, want.body) {
				t.Fatalf("refusal = %+v step %+v, want %+v step %+v", body, body.NextStep, want.body, want.body.NextStep)
			}
			said, printed := want.body.Error+": "+want.body.Message+" "+want.body.Unchanged, want.body.Message+" "+want.body.Unchanged
			if want.body.NextStep != nil {
				next := " Next: " + map[core.RefusalActor]string{"this_agent": "You", "any_agent": "Another agent"}[want.body.NextStep.Actor] + ": " + want.body.NextStep.Text
				said, printed = said+next+want.toolSays, printed+next+want.cliEnd
			}
			if text != said {
				t.Fatalf("tool text = %q, want %q", text, said)
			}
			if got := body.CommandText(); got != printed {
				t.Fatalf("command text = %q, want %q", got, printed)
			}
		})
		// AC-1.3: two causes never share a text.
		if prior, ok := messages[row.err.Error()]; ok && prior != row.code {
			t.Errorf("codes %s and %s share the text %q", prior, row.code, row.err.Error())
		}
		messages[row.err.Error()] = row.code
	}
	if len(exact) != 0 {
		t.Errorf("no row checked these full texts: %v", exact)
	}

	// Exceptions keep their earlier answer and add no detail (AC-1.6;
	// DEC-19): an unknown or hidden order, a session another identity
	// holds, and an earlier worker's order.
	for name, err := range map[string]error{
		"unknown or hidden order":   loss(OpRelease, nil, "s-1"),
		"other person's live claim": loss(OpRelease, ptr(with(func(o *core.WorkOrder) { live(o); o.SessionID, o.ClaimantID = "s-2", "run:usr_b" })), "s-1"),
		"identity mismatch":         loss(OpRenew, ptr(with(func(o *core.WorkOrder) { live(o); o.ClaimantID = "run:usr_b"; o.LeaseExpiresAt = now.Add(-time.Second) })), "s-1"),
		"live claim, other check":   loss(OpRelease, ptr(with(live)), "s-1"),
		"former worker":             ClaimLoss{Op: OpRenew, OrderID: "ord-1", Order: ptr(with(func(o *core.WorkOrder) { live(o); o.WorkerID = "w-1" })), SessionID: "s-1", Now: now}.Refusal(),
		"opaque companion":          CompanionRefusal(OpClaim, base, companionClaimRefused("the companion connection is not in this workspace")),
		"other risk error":          RiskNotIndependentRefusal(base, cause),
	} {
		if code := RefusalCode(err); code != "" {
			t.Errorf("%s: code %q, want the earlier answer", name, code)
		}
	}
	if err := loss(OpRelease, nil, "s-1"); err != ErrWorkOrderClaimLost {
		t.Errorf("unknown order = %v, want the generic lost claim", err)
	}
	if err := ClaimRecoveryRefusal(task, base, []core.WorkOrder{base}); err != nil {
		t.Errorf("claimable order refused: %v", err)
	}
	// Recover and redispatch carry their own typed refusal under the claim's
	// code for the same cause (261218-075ca4; req-refusal-next-step AC-1.3).
	if RefusalCode(WorkOrderRecoveryRefusal(task, base, []core.WorkOrder{base, successor})) != RefusalOrderSuperseded {
		t.Errorf("recover and redispatch must code the cause as the claim does")
	}
	if err := RefineClaimStop(cause, base, task, policy, false, now); err != cause {
		t.Errorf("refinement changed an uncoded error: %v", err)
	}
}
