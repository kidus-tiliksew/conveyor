package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func planActOrder(id string, stage core.Stage, state core.WorkOrderState) core.WorkOrder {
	return core.WorkOrder{ID: id, TaskID: "t", Stage: stage, State: state}
}

// TestPlanPlanStateChangeEffectsTable covers every row of
// component-plan-state invariant 4's effects table and each refusal, and
// checks plan_acts reports exactly what the change accepts
// (component-plan-state invariants 4 and 6, Verification).
func TestPlanPlanStateChangeEffectsTable(t *testing.T) {
	type want struct {
		refused   bool
		command   core.TaskCommand
		next      core.Stage
		cancelled []string
	}
	cases := []struct {
		name   string
		task   core.Task
		orders []core.WorkOrder
		to     core.PlanState
		want   want
	}{
		{"triage unfinished to needed", core.Task{State: core.TaskQueued, NextStage: core.StageTriage, PlanState: core.PlanNotRequired}, nil, core.PlanNeeded, want{}},
		{"triage unfinished to not_required", core.Task{State: core.TaskRunning, NextStage: core.StageTriage, PlanState: core.PlanAwaitingApproval}, nil, core.PlanNotRequired, want{}},
		{"parked to needed", core.Task{State: core.TaskParked, NextStage: core.StageImplement, PlanState: core.PlanNotRequired}, nil, core.PlanNeeded, want{}},
		{"plan order queued to not_required", core.Task{State: core.TaskQueued, NextStage: core.StageSpec, PlanState: core.PlanNeeded},
			[]core.WorkOrder{planActOrder("spec-1", core.StageSpec, core.WorkOrderQueued), planActOrder("spec-0", core.StageSpec, core.WorkOrderCancelled)}, core.PlanNotRequired,
			want{command: core.TaskPlanReroute, next: core.StageImplement, cancelled: []string{"spec-1"}}},
		{"plan order claimed to not_required", core.Task{State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded},
			[]core.WorkOrder{planActOrder("spec-1", core.StageSpec, core.WorkOrderClaimed)}, core.PlanNotRequired,
			want{command: core.TaskPlanReroute, next: core.StageImplement, cancelled: []string{"spec-1"}}},
		{"plan order queued to needed names the current state", core.Task{State: core.TaskQueued, NextStage: core.StageSpec, PlanState: core.PlanNeeded},
			[]core.WorkOrder{planActOrder("spec-1", core.StageSpec, core.WorkOrderQueued)}, core.PlanNeeded, want{refused: true}},
		{"plan approval gate to needed", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, RecoveryStage: core.StageImplement, PlanState: core.PlanAwaitingApproval},
			[]core.WorkOrder{planActOrder("spec-1", core.StageSpec, core.WorkOrderCompleted)}, core.PlanNeeded,
			want{command: core.TaskPlanReroute, next: core.StageSpec}},
		{"plan approval gate to not_required", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, RecoveryStage: core.StageImplement, PlanState: core.PlanAwaitingApproval},
			nil, core.PlanNotRequired, want{command: core.TaskPlanReroute, next: core.StageImplement}},
		{"implement order queued to needed", core.Task{State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanNotRequired},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderQueued)}, core.PlanNeeded,
			want{command: core.TaskPlanReroute, next: core.StageSpec, cancelled: []string{"impl-1"}}},
		{"implement order queued to not_required", core.Task{State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderQueued)}, core.PlanNotRequired, want{}},
		{"verify next to needed", core.Task{State: core.TaskQueued, NextStage: core.StageVerify, PlanState: core.PlanNotRequired}, nil, core.PlanNeeded, want{refused: true}},
		{"review next to needed", core.Task{State: core.TaskQueued, NextStage: core.StageReview, PlanState: core.PlanCompleted}, nil, core.PlanNeeded, want{refused: true}},
		{"review next to not_required", core.Task{State: core.TaskQueued, NextStage: core.StageReview, PlanState: core.PlanCompleted}, nil, core.PlanNotRequired, want{}},
		{"claimed implement order", core.Task{State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanNotRequired},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderClaimed)}, core.PlanNeeded, want{refused: true}},
		{"claimed implement order to not_required", core.Task{State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderClaimed)}, core.PlanNotRequired, want{refused: true}},
		{"submitted review verdict", core.Task{State: core.TaskRunning, NextStage: core.StageReview, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("review-1", core.StageReview, core.WorkOrderSubmitted)}, core.PlanNotRequired, want{refused: true}},
		{"terminal", core.Task{State: core.TaskClosed, PlanState: core.PlanNeeded}, nil, core.PlanNotRequired, want{refused: true}},
		{"merged", core.Task{State: core.TaskMerged, PlanState: core.PlanNeeded}, nil, core.PlanNotRequired, want{refused: true}},
		{"approved", core.Task{State: core.TaskApproved, PlanState: core.PlanCompleted}, nil, core.PlanNotRequired, want{refused: true}},
		{"other gate without next stage", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindJobFailure, PlanState: core.PlanNotRequired}, nil, core.PlanNeeded, want{refused: true}},
		{"merge gate", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, PlanState: core.PlanCompleted}, nil, core.PlanNotRequired, want{refused: true}},
		{"current state", core.Task{State: core.TaskQueued, NextStage: core.StageTriage, PlanState: core.PlanNeeded}, nil, core.PlanNeeded, want{refused: true}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			test.task.ID = "t"
			effects, err := PlanPlanStateChange(test.task, test.orders, test.to)
			if test.want.refused {
				if !errors.Is(err, ErrSetupChangeConflict) {
					t.Fatalf("err = %v, want a 409 refusal", err)
				}
			} else {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				cancelled := test.want.cancelled
				if cancelled == nil {
					cancelled = []string{}
				}
				if effects.Command != test.want.command || effects.NextStage != test.want.next || !reflect.DeepEqual(effects.CancelWorkOrderIDs, cancelled) ||
					effects.From != test.task.PlanState || effects.To != test.to || effects.Cause != core.PlanCauseOperator {
					t.Fatalf("effects = %+v, want %+v", effects, test.want)
				}
			}
			acts := PlanActsFor(test.task, test.orders)
			offered := acts.SetNeeded
			if test.to == core.PlanNotRequired {
				offered = acts.SetNotRequired
			}
			if offered != !test.want.refused {
				t.Fatalf("plan_acts = %+v, change accepted = %t", acts, !test.want.refused)
			}
		})
	}
	if _, err := PlanPlanStateChange(core.Task{ID: "t", State: core.TaskQueued, NextStage: core.StageTriage, PlanState: core.PlanNeeded}, nil, core.PlanAwaitingApproval); err == nil || errors.Is(err, ErrSetupChangeConflict) {
		t.Fatalf("awaiting_approval target err = %v, want a 400 refusal", err)
	}
}

