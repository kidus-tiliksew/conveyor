package nextaction

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

var recoveryStopNow = time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)

// stoppedOrder is a queued order whose retries stopped for reason.
func stoppedOrder(stage core.Stage, reason string) core.WorkOrder {
	id := "t-" + string(stage) + "-1"
	return core.WorkOrder{ID: id, JobID: id, TaskID: "t", Stage: stage, State: core.WorkOrderQueued, RetrySuppressed: true, RetrySuppressionReason: reason}
}

func stoppedInput(order core.WorkOrder, recovery AutomaticRecovery) Input {
	task := core.Task{ID: "t", State: core.TaskQueued, NextStage: order.Stage}
	if order.Stage == core.StageRisk {
		task.State, task.NextStage = core.TaskRunning, core.StageImplement
	}
	if order.Stage == core.StageVerify {
		task.ReviewedHeadSHA, order.HeadSHA = "head", "head"
		task.SetupContract.VerifyStage = true
	}
	return Input{Task: task, Orders: []core.WorkOrder{order}, Recovery: map[string]AutomaticRecovery{order.ID: recovery}, Capabilities: allCaps(), Now: recoveryStopNow}
}

// The two recovery stops state the count and the last failure, offer the acts
// that their routes accept, and promise no recovery
// (req-bounded-automatic-recovery REQ-2, REQ-5; req-operator-next-action
// REQ-1; DEC-207).
func TestRecoveryStops(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		for _, tc := range []struct {
			count int
			want  string
		}{
			{0, "Automatic recovery stopped after 0 recoveries. Last failure: the build failed."},
			{1, "Automatic recovery stopped after 1 recovery. Last failure: the build failed."},
			{2, "Automatic recovery stopped after 2 recoveries. Last failure: the build failed."},
		} {
			order := stoppedOrder(core.StageImplement, core.AutomaticRecoveryExhaustedReason)
			// The attempt retry count and the scheduled attempt number are other
			// numbers, so a statement that reads either one fails here.
			order.LastFailureMessage, order.AutomaticRetryCount = "the build failed", 7
			got := Project(stoppedInput(order, AutomaticRecovery{Exhausted: true, Count: tc.count, Attempt: 9}))
			if got.Label != "Recovery exhausted" || got.Summary != tc.want {
				t.Fatalf("count %d: %q %q, want %q", tc.count, got.Label, got.Summary, tc.want)
			}
			if got.Details.RecoveryCount == nil || *got.Details.RecoveryCount != tc.count {
				t.Fatalf("count %d: details.recovery_count = %v", tc.count, got.Details.RecoveryCount)
			}
		}
	})

	t.Run("text", func(t *testing.T) {
		for _, tc := range []struct {
			name, message, detail, failure, ending string
		}{
			{"message", "the harness exited", "exit status 1", "the harness exited", "the harness exited."},
			{"detail only", "", "exit status 1\n", "exit status 1", "exit status 1."},
			{"plain release reason", "Model at capacity. I stopped.", "", "Model at capacity. I stopped.", "Model at capacity. I stopped."},
			{"question mark", "Is the port taken?", "", "Is the port taken?", "Is the port taken?"},
			{"none", " \n", "\t", "", ""},
		} {
			for _, stop := range []struct {
				reason, label, with, without string
			}{
				{core.AutomaticRecoveryExhaustedReason, "Recovery exhausted", "Automatic recovery stopped after 2 recoveries. Last failure: ", "Automatic recovery stopped after 2 recoveries."},
				{core.IdenticalFailureSuppressionReason, "Repeated failure", "The same failure happened again: ", "The same failure happened again."},
			} {
				order := stoppedOrder(core.StageImplement, stop.reason)
				order.LastFailureMessage, order.LastFailureDetail = tc.message, tc.detail
				got := Project(stoppedInput(order, AutomaticRecovery{Exhausted: stop.reason == core.AutomaticRecoveryExhaustedReason, Count: 2}))
				want := stop.with + tc.ending
				if tc.failure == "" {
					want = stop.without
				}
				if got.Label != stop.label || got.Summary != want {
					t.Fatalf("%s: %q %q, want %q %q", tc.name, got.Label, got.Summary, stop.label, want)
				}
				if got.Details.LastFailure == nil || *got.Details.LastFailure != tc.failure || got.Details.RecoveryCount == nil || *got.Details.RecoveryCount != 2 {
					t.Fatalf("%s %s: details = %v / %v, want 2 and %q", stop.label, tc.name, got.Details.RecoveryCount, got.Details.LastFailure, tc.failure)
				}
			}
		}
	})

	t.Run("summary", func(t *testing.T) {
		order := stoppedOrder(core.StageImplement, core.IdenticalFailureSuppressionReason)
		order.LastFailureMessage = "the build failed"
		got := Project(stoppedInput(order, AutomaticRecovery{}))
		if got.Summary != "The same failure happened again: the build failed." || got.IfIgnored != "The order stays stopped." {
			t.Fatalf("summary %q ignored %q", got.Summary, got.IfIgnored)
		}
		for _, promise := range []string{"Conveyor waits", "recovers", "will retry", "automatic"} {
			if strings.Contains(strings.ToLower(got.Summary+" "+got.IfIgnored), strings.ToLower(promise)) {
				t.Fatalf("the stop promises %q: %q %q", promise, got.Summary, got.IfIgnored)
			}
		}
		// The generic stop still says it, so the check above reads real text.
		generic := Project(stoppedInput(stoppedOrder(core.StageImplement, ""), AutomaticRecovery{}))
		if !strings.Contains(generic.Summary, "Conveyor waits before it recovers") {
			t.Fatalf("generic summary %q", generic.Summary)
		}
	})

	t.Run("precedence", testRecoveryStopPrecedence)
	t.Run("matrix", testRecoveryStopMatrix)
}

