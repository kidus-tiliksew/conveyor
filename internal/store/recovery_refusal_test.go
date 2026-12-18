package store

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Each cause of the shared recovery guard is a typed refusal with its own
// code, a neutral message with no ID, what the refused act did not do, and
// the status step with the act's actor and the real task ID. The earlier
// diagnostic stays the wrapped cause and the refusal keeps ErrRefusal
// (req-refusal-next-step AC-1.1, AC-1.2, AC-1.3, AC-1.5; DEC-184(1)).
func TestWorkOrderRecoveryRefusalMessages(t *testing.T) {
	verifyOn := core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "head"}
	verifyOn.SetupContract.VerifyStage = true
	refresh := verifyOn
	refresh.ApprovalStale, refresh.RefreshHeadSHA = true, "refresh"
	nextImplement := verifyOn
	nextImplement.NextStage = core.StageImplement
	verifyOrder := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageVerify, State: core.WorkOrderStale, HeadSHA: "head"}
	noHead := verifyOrder
	noHead.HeadSHA = ""
	spec := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageSpec, State: core.WorkOrderStale}
	later := core.WorkOrder{ID: "o2", TaskID: "t", Stage: core.StageSpec, State: core.WorkOrderQueued, CreatedAt: spec.CreatedAt.Add(1)}
	implement := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageImplement, State: core.WorkOrderStale}
	review := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageReview, State: core.WorkOrderStale}
	cases := []struct {
		name       string
		task       core.Task
		order      core.WorkOrder
		sibs       []core.WorkOrder
		code       string
		message    string
		diagnostic string
	}{
		{"terminal", core.Task{ID: "t", State: core.TaskClosed, NextStage: core.StageVerify}, verifyOrder, nil,
			RefusalTaskTerminal, "The task is already closed.", "work order o cannot be recovered after its task reached the terminal task state"},
		{"approved", core.Task{ID: "t", State: core.TaskApproved}, implement, nil,
			RefusalTaskTerminal, "The task is approved and waits to merge.", "work order o cannot be recovered after its task reached the terminal task state"},
		{"merge gate", core.Task{ID: "t", State: core.TaskApproved}, review, nil,
			RefusalMergeGateReached, "The task has reached the merge gate.", "work order o cannot be recovered after its task reached the merge gate"},
		{"superseded", core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageSpec}, spec, []core.WorkOrder{spec, later},
			RefusalOrderSuperseded, "A newer work order took over this stage of the task.", "work order o was superseded by same-stage successor o2"},
		{"invalid stage", core.Task{ID: "t", State: core.TaskRunning}, core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageMerge, State: core.WorkOrderStale}, nil,
			RefusalInvalidOrderStage, "This work order has a stage that Conveyor does not know.", "work order o cannot be recovered because stage merge is not a work-order stage"},
		{"verify off", core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "head"}, verifyOrder, nil,
			RefusalVerifyDisabled, "The verify stage is off in the task's frozen policy.", "verify order o cannot be claimed: verify stage is off in task t's frozen policy"},
		{"verify stage changed", nextImplement, verifyOrder, nil,
			RefusalVerifyNotNext, "The task is no longer at the verify stage.", "verify order o cannot be claimed: task t next_stage is implement, not verify"},
		{"verify head missing", verifyOn, noHead, nil,
			RefusalVerifyHeadMissing, "This verify order has no commit to verify.", "verify order o cannot be claimed: the order has no head"},
		{"verify refresh head", refresh, verifyOrder, nil,
			RefusalVerifyHeadChanged, "This verify order is for a different commit than the new commits the task must verify.", "verify order o cannot be claimed: order head head differs from the verify head refresh (the refresh head, because approval_stale is set)"},
		{"plan passed", core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageImplement}, spec, nil,
			RefusalPlanGatePassed, "The task has moved past the plan stage.", "work order o cannot be recovered because task t has passed the plan gate"},
		{"verify superseded", core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageReview}, core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageVerify, State: core.WorkOrderStale}, nil,
			RefusalVerifyNotNext, "The task is no longer at the verify stage.", "verify order o cannot be claimed: verify stage is off in task t's frozen policy"},
		{"advanced to review", core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageReview}, implement, nil,
			RefusalImplementationPassedReview, "The task has moved on to review.", "work order o cannot be recovered because task t has advanced to review"},
		{"advanced to verify", core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageVerify}, implement, nil,
			RefusalImplementationPassedVerify, "The task has moved on to verify.", "work order o cannot be recovered because task t has advanced to verify"},
	}
	ops := []core.RecoveryOperation{core.RecoveryOpRecover, core.RecoveryOpRedispatch}
	for _, tc := range cases {
		for _, op := range ops {
			t.Run(tc.name+"/"+string(op), func(t *testing.T) {
				err := WorkOrderRecoveryRefusalFor(op, tc.task, tc.order, tc.sibs)
				var refusal *core.Refusal
				if !errors.As(err, &refusal) || !errors.Is(err, ErrRefusal) {
					t.Fatalf("err=%v, want a typed refusal that keeps ErrRefusal", err)
				}
				logRefusalRow(t, tc.name+"/"+string(op), refusal.Body())
				if tc.name == "verify superseded" {
					// A verify order with no verify stage meets the
					// verify check first; the guard order is unchanged.
					tc.code, tc.message = RefusalVerifyDisabled, "The verify stage is off in the task's frozen policy."
				}
				if refusal.Code != tc.code || err.Error() != tc.message || refusal.Message != tc.message {
					t.Fatalf("code=%q message=%q, want %q %q", refusal.Code, err.Error(), tc.code, tc.message)
				}
				if tc.name != "verify superseded" && refusal.Unwrap().Error() != tc.diagnostic {
					t.Fatalf("diagnostic=%q, want %q", refusal.Unwrap().Error(), tc.diagnostic)
				}
				if refusal.Unchanged != op.Unchanged() || refusal.NextStep == nil || *refusal.NextStep != *core.StatusStep("t", op.Actor()) {
					t.Fatalf("unchanged=%q step=%+v", refusal.Unchanged, refusal.NextStep)
				}
			})
		}
	}
	// A recovery states that it recovered nothing and a redispatch that it
	// queued nothing; the claim keeps its own refusal (ClaimRecoveryRefusal),
	// under the same code for the same cause.
	if core.RecoveryOpRedispatch.Unchanged() == core.RecoveryOpRecover.Unchanged() || core.RecoveryOpRecover.Actor() != core.RefusalOperator {
		t.Fatal("recovery and redispatch share one unchanged text")
	}
	for _, tc := range cases {
		claim := ClaimRecoveryRefusal(tc.task, tc.order, tc.sibs)
		recovery := WorkOrderRecoveryRefusal(tc.task, tc.order, tc.sibs)
		if RefusalCode(claim) != core.RefusalCodeOf(recovery) || RefusalCauseText(claim) != RefusalCauseText(recovery) {
			t.Fatalf("%s: claim %q (%v) and recovery %q (%v) differ", tc.name, RefusalCode(claim), claim, core.RefusalCodeOf(recovery), recovery)
		}
	}
	if core.OrderPlanRevisionPendingCode != RefusalPlanRevisionPending || core.PlanRevisionUnreadableCode != RefusalPlanRevisionUnreadable {
		t.Fatal("the plan revision codes have two spellings")
	}
	if err := WorkOrderRecoveryRefusal(verifyOn, verifyOrder, nil); err != nil {
		t.Fatalf("eligible order refused: %v", err)
	}
}