// TestPlanAttachPlanPredicate covers the attach predicate and its effects for
// a ready and a paused plan, and checks plan_acts.attach matches it. A task
// whose implement, verify, or review work was ever claimed refuses both.
func TestPlanAttachPlanPredicate(t *testing.T) {
	released := planActOrder("impl-1", core.StageImplement, core.WorkOrderQueued)
	released.LastAttemptID = "attempt-1"
	cases := []struct {
		name      string
		task      core.Task
		orders    []core.WorkOrder
		refused   bool
		ready     core.TaskCommand
		paused    core.TaskCommand
		cancelled []string
	}{
		{"before triage", core.Task{State: core.TaskQueued, NextStage: core.StageTriage, PlanState: core.PlanNeeded}, nil, false, "", "", []string{}},
		{"parked before triage", core.Task{State: core.TaskParked, NextStage: core.StageTriage, PlanState: core.PlanNotRequired}, nil, false, "", "", []string{}},
		{"parked after triage", core.Task{State: core.TaskParked, NextStage: core.StageImplement, PlanState: core.PlanNotRequired}, nil, false, "", "", []string{}},
		{"plan order queued", core.Task{State: core.TaskQueued, NextStage: core.StageSpec, PlanState: core.PlanNeeded},
			[]core.WorkOrder{planActOrder("spec-1", core.StageSpec, core.WorkOrderQueued)}, false, core.TaskPlanReroute, core.TaskGateSpec, []string{"spec-1"}},
		{"plan order claimed", core.Task{State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded},
			[]core.WorkOrder{planActOrder("spec-1", core.StageSpec, core.WorkOrderClaimed)}, false, core.TaskPlanReroute, core.TaskGateSpec, []string{"spec-1"}},
		{"implement order queued", core.Task{State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanNotRequired},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderQueued), planActOrder("impl-0", core.StageImplement, core.WorkOrderCancelled)}, false, core.TaskPlanReroute, core.TaskGateSpec, []string{"impl-1"}},
		{"awaiting approval", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, RecoveryStage: core.StageImplement, PlanState: core.PlanAwaitingApproval}, nil, false, core.TaskPlanReroute, "", []string{}},
		{"completed", core.Task{State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderQueued)}, false, core.TaskPlanReroute, core.TaskGateSpec, []string{"impl-1"}},
		{"implement order claimed", core.Task{State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanNotRequired},
			[]core.WorkOrder{planActOrder("impl-1", core.StageImplement, core.WorkOrderClaimed)}, true, "", "", nil},
		{"implement claim released", core.Task{State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{released}, true, "", "", nil},
		{"implement order completed", core.Task{State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("impl-0", core.StageImplement, core.WorkOrderCompleted)}, true, "", "", nil},
		{"verify order submitted", core.Task{State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("verify-1", core.StageVerify, core.WorkOrderSubmitted)}, true, "", "", nil},
		{"review order claimed", core.Task{State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted},
			[]core.WorkOrder{planActOrder("review-1", core.StageReview, core.WorkOrderClaimed)}, true, "", "", nil},
		{"review next", core.Task{State: core.TaskQueued, NextStage: core.StageReview, PlanState: core.PlanNotRequired}, nil, true, "", "", nil},
		{"verify next", core.Task{State: core.TaskQueued, NextStage: core.StageVerify, PlanState: core.PlanNotRequired}, nil, true, "", "", nil},
		{"closed", core.Task{State: core.TaskClosed, NextStage: core.StageImplement, PlanState: core.PlanNotRequired}, nil, true, "", "", nil},
		{"merged", core.Task{State: core.TaskMerged, PlanState: core.PlanCompleted}, nil, true, "", "", nil},
		{"approved", core.Task{State: core.TaskApproved, PlanState: core.PlanCompleted}, nil, true, "", "", nil},
		{"job failure gate", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindJobFailure, NextStage: core.StageImplement, PlanState: core.PlanNotRequired}, nil, true, "", "", nil},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			test.task.ID = "t"
			for _, ready := range []bool{true, false} {
				effects, err := PlanAttachPlan(test.task, test.orders, ready)
				if test.refused != (err != nil) || (err != nil && !errors.Is(err, ErrSetupChangeConflict)) {
					t.Fatalf("ready %t: err = %v, refused want %t", ready, err, test.refused)
				}
				if test.refused {
					continue
				}
				command, to := test.paused, core.PlanAwaitingApproval
				if ready {
					command, to = test.ready, core.PlanCompleted
				}
				if effects.Command != command || !reflect.DeepEqual(effects.CancelWorkOrderIDs, test.cancelled) || effects.To != to ||
					effects.Cause != core.PlanCausePlanAttached || !effects.Recorded {
					t.Fatalf("ready %t: effects = %+v", ready, effects)
				}
				if command == core.TaskGateSpec && effects.RecoveryStage != core.StageImplement {
					t.Fatalf("gate.spec recovery stage = %q", effects.RecoveryStage)
				}
				if command == core.TaskPlanReroute && effects.NextStage != core.StageImplement {
					t.Fatalf("plan.reroute next stage = %q", effects.NextStage)
				}
			}
			if acts := PlanActsFor(test.task, test.orders); acts.Attach != !test.refused {
				t.Fatalf("plan_acts.attach = %t, want %t", acts.Attach, !test.refused)
			}
		})
	}
}