func testRecoveryStopPrecedence(t *testing.T) {
	future := recoveryStopNow.Add(time.Minute)
	identical := func(change func(*Input, *core.WorkOrder)) Input {
		order := stoppedOrder(core.StageImplement, core.IdenticalFailureSuppressionReason)
		in := stoppedInput(order, AutomaticRecovery{Count: 2})
		change(&in, &in.Orders[0])
		return in
	}
	for _, tc := range []struct {
		name  string
		in    Input
		kind  string
		stall string
	}{
		{"identical alone", identical(func(*Input, *core.WorkOrder) {}), KindStalled, StallIdenticalFailure},
		{"exhaustion wins when both are set", identical(func(in *Input, o *core.WorkOrder) {
			in.Recovery[o.ID] = AutomaticRecovery{Exhausted: true, Count: 2}
		}), KindStalled, StallAutomaticRecoveryExhausted},
		{"a timed-out order that failed identically", identical(func(_ *Input, o *core.WorkOrder) { o.State = core.WorkOrderTimedOut }), KindStalled, StallIdenticalFailure},
		{"an order that failing claims also hold", identical(func(in *Input, o *core.WorkOrder) {
			in.ClaimFailures = map[string]core.WorkOrderClaimFailure{o.ID: {WorkOrderID: o.ID, ConsecutiveFailures: ClaimFailureStallThreshold}}
		}), KindStalled, StallIdenticalFailure},
		{"a reason left on an order that is not suppressed", identical(func(_ *Input, o *core.WorkOrder) { o.RetrySuppressed, o.Claimable = false, true }), KindQueued, ""},
		{"another suppression reason", identical(func(_ *Input, o *core.WorkOrder) { o.RetrySuppressionReason = core.AttemptRetriesExhaustedReason }), KindStalled, StallRetrySuppressed},
		{"no suppression reason", identical(func(_ *Input, o *core.WorkOrder) { o.RetrySuppressionReason = "" }), KindStalled, StallRetrySuppressed},
		{"a recovery still ahead", identical(func(in *Input, o *core.WorkOrder) { in.Recovery[o.ID] = AutomaticRecovery{NextAt: &future, Attempt: 1} }), KindRetrying, ""},
		{"an agent question", identical(func(in *Input, o *core.WorkOrder) {
			o.LastAttemptOutcome = core.WorkOrderOutcomeReleased
			in.Markers = Markers{CheckpointDecision: true, Checkpoint: "Which port?"}
		}), KindAgentQuestion, ""},
		{"a dependency that cannot merge", identical(func(_ *Input, o *core.WorkOrder) { o.UnsatisfiableTaskIDs = []string{"dead"} }), KindDependencyUnsatisfiable, ""},
		{"an exhausted dispatch", identical(func(in *Input, _ *core.WorkOrder) {
			in.Task.State, in.Markers = core.TaskParked, Markers{ParkCommand: "dispatch.fail_final"}
		}), KindDispatchExhausted, ""},
		{"a gate", identical(func(in *Input, _ *core.WorkOrder) {
			in.Task.State, in.Task.GateKind = core.TaskAwaiting, core.GateKindMergeApproval
		}), KindMergeApproval, ""},
	} {
		got := Project(tc.in)
		if got.Kind != tc.kind || got.Details.StallReason != tc.stall {
			t.Fatalf("%s: %s/%q, want %s/%q", tc.name, got.Kind, got.Details.StallReason, tc.kind, tc.stall)
		}
		// Only the two recovery stops carry the count and the failure.
		stop := tc.stall == StallIdenticalFailure || tc.stall == StallAutomaticRecoveryExhausted
		if (got.Details.RecoveryCount != nil) != stop || (got.Details.LastFailure != nil) != stop {
			t.Fatalf("%s: recovery details %v / %v", tc.name, got.Details.RecoveryCount, got.Details.LastFailure)
		}
	}
}

