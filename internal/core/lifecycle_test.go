package core

import (
	"errors"
	"strings"
	"testing"
)

func TestTaskLifecycleT1ThroughT22(t *testing.T) {
	tests := []struct {
		name    string
		from    TaskState
		command TaskCommand
		to      TaskState
	}{
		{"T1", TaskClaiming, TaskIntakeFinalize, TaskQueued},
		{"T2", TaskQueued, TaskDispatchStart, TaskRunning},
		{"T3", TaskQueued, TaskOrderClaim, TaskRunning},
		{"T4", TaskRunning, TaskStageAdvance, TaskQueued},
		{"T5", TaskRunning, TaskStageBounce, TaskQueued},
		{"T6", TaskRunning, TaskStageBounceLimit, TaskAwaiting},
		{"T7", TaskRunning, TaskJobFail, TaskAwaiting},
		{"T9", TaskRunning, TaskTriagePark, TaskParked},
		{"T10", TaskRunning, TaskGateSpec, TaskAwaiting},
		{"T10a", TaskRunning, TaskGatePlanRevision, TaskAwaiting},
		{"T11", TaskRunning, TaskGateMerge, TaskAwaiting},
		{"T11a", TaskRunning, TaskGateFindingDispute, TaskAwaiting},
		{"T12", TaskQueued, TaskDispatchFailRetry, TaskQueued},
		{"T13", TaskQueued, TaskDispatchFailFinal, TaskParked},
		{"T13 rescuer discard", TaskRunning, TaskDispatchFailFinal, TaskParked},
		{"T14", TaskAwaiting, TaskInterventionReject, TaskClosed},
		{"T15", TaskAwaiting, TaskInterventionApproveSpec, TaskQueued},
		{"T16", TaskAwaiting, TaskInterventionApproveReview, TaskApproved},
		{"T16 review accept (DEC-64(8))", TaskRunning, TaskReviewAccept, TaskApproved},
		{"T17", TaskAwaiting, TaskInterventionRedirect, TaskQueued},
		{"T18", TaskApproved, TaskMergeConfirm, TaskMerged},
		{"T18 gate recover", TaskAwaiting, TaskMergeRecover, TaskMerged},
		{"T18 gate merge (DEC-64)", TaskAwaiting, TaskInterventionMerge, TaskMerged},
		{"T19", TaskApproved, TaskRefreshReview, TaskQueued},
		{"T19 gate refresh (AC-4.7)", TaskAwaiting, TaskRefreshReview, TaskQueued},
		{"T20", TaskApproved, TaskConflictDispatch, TaskQueued},
		{"kit change rejection", TaskApproved, TaskInterventionRejectKitChange, TaskQueued},
		{"kit change rejection at the limit", TaskApproved, TaskStageBounceLimit, TaskAwaiting},
		{"T21", TaskParked, TaskRecover, TaskQueued},
		{"T23 plan.reroute queued", TaskQueued, TaskPlanReroute, TaskQueued},
		{"T23 plan.reroute running", TaskRunning, TaskPlanReroute, TaskQueued},
		{"T23 plan.reroute awaiting", TaskAwaiting, TaskPlanReroute, TaskQueued},
		{"T10 queued", TaskQueued, TaskGateSpec, TaskAwaiting},
	}
	for _, from := range []TaskState{TaskClaiming, TaskApproved, TaskParked, TaskMerged, TaskClosed} {
		if _, err := TransitionTask(from, TaskPlanReroute); err == nil {
			t.Fatalf("plan.reroute accepted from %q", from)
		}
	}
	for _, from := range []TaskState{TaskClaiming, TaskAwaiting, TaskApproved, TaskParked, TaskMerged, TaskClosed} {
		if _, err := TransitionTask(from, TaskGateSpec); err == nil {
			t.Fatalf("gate.spec accepted from %q", from)
		}
	}
	if _, err := TransitionTask(TaskQueued, TaskGatePlanRevision); err == nil {
		t.Fatal("gate.plan_revision accepted outside running")
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := TransitionTask(test.from, test.command)
			if err != nil || got != test.to {
				t.Fatalf("transition = %q, %v; want %q", got, err, test.to)
			}
		})
	}
	for _, from := range []TaskState{TaskClaiming, TaskQueued, TaskRunning, TaskAwaiting, TaskApproved, TaskParked} {
		if got, err := TransitionTask(from, TaskCancel); err != nil || got != TaskClosed {
			t.Fatalf("T22 from %q = %q, %v", from, got, err)
		}
	}
	if _, err := TransitionTask(TaskAwaiting, TaskMergeConfirm); err == nil {
		t.Fatal("awaiting_human accepted merge.confirm")
	}
	if got := GateKindFor(TaskMerged, TaskMergeRecover); got != "" {
		t.Fatalf("merged merge.recover gate_kind=%q", got)
	}
	for _, from := range []TaskState{TaskClaiming, TaskQueued, TaskRunning, TaskApproved, TaskParked, TaskMerged, TaskClosed} {
		if _, err := TransitionTask(from, TaskInterventionMerge); err == nil {
			t.Fatalf("intervention.merge accepted from %q", from)
		}
	}
	for _, from := range []TaskState{TaskClaiming, TaskQueued, TaskRunning, TaskAwaiting, TaskParked, TaskMerged, TaskClosed} {
		if _, err := TransitionTask(from, TaskInterventionRejectKitChange); err == nil {
			t.Fatalf("intervention.reject_kit_change accepted from %q", from)
		}
	}
	if _, err := TransitionTask(TaskApproved, TaskInterventionRedirect); err == nil {
		t.Fatal("an approved task accepted the ordinary redirect")
	}
	if got := GateKindFor(TaskMerged, TaskInterventionMerge); got != "" {
		t.Fatalf("merged intervention.merge gate_kind=%q", got)
	}
	// DEC-64(8): review.accept leaves running only.
	for _, from := range []TaskState{TaskClaiming, TaskQueued, TaskAwaiting, TaskApproved, TaskParked, TaskMerged, TaskClosed} {
		if _, err := TransitionTask(from, TaskReviewAccept); err == nil {
			t.Fatalf("review.accept accepted from %q", from)
		}
	}
	if got := GateKindFor(TaskApproved, TaskReviewAccept); got != "" {
		t.Fatalf("review.accept gate_kind=%q", got)
	}
	if _, err := TransitionTask(TaskRunning, TaskCommand("triage.route_human")); err == nil {
		t.Fatal("retired triage.route_human command remains in the current lifecycle")
	}
}