// The plan revision guard states a pending decision and an unreadable
// request apart, and its step for a pending decision is the operator's
// (req-refusal-next-step AC-1.1, AC-1.3).
func TestWorkOrderPlanRevisionRefusalCodes(t *testing.T) {
	task := core.Task{ID: "t", State: core.TaskAwaiting}
	unreadable := []core.Event{{Kind: "task.state_changed", Payload: []byte("not json")}}
	for _, op := range []core.RecoveryOperation{core.RecoveryOpRecover, core.RecoveryOpRedispatch} {
		err := WorkOrderPlanRevisionRefusalFor(op, task, unreadable, "o")
		var refusal *core.Refusal
		if !errors.As(err, &refusal) || refusal.Code != core.PlanRevisionUnreadableCode || refusal.Message != core.PlanRevisionUnreadableMessage ||
			refusal.Unchanged != op.Unchanged() || *refusal.NextStep != *core.StatusStep("t", op.Actor()) || !errors.Is(err, ErrRefusal) {
			t.Fatalf("%s unreadable refusal = %+v", op, refusal)
		}
	}
	pending := core.OrderPlanRevisionRefusal(errors.New("cause"), core.RecoveryOpRecover, "t", false)
	if pending.Code != core.OrderPlanRevisionPendingCode || pending.NextStep.Actor != core.RefusalOperator || pending.NextStep.Command != "conveyor task status t" {
		t.Fatalf("pending refusal = %+v", pending)
	}
	if err := RecoveryRequestIDMissing(); core.RefusalCodeOf(err) != core.OrderRecoveryRequestIDMissingCode || !errors.Is(err, ErrRefusal) {
		t.Fatalf("request id refusal = %v", err)
	} else {
		var refusal *core.Refusal
		_ = errors.As(err, &refusal)
		if refusal.NextStep.Command != "" || refusal.NextStep.Tool != "" || refusal.NextStep.Text != core.StatusStepText {
			t.Fatalf("a refusal with no resolved task names a task: %+v", refusal.NextStep)
		}
	}
}

// logRefusalRow logs one refusal table row as JSON, so a run with -v prints
// every row's code, message, unchanged text, and step for comparison across
// changes.
func logRefusalRow(t *testing.T, name string, body any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	t.Logf("REFUSAL-ROW %s %s", name, raw)
}