const (
	matrixStage   = "Only implementation and verification can wait for another task."
	matrixRecover = "You need recover_work."
	matrixGates   = "You need operate_gates."
	matrixBoth    = "You need recover_work and operate_gates."
	matrixHeld    = "A work order holds the current stage of the task."
	matrixActive  = "The task is already running."
	matrixNoOrder = "no order to recover"
	matrixPolicy  = "change policy is refused without a recovery refusal"
)

// stopMatrixCell is one cell of the choice table: the offered choices in
// order, "-" after one that the caller may not take, and the refusals.
func stopMatrixCell(stop string, stage core.Stage, recover, gates bool) ([]string, []Refusal) {
	mark := func(id string, allowed bool) string {
		if allowed {
			return id
		}
		return id + "-"
	}
	if stop == StallIdenticalFailure {
		offered := []string{mark("recover", recover)}
		text := ""
		switch {
		case stage != core.StageImplement && stage != core.StageVerify:
			text = matrixStage
		case !recover && !gates:
			text = matrixBoth
		case !recover:
			text = matrixRecover
		case !gates:
			text = matrixGates
		}
		if text == "" {
			return append(offered, "wait_for_task", mark("close", gates)), nil
		}
		return append(offered, mark("close", gates)), []Refusal{{Choice: "wait_for_task", Text: text}}
	}
	if stop == KindDispatchExhausted {
		return []string{mark("redispatch", recover), mark("start_over", gates)},
			[]Refusal{{Choice: "recover", Text: matrixNoOrder}, {Choice: "change_policy", Text: matrixPolicy}}
	}
	held := matrixHeld
	if stage == core.StageRisk {
		held = matrixActive
	}
	return []string{mark("recover", recover), mark("start_over", gates)},
		[]Refusal{{Choice: "redispatch", Text: held}, {Choice: "change_policy", Text: matrixPolicy}}
}

// stopChoiceContract is each choice's label, effect and route on these stops.
func stopChoiceContract(stop, id, orderID string) Choice {
	order := "/v1/work-orders/" + orderID + "/recover"
	switch {
	case stop == StallIdenticalFailure && id == "recover":
		return Choice{ID: id, Label: "Retry once", Effect: "Tries one more time. Stops again if the same failure repeats.", Path: order, Capability: "recover_work"}
	case id == "recover":
		return Choice{ID: id, Label: "Recover", Effect: "Puts this work order back in the queue. Keeps this task, its branch, and any existing pull request.", Path: order, Capability: "recover_work"}
	case id == "wait_for_task":
		return Choice{ID: id, Label: "Wait for a task", Effect: "Makes this task wait for the task you name. Work resumes when that task merges.", Path: order, Capability: "recover_work"}
	case id == "close":
		return Choice{ID: id, Label: "Close", Effect: "Closes the task.", Path: "/v1/tasks/t/close", Capability: "operate_gates"}
	case id == "redispatch":
		return Choice{ID: id, Label: "Redispatch", Effect: "Puts the task back in the queue.", Path: "/v1/tasks/t/redispatch", Capability: "recover_work"}
	}
	return Choice{ID: id, Label: "Start over", Effect: startOverEffect, Path: "/v1/tasks/t/restart", Capability: "operate_gates"}
}