func TestTransitionConflictDispatchSelectsInitialAndRecoveryEdges(t *testing.T) {
	tests := []struct {
		from    TaskState
		command TaskCommand
	}{
		{from: TaskApproved, command: TaskConflictDispatch},
		{from: TaskQueued, command: TaskRecoverRefresh},
		{from: TaskRunning, command: TaskRecoverRefresh},
	}
	for _, test := range tests {
		to, command, err := TransitionConflictDispatch(test.from)
		if err != nil || to != TaskQueued || command != test.command {
			t.Fatalf("from %s: to=%s command=%s err=%v", test.from, to, command, err)
		}
	}
	if _, _, err := TransitionConflictDispatch(TaskAwaiting); err == nil {
		t.Fatal("awaiting task accepted conflict dispatch recovery")
	}
}

func TestWorkOrderLifecycleW1ThroughW15(t *testing.T) {
	tests := []struct {
		name    string
		from    WorkOrderState
		command WorkOrderCommand
		to      WorkOrderState
	}{
		{"W1", "", WorkOrderCmdCreate, WorkOrderQueued},
		{"W2", WorkOrderQueued, WorkOrderCmdClaim, WorkOrderClaimed},
		{"W3", WorkOrderClaimed, WorkOrderCmdRenew, WorkOrderClaimed},
		{"W4", WorkOrderClaimed, WorkOrderCmdRelease, WorkOrderQueued},
		{"W4a", WorkOrderClaimed, WorkOrderCmdRequestPlanRevision, WorkOrderQueued},
		{"W5", WorkOrderClaimed, WorkOrderCmdExpire, WorkOrderQueued},
		{"W6", WorkOrderClaimed, WorkOrderCmdSubmitForReview, WorkOrderSubmitted},
		{"W7", WorkOrderClaimed, WorkOrderCmdSubmitSpec, WorkOrderCompleted},
		{"W8", WorkOrderClaimed, WorkOrderCmdSubmitReviewVerdict, WorkOrderCompleted},
		{"W9", WorkOrderSubmitted, WorkOrderCmdReviewTerminal, WorkOrderCompleted},
		{"W10", WorkOrderSubmitted, WorkOrderCmdReviewRevise, WorkOrderClaimed},
	}
	for _, from := range []WorkOrderState{WorkOrderQueued, WorkOrderClaimed} {
		tests = append(tests, struct {
			name    string
			from    WorkOrderState
			command WorkOrderCommand
			to      WorkOrderState
		}{"W11", from, WorkOrderCmdTimeout, WorkOrderTimedOut})
	}
	for _, from := range []WorkOrderState{WorkOrderQueued, WorkOrderClaimed, WorkOrderSubmitted} {
		tests = append(tests, struct {
			name    string
			from    WorkOrderState
			command WorkOrderCommand
			to      WorkOrderState
		}{"W12", from, WorkOrderCmdMarkStale, WorkOrderStale})
	}
	for _, from := range []WorkOrderState{WorkOrderTimedOut, WorkOrderStale} {
		tests = append(tests, struct {
			name    string
			from    WorkOrderState
			command WorkOrderCommand
			to      WorkOrderState
		}{"W13", from, WorkOrderCmdRecover, WorkOrderQueued})
	}
	tests = append(tests, struct {
		name    string
		from    WorkOrderState
		command WorkOrderCommand
		to      WorkOrderState
	}{"W14", WorkOrderStale, WorkOrderCmdRedispatch, WorkOrderQueued})
	for _, from := range []WorkOrderState{WorkOrderQueued, WorkOrderStale} {
		tests = append(tests, struct {
			name    string
			from    WorkOrderState
			command WorkOrderCommand
			to      WorkOrderState
		}{"W16", from, WorkOrderCmdPreempt, WorkOrderCancelled})
	}
	for _, from := range []WorkOrderState{WorkOrderQueued, WorkOrderClaimed, WorkOrderSubmitted, WorkOrderStale, WorkOrderTimedOut} {
		tests = append(tests, struct {
			name    string
			from    WorkOrderState
			command WorkOrderCommand
			to      WorkOrderState
		}{"W15", from, WorkOrderCmdCancel, WorkOrderCancelled})
	}
	for _, test := range tests {
		t.Run(test.name+"/"+string(test.from), func(t *testing.T) {
			got, err := TransitionWorkOrder(test.from, test.command)
			if err != nil || got != test.to {
				t.Fatalf("transition = %q, %v; want %q", got, err, test.to)
			}
		})
	}
}