// TestPlanRiskMoveForAttachedPlan covers the risk effects of an attached plan:
// a paused replacement rates the new version even when the state stays, and a
// ready replacement of a waiting version ends the replaced version's order
// and asks for no rating.
func TestPlanRiskMoveForAttachedPlan(t *testing.T) {
	for _, test := range []struct {
		name     string
		from, to core.PlanState
		recorded bool
		want     PlanRiskMove
	}{
		{"paused replaces waiting", core.PlanAwaitingApproval, core.PlanAwaitingApproval, true, PlanRiskMove{Create: true, Cancel: PlanRiskReplacedReason}},
		{"paused replaces completed", core.PlanCompleted, core.PlanAwaitingApproval, true, PlanRiskMove{Create: true, Cancel: PlanRiskReplacedReason}},
		{"ready replaces waiting", core.PlanAwaitingApproval, core.PlanCompleted, true, PlanRiskMove{Cancel: PlanRiskReplacedReason}},
		{"ready replaces completed", core.PlanCompleted, core.PlanCompleted, true, PlanRiskMove{}},
		{"ready from needed", core.PlanNeeded, core.PlanCompleted, true, PlanRiskMove{}},
		{"approval of the same version", core.PlanAwaitingApproval, core.PlanCompleted, false, PlanRiskMove{}},
	} {
		if got := PlanRiskMoveFor(test.from, test.to, core.PlanCausePlanAttached, test.recorded); got != test.want {
			t.Fatalf("%s: move = %+v, want %+v", test.name, got, test.want)
		}
	}
}