// Every stop, stage and pair of rights offers exactly the listed choices and
// records exactly the listed refusals. Only the wait is withheld for a missing
// right; every other choice is listed as not allowed.
func testRecoveryStopMatrix(t *testing.T) {
	stages := []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk}
	rights := []struct {
		name           string
		recover, gates bool
	}{{"both", true, true}, {"recovery rights only", true, false}, {"gate rights only", false, true}, {"neither", false, false}}
	for _, stop := range []string{StallAutomaticRecoveryExhausted, StallIdenticalFailure, StallRetrySuppressed, KindDispatchExhausted, StallTimedOut} {
		for _, stage := range stages {
			for _, right := range rights {
				t.Run(fmt.Sprintf("%s/%s/%s", stop, stage, right.name), func(t *testing.T) {
					order := stoppedOrder(stage, "")
					recovery := AutomaticRecovery{}
					switch stop {
					case StallAutomaticRecoveryExhausted:
						order.RetrySuppressionReason, recovery.Exhausted = core.AutomaticRecoveryExhaustedReason, true
					case StallIdenticalFailure:
						order.RetrySuppressionReason = core.IdenticalFailureSuppressionReason
					case StallTimedOut:
						order.State, order.RetrySuppressed = core.WorkOrderTimedOut, false
					}
					in := stoppedInput(order, recovery)
					if stop == KindDispatchExhausted {
						in.Task.State, in.Task.NextStage, in.Orders, in.Markers = core.TaskParked, stage, nil, Markers{ParkCommand: "dispatch.fail_final"}
					}
					in.Capabilities = map[core.Capability]bool{core.CapabilityRecoverWork: right.recover, core.CapabilityOperateGates: right.gates}
					requireStopCell(t, Project(in), stop, stage, right.recover, right.gates, order.ID)
				})
			}
		}
	}

	// The plan version's risk order reads through its own row and gets the
	// same acts, without the wait.
	t.Run("plan gate risk order", func(t *testing.T) {
		order := riskOrder("t-risk-1", core.WorkOrderQueued)
		order.RetrySuppressed, order.RetrySuppressionReason = true, core.IdenticalFailureSuppressionReason
		in := withRiskOrder(planRiskInput(riskpolicy.ModeEnforce, core.WorkOrderQueued), order)
		in.Capabilities = allCaps()
		requireStopCell(t, Project(in), StallIdenticalFailure, core.StageRisk, true, true, order.ID)
	})

	// A refusal of the recovery itself withholds both acts of its route, and
	// Change policy stays off this stop.
	t.Run("recovery refusal", func(t *testing.T) {
		order := stoppedOrder(core.StageImplement, core.IdenticalFailureSuppressionReason)
		order.RecoveryRefusal = "The task has moved on to review."
		got := Project(stoppedInput(order, AutomaticRecovery{}))
		want := []Refusal{{Choice: "recover", Text: order.RecoveryRefusal}, {Choice: "wait_for_task", Text: order.RecoveryRefusal}}
		if len(got.Choices) != 1 || got.Choices[0].ID != "close" || !reflect.DeepEqual(got.Details.Refusals, want) {
			t.Fatalf("choices %+v refusals %+v", got.Choices, got.Details.Refusals)
		}
	})
}

func requireStopCell(t *testing.T, got NextAction, stop string, stage core.Stage, recover, gates bool, orderID string) {
	t.Helper()
	kind, reason := KindStalled, stop
	if stop == KindDispatchExhausted {
		kind, reason = KindDispatchExhausted, ""
	}
	if got.Kind != kind || got.Details.StallReason != reason {
		t.Fatalf("next action %s/%q, want %s/%q", got.Kind, got.Details.StallReason, kind, reason)
	}
	want, refusals := stopMatrixCell(stop, stage, recover, gates)
	offered := make([]string, 0, len(got.Choices))
	for _, choice := range got.Choices {
		id := choice.ID
		if !choice.Allowed {
			id += "-"
		}
		offered = append(offered, id)
	}
	if !slices.Equal(offered, want) {
		t.Fatalf("choices = %v, want %v (refusals %+v)", offered, want, got.Details.Refusals)
	}
	for _, choice := range got.Choices {
		contract := stopChoiceContract(stop, choice.ID, orderID)
		contract.Method, contract.Allowed = "POST", choice.Allowed
		if choice != contract {
			t.Fatalf("choice = %+v, want %+v", choice, contract)
		}
	}
	if !reflect.DeepEqual(got.Details.Refusals, refusals) {
		t.Fatalf("refusals = %+v, want %+v", got.Details.Refusals, refusals)
	}
}