func TestWorkOrderLifecycleRejectsRedispatchOutsideW14(t *testing.T) {
	for _, from := range []WorkOrderState{WorkOrderQueued, WorkOrderClaimed, WorkOrderSubmitted, WorkOrderTimedOut} {
		t.Run(string(from), func(t *testing.T) {
			if _, err := TransitionWorkOrder(from, WorkOrderCmdRedispatch); err == nil {
				t.Fatalf("order.redispatch unexpectedly allowed from %q", from)
			}
		})
	}
}

func TestInvalidTransitionCarriesAllowedAlternatives(t *testing.T) {
	_, err := TransitionTask(TaskMerged, TaskCancel)
	var invalid *ErrInvalidTransition
	if !errors.As(err, &invalid) {
		t.Fatalf("error = %T %v", err, err)
	}
	if invalid.Space != TaskLifecycle || invalid.From != string(TaskMerged) || invalid.Command != string(TaskCancel) || len(invalid.Allowed) != 0 {
		t.Fatalf("invalid transition = %#v", invalid)
	}
	_, err = TransitionWorkOrder(WorkOrderSubmitted, WorkOrderCmdClaim)
	if !errors.As(err, &invalid) || len(invalid.Allowed) == 0 {
		t.Fatalf("allowed alternatives missing: %#v", invalid)
	}
}