// TestTaskPolicyChangePlanStateTravelsAlone covers component-task-lifecycle
// invariant 44's plan_state body rule.
func TestTaskPolicyChangePlanStateTravelsAlone(t *testing.T) {
	needed, awaiting, on := core.PlanNeeded, core.PlanAwaitingApproval, true
	if err := (TaskPolicyChange{PlanState: &needed}).Validate(); err != nil {
		t.Fatalf("plan_state alone: %v", err)
	}
	for name, change := range map[string]TaskPolicyChange{
		"awaiting_approval":    {PlanState: &awaiting},
		"with verify_stage":    {PlanState: &needed, VerifyStage: &on},
		"with distinct models": {PlanState: &needed, ReviewDistinctModels: &on},
		"with verify timeout":  {PlanState: &needed, StageTimeouts: map[string]string{"verify": "1h"}},
		"with empty timeouts":  {PlanState: &needed, StageTimeouts: map[string]string{}},
	} {
		if err := change.Validate(); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestResolveTriageProceedReplacesTheStaleStep checks that a triage proceed
// command takes the step of the plan state the backend read, and that every
// other command passes unchanged (component-plan-state invariant 5).
func TestResolveTriageProceedReplacesTheStaleStep(t *testing.T) {
	stale := taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageImplement, TriageProceed: true}
	got, err := ResolveTriageProceed(stale, core.PlanAwaitingApproval)
	if err != nil || got.Kind != core.TaskGateSpec || got.NextStage != "" || got.RecoveryStage != core.StageImplement || !got.ProjectStages {
		t.Fatalf("awaiting_approval: %+v err=%v", got, err)
	}
	if got, err = ResolveTriageProceed(stale, core.PlanNeeded); err != nil || got.Kind != core.TaskStageAdvance || got.NextStage != core.StageSpec {
		t.Fatalf("needed: %+v err=%v", got, err)
	}
	if _, err = ResolveTriageProceed(stale, ""); err == nil {
		t.Fatal("an empty plan state selected a proceed step")
	}
	other := taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview}
	if got, err = ResolveTriageProceed(other, core.PlanNeeded); err != nil || !reflect.DeepEqual(got, other) {
		t.Fatalf("a non-proceed command changed: %+v err=%v", got, err)
	}
}