func TestLifecycleStateDiagramIsGeneratedFromCanonicalTables(t *testing.T) {
	diagram := LifecycleStateDiagram()
	if strings.Contains(diagram, "triage.route_human") {
		t.Fatalf("diagram contains retired triage route:\n%s", diagram)
	}
	for _, edge := range []string{
		"task_claiming --> task_queued: intake.finalize",
		"task_approved --> task_merged: merge.confirm",
		"task_running --> task_approved: review.accept",
		"order_claimed --> order_queued: claim.expire",
		"order_queued --> order_timed_out: order.timeout",
		"task_queued --> task_queued: plan.reroute",
		"task_running --> task_queued: plan.reroute",
		"task_awaiting_human --> task_queued: plan.reroute",
		"task_awaiting_human --> task_queued: refresh.review",
		"task_queued --> task_awaiting_human: gate.spec",
		"task_running --> task_awaiting_human: gate.spec",
	} {
		if !strings.Contains(diagram, edge) {
			t.Fatalf("diagram missing %q:\n%s", edge, diagram)
		}
	}
}

func TestGateKindForMatchesAwaitingEdges(t *testing.T) {
	want := map[TaskCommand]GateKind{
		TaskGateSpec:           GateKindPlanApproval,
		TaskGatePlanRevision:   GateKindPlanRevision,
		TaskGateMerge:          GateKindMergeApproval,
		TaskGateFindingDispute: GateKindFindingDispute,
		TaskStageBounceLimit:   GateKindReviewBounceLimit,
		TaskJobFail:            GateKindJobFailure,
	}
	seenAwaiting := map[TaskCommand]bool{}
	for from, edges := range taskLifecycleTable {
		for command, to := range edges {
			got := GateKindFor(TaskState(to), TaskCommand(command))
			if TaskState(to) == TaskAwaiting {
				seenAwaiting[TaskCommand(command)] = true
				if got == "" || got != want[TaskCommand(command)] {
					t.Fatalf("%s + %s -> %s gate_kind=%q, want %q", from, command, to, got, want[TaskCommand(command)])
				}
				continue
			}
			if got != "" {
				t.Fatalf("%s + %s -> %s gate_kind=%q, want empty", from, command, to, got)
			}
		}
	}
	if len(seenAwaiting) != len(want) {
		t.Fatalf("awaiting commands=%v, want %v", seenAwaiting, want)
	}
	if got := GateKindFor(TaskAwaiting, TaskCancel); got != "" {
		t.Fatalf("unmapped awaiting command gate_kind=%q", got)
	}
	if got := GateKindFor(TaskRunning, TaskGateSpec); got != "" {
		t.Fatalf("non-awaiting target kept gate_kind=%q", got)
	}
	// gate.spec records plan_approval from either source state, and
	// plan.reroute clears the gate (component-next-action invariant 4).
	for _, from := range []TaskState{TaskQueued, TaskRunning} {
		to, err := TransitionTask(from, TaskGateSpec)
		if err != nil || GateKindFor(to, TaskGateSpec) != GateKindPlanApproval {
			t.Fatalf("gate.spec from %s: to=%s err=%v kind=%q", from, to, err, GateKindFor(to, TaskGateSpec))
		}
	}
	if got := GateKindFor(TaskQueued, TaskPlanReroute); got != "" {
		t.Fatalf("plan.reroute gate_kind=%q, want empty", got)
	}
}

// TestPlanRerouteLeavesAwaitingOnlyAtThePlanApprovalGate covers
// component-task-lifecycle invariant 2's precondition on plan.reroute.
func TestPlanRerouteLeavesAwaitingOnlyAtThePlanApprovalGate(t *testing.T) {
	if to, err := TransitionPlanReroute(TaskAwaiting, GateKindPlanApproval); err != nil || to != TaskQueued {
		t.Fatalf("plan_approval gate: to=%s err=%v", to, err)
	}
	for _, kind := range []GateKind{"", GateKindPlanRevision, GateKindMergeApproval, GateKindReviewBounceLimit, GateKindFindingDispute, GateKindJobFailure} {
		var invalid *ErrInvalidTransition
		if _, err := TransitionPlanReroute(TaskAwaiting, kind); !errors.As(err, &invalid) || invalid.Command != string(TaskPlanReroute) {
			t.Fatalf("gate %q: err=%v", kind, err)
		}
	}
	for _, from := range []TaskState{TaskQueued, TaskRunning} {
		if to, err := TransitionPlanReroute(from, ""); err != nil || to != TaskQueued {
			t.Fatalf("from %s: to=%s err=%v", from, to, err)
		}
	}
	if _, err := TransitionPlanReroute(TaskParked, ""); err == nil {
		t.Fatal("plan.reroute accepted from parked")
	}
}

// TestInvalidTransitionOmitsAnEmptyAllowedClause keeps a terminal state's refusal
// from printing "(allowed: )", and keeps the clause when a command is allowed.
func TestInvalidTransitionOmitsAnEmptyAllowedClause(t *testing.T) {
	terminal := &ErrInvalidTransition{Space: TaskLifecycle, From: string(TaskMerged), Command: "stage.advance"}
	if text := terminal.Error(); strings.Contains(text, "allowed") || !strings.Contains(text, `with command "stage.advance"`) {
		t.Fatalf("terminal text = %q", text)
	}
	allowed := &ErrInvalidTransition{Space: TaskLifecycle, From: "queued", Command: "x", Allowed: []TransitionAlternative{{Command: "a", To: "b"}, {Command: "c", To: "d"}}}
	if text := allowed.Error(); !strings.Contains(text, "(allowed: a->b, c->d)") {
		t.Fatalf("allowed text = %q", text)
	}
}

// TestGateRefreshLeavesAwaitingOnlyAtTheMergeApprovalGate covers the
// refresh.review edge out of awaiting_human: it applies only at the
// merge_approval gate, and the gate has no conflict edge
// (req-review-gates-evidence AC-4.7; DEC-185(3); DEC-64(4)).
func TestGateRefreshLeavesAwaitingOnlyAtTheMergeApprovalGate(t *testing.T) {
	if to, err := TransitionGateRefresh(TaskAwaiting, GateKindMergeApproval); err != nil || to != TaskQueued {
		t.Fatalf("merge_approval gate: to=%s err=%v", to, err)
	}
	if got := GateKindFor(TaskQueued, TaskRefreshReview); got != "" {
		t.Fatalf("refresh.review gate_kind=%q, want empty", got)
	}
	for _, kind := range []GateKind{"", GateKindPlanApproval, GateKindPlanRevision, GateKindReviewBounceLimit, GateKindFindingDispute, GateKindJobFailure} {
		var invalid *ErrInvalidTransition
		if _, err := TransitionGateRefresh(TaskAwaiting, kind); !errors.As(err, &invalid) || invalid.Command != string(TaskRefreshReview) {
			t.Fatalf("gate %q: err=%v", kind, err)
		}
	}
	if to, err := TransitionGateRefresh(TaskApproved, ""); err != nil || to != TaskQueued {
		t.Fatalf("approved: to=%s err=%v", to, err)
	}
	for _, from := range []TaskState{TaskClaiming, TaskQueued, TaskRunning, TaskParked, TaskMerged, TaskClosed} {
		if _, err := TransitionGateRefresh(from, ""); err == nil {
			t.Fatalf("refresh.review accepted from %s", from)
		}
	}
	if _, err := TransitionTask(TaskAwaiting, TaskConflictDispatch); err == nil {
		t.Fatal("awaiting_human accepted conflict.dispatch")
	}
}