// TestPlanActsCountAnUnpersistedClaimExpiry keeps plan_acts from offering an
// act on a read projection whose implement claim expired before the order
// clock persisted it: the acts still see the stored claim and refuse.
func TestPlanActsCountAnUnpersistedClaimExpiry(t *testing.T) {
	projected := planActOrder("impl-1", core.StageImplement, core.WorkOrderQueued)
	projected.ClaimExpiryUnpersisted = true
	task := core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanNotRequired}
	if acts := PlanActsFor(task, []core.WorkOrder{projected}); acts.SetNeeded || acts.Attach {
		t.Fatalf("plan_acts = %+v, want no act while the implement claim is unpersisted", acts)
	}
}

// TestPrepareTaskCommandGuardsPlanReroute refuses plan.reroute from
// awaiting_human at any gate other than plan_approval, inside every backend
// (component-task-lifecycle invariant 2).
func TestPrepareTaskCommandGuardsPlanReroute(t *testing.T) {
	reroute := taskops.Command{Kind: core.TaskPlanReroute, NextStage: core.StageSpec, ProjectStages: true}
	if _, err := PrepareTaskCommand(reroute, core.TaskAwaiting, core.GateKindJobFailure, core.PlanNeeded); err == nil {
		t.Fatal("plan.reroute accepted at the job_failure gate")
	}
	if got, err := PrepareTaskCommand(reroute, core.TaskAwaiting, core.GateKindPlanApproval, core.PlanNeeded); err != nil || !reflect.DeepEqual(got, reroute) {
		t.Fatalf("plan_approval gate: %+v err=%v", got, err)
	}
	if _, err := PrepareTaskCommand(reroute, core.TaskQueued, "", core.PlanNeeded); err != nil {
		t.Fatalf("queued: %v", err)
	}
}

// TestAttachedPlanSeatCountIsAFloor covers the seat count a plan attached as
// ready carries: review uses the largest of the task's minimum, the count,
// and the agent reviews the risk tier requires, so the count never lowers the
// tier's reviews and can raise them.
func TestAttachedPlanSeatCountIsAFloor(t *testing.T) {
	seats := func(n int) *int { return &n }
	for _, test := range []struct {
		name    string
		minimum int
		planned *int
		risk    int
		want    int
	}{
		{"no count", 1, nil, 0, 1},
		{"a count above the minimum", 1, seats(3), 0, 3},
		{"a count below the minimum", 2, seats(1), 0, 2},
		{"a tier above the count", 1, seats(2), 3, 3},
		{"a count above the tier", 1, seats(4), 2, 4},
		{"a count above every other minimum", 2, seats(5), 3, 5},
	} {
		if got := ReviewSeatFloor(test.minimum, test.planned, test.risk); got != test.want {
			t.Fatalf("%s: floor = %d, want %d", test.name, got, test.want)
		}
	}
	spec := AttachedPlanSpecVersion(AttachPlanRequest{TaskID: "t", Plan: "p", ReviewSeats: seats(3)}, 2, time.Now())
	if spec.ReviewSeats == nil || *spec.ReviewSeats != 3 || !spec.Approved || spec.ApprovedAt.IsZero() {
		t.Fatalf("ready version = %+v", spec)
	}
	paused := AttachedPlanSpecVersion(AttachPlanRequest{TaskID: "t", Plan: "p", Pause: true}, 2, time.Now())
	if paused.ReviewSeats != nil || paused.Approved || !paused.ApprovedAt.IsZero() {
		t.Fatalf("paused version = %+v", paused)
	}
	for _, count := range []int{0, -1} {
		if _, err := PrepareAttachPlanRequest(AttachPlanRequest{TaskID: "t", RequestID: "r", Reason: "x", Plan: "p", ReviewSeats: seats(count)}); err == nil {
			t.Fatalf("seat count %d accepted", count)
		}
	}
}
