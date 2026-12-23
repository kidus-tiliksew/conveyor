package nextaction

import (
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Every choice on the recover route asks the route's own queued eligibility,
// so a queued order the route refuses offers none of them and records the
// route's refusal text in details.refusals (req-operator-next-action AC-1.4;
// feature-operator-next-action NA-3; component-work-orders, Recovery).
func TestRecoverRouteChoicesFollowTheRouteEligibility(t *testing.T) {
	now := time.Date(2026, 10, 17, 10, 25, 46, 0, time.UTC)
	ineligible := core.WorkOrder{ID: "o", State: core.WorkOrderQueued, Stage: core.StageImplement, Claimable: true, RedispatchCount: 1, OperatorDirection: "Continue."}
	routeText := core.OrderNotRecoverable(ineligible).Message
	if got := core.WorkOrderRecoverStateRefusal(ineligible); got != routeText {
		t.Fatalf("route refusal = %q, want %q", got, routeText)
	}
	sets := map[string][]ChoiceSpec{
		"answer":              answerChoices(),
		"recover":             stalledChoices(),
		"record_dispositions": dispositionChoices(),
	}
	in := Input{Task: core.Task{ID: "t", State: core.TaskRunning}, Capabilities: allCaps(), Now: now}
	for id, specs := range sets {
		order := ineligible
		choices, refusals := selectChoices(in, specs, &order)
		for _, choice := range choices {
			if choice.ID == id {
				t.Fatalf("%s offered on an ineligible queued order: %+v", id, choices)
			}
		}
		if !refusedWith(refusals, id, routeText) {
			t.Fatalf("%s refusals = %+v, want %q", id, refusals, routeText)
		}
	}

	// Each queued eligibility flag alone admits the recover-route choices.
	later := now.Add(time.Minute)
	for name, mutate := range map[string]func(*core.WorkOrder){
		"released":         func(o *core.WorkOrder) { o.LastAttemptOutcome = core.WorkOrderOutcomeReleased },
		"retry-suppressed": func(o *core.WorkOrder) { o.RetrySuppressed = true },
		"retry scheduled":  func(o *core.WorkOrder) { o.NextRetryAt = later },
	} {
		order := ineligible
		mutate(&order)
		for _, specs := range [][]ChoiceSpec{answerChoices(), stalledChoices()} {
			choices, refusals := selectChoices(in, specs, &order)
			if len(choices) == 0 || choices[0].Path != "/v1/work-orders/o/recover" {
				t.Fatalf("%s: choices = %+v refusals = %+v, want the recover-route choice", name, choices, refusals)
			}
		}
	}

	// Row 11 on a verify order the route refuses withholds record_dispositions.
	verify := Input{
		Task:         core.Task{ID: "t", State: core.TaskRunning},
		Markers:      Markers{VerificationDisposition: true},
		Orders:       []core.WorkOrder{{ID: "v", State: core.WorkOrderQueued, Stage: core.StageVerify}},
		Dispositions: map[string]DispositionInput{"v": {Set: []Disposition{{ContextID: "ctx", RunID: "run", OperationIDs: []string{"op"}}}}},
		Capabilities: allCaps(), Now: now,
	}
	got := Project(verify)
	if got.Kind != KindVerificationDisposition {
		t.Fatalf("kind = %s, want verification_disposition", got.Kind)
	}
	for _, id := range []string{"record_dispositions"} {
		if hasChoice(got, id) || !hasRefusalText(got, id, "This work order waits in the queue and has not run yet.") {
			t.Fatalf("row 11 %s: choices %+v refusals %+v", id, got.Choices, got.Details.Refusals)
		}
	}
}

func refusedWith(refusals []Refusal, id, text string) bool {
	for _, refusal := range refusals {
		if refusal.Choice == id && refusal.Text == text {
			return true
		}
	}
	return false
}

// A triage-parked task offers Recover on the task-scoped redispatch route
// with no current order, first and allowed only under recover_work, while the
// order-scoped recover of the stalled and agent-question sets still refuses
// without an order (feature-operator-next-action NA-3; req-operator-next-action
// AC-1.4; task 261021-cd3bf8).
func TestParkedRecoverNeedsNoOrder(t *testing.T) {
	now := time.Date(2026, 10, 21, 7, 0, 0, 0, time.UTC)
	parked := Input{Task: core.Task{ID: "t", State: core.TaskParked, RecoveryStage: core.StageImplement}, Markers: Markers{ParkCommand: "triage.park"}, Capabilities: allCaps(), Now: now}
	got := Project(parked)
	if got.Kind != KindParked {
		t.Fatalf("kind = %s, want parked", got.Kind)
	}
	ids := make([]string, 0, len(got.Choices))
	for _, choice := range got.Choices {
		ids = append(ids, choice.ID)
	}
	if len(ids) != 3 || ids[0] != "recover" || ids[1] != "close" || ids[2] != "start_over" {
		t.Fatalf("choices = %q, want recover, close, start_over (refusals %+v)", ids, got.Details.Refusals)
	}
	recover := got.Choices[0]
	if recover.Method != "POST" || recover.Path != "/v1/tasks/t/redispatch" || recover.Capability != string(core.CapabilityRecoverWork) || !recover.Allowed {
		t.Fatalf("recover = %+v, want an allowed POST /v1/tasks/t/redispatch under recover_work", recover)
	}
	for _, refusal := range got.Details.Refusals {
		if refusal.Choice == "recover" {
			t.Fatalf("parked recover refused: %+v", refusal)
		}
	}

	withoutRecover := parked
	withoutRecover.Capabilities = map[core.Capability]bool{core.CapabilityOperateGates: true}
	denied := Project(withoutRecover)
	if len(denied.Choices) == 0 || denied.Choices[0].ID != "recover" || denied.Choices[0].Allowed {
		t.Fatalf("without recover_work: choices = %+v, want recover listed and not allowed", denied.Choices)
	}

	in := Input{Task: core.Task{ID: "t", State: core.TaskRunning}, Capabilities: allCaps(), Now: now}
	for name, specs := range map[string][]ChoiceSpec{"stalled": stalledChoices(), "agent question": answerChoices()} {
		choices, refusals := selectChoices(in, specs, nil)
		for _, choice := range choices {
			if choice.ID == "recover" || choice.ID == "answer" {
				t.Fatalf("%s: order-scoped %s offered without an order", name, choice.ID)
			}
		}
		id := "recover"
		if name == "agent question" {
			id = "answer"
		}
		if !refusedWith(refusals, id, "no order to recover") {
			t.Fatalf("%s: refusals = %+v, want %s refused with no order to recover", name, refusals, id)
		}
	}
}

// A retry-suppressed stall states its pause in plain words, and its machine
// reason stays in details. The stalled and parked Recover and Start over
// effects state how the two acts differ before a click: Recover keeps the
// task, its branch, and its pull request, and Start over cancels the task and
// creates a successor with a new branch (req-operator-next-action REQ-1,
// AC-1.8; component-next-action invariants 5, 17, 18; DEC-126).
func TestRecoverAndStartOverEffectsStateTheirDifference(t *testing.T) {
	now := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	startOver := "Cancels this task and creates a new task with a new branch. Conveyor also tries to close this task's open pull request."
	released := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageImplement, State: core.WorkOrderQueued, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeReleased}
	stalled := Project(Input{Task: core.Task{ID: "t", State: core.TaskRunning}, Orders: []core.WorkOrder{released}, Capabilities: allCaps(), Now: now})
	if stalled.Kind != KindStalled || StallRetrySuppressed != "retry_suppressed" || stalled.Details.StallReason != StallRetrySuppressed {
		t.Fatalf("stalled = %s / %q, want stalled / retry_suppressed", stalled.Kind, stalled.Details.StallReason)
	}
	if stalled.Label != "Needs recovery" || stalled.Summary != "No one can claim this order yet. Conveyor waits before it recovers a plain release." {
		t.Fatalf("label %q summary %q, want the plain retry-pause wording", stalled.Label, stalled.Summary)
	}
	parked := Project(Input{Task: core.Task{ID: "t", State: core.TaskParked, RecoveryStage: core.StageImplement}, Markers: Markers{ParkCommand: "triage.park"}, Capabilities: allCaps(), Now: now})
	if parked.Kind != KindParked {
		t.Fatalf("kind = %s, want parked", parked.Kind)
	}
	for _, tc := range []struct {
		name    string
		got     NextAction
		recover string
		path    string
	}{
		{"stalled", stalled, "Puts this work order back in the queue. Keeps this task, its branch, and any existing pull request.", "/v1/work-orders/o/recover"},
		{"parked", parked, "Puts this task back in the queue. Keeps its branch and any existing pull request.", "/v1/tasks/t/redispatch"},
	} {
		recover, ok := choiceByID(tc.got, "recover")
		if !ok || recover.Effect != tc.recover || recover.Method != "POST" || recover.Path != tc.path || !recover.Allowed {
			t.Fatalf("%s recover = %+v (offered %t), want effect %q on POST %s", tc.name, recover, ok, tc.recover, tc.path)
		}
		restart, ok := choiceByID(tc.got, "start_over")
		if !ok || restart.Effect != startOver || restart.Method != "POST" || restart.Path != "/v1/tasks/t/restart" || restart.Capability != string(core.CapabilityOperateGates) {
			t.Fatalf("%s start_over = %+v (offered %t), want effect %q on POST /v1/tasks/t/restart", tc.name, restart, ok, startOver)
		}
		for _, text := range []string{tc.got.Label, tc.got.Summary, recover.Effect, restart.Effect} {
			if strings.Contains(text, "retry_suppressed") || strings.Contains(text, "suppressed") || strings.Contains(text, "/v1/") {
				t.Fatalf("%s: operator text %q carries a machine identifier", tc.name, text)
			}
		}
	}
}

// A plain release reads, in turn, as an order that no one can claim yet, as
// the factory's retry while its recovery waits, with the recovery time as the
// deadline, and as the exhaustion stop at the bound
// (feature-stops-clear-themselves change 1; component-next-action; DEC-185(1);
// req-bounded-automatic-recovery AC-1.2, AC-5.2).
func TestPlainReleaseProjectsWaitRetryAndExhaustion(t *testing.T) {
	now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	next := now.Add(time.Minute)
	released := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageImplement, State: core.WorkOrderQueued, RetrySuppressed: true,
		LastAttemptOutcome: core.WorkOrderOutcomeReleased, LastFailureMessage: "model at capacity"}
	exhausted := released
	exhausted.RetrySuppressionReason, exhausted.AutomaticRetryCount = core.AutomaticRecoveryExhaustedReason, 5
	for _, tc := range []struct {
		name     string
		order    core.WorkOrder
		recovery map[string]AutomaticRecovery
		kind     string
		actor    string
		label    string
		summary  string
		stall    string
		deadline *time.Time
	}{
		{"before the first tick", released, nil, KindStalled, ActorOperator, "Needs recovery",
			"No one can claim this order yet. Conveyor waits before it recovers a plain release.", StallRetrySuppressed, nil},
		{"recovery scheduled", released, map[string]AutomaticRecovery{"o": {NextAt: &next, Attempt: 1}}, KindRetrying, ActorFactory, "Retrying",
			"Conveyor will retry this automatically. The next retry is attempt 1.", "", &next},
		{"recovery exhausted", exhausted, map[string]AutomaticRecovery{"o": {Exhausted: true, Count: 2}}, KindStalled, ActorOperator, "Recovery exhausted",
			"Automatic recovery stopped after 2 recoveries. Last failure: model at capacity.", StallAutomaticRecoveryExhausted, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Project(Input{Task: core.Task{ID: "t", State: core.TaskRunning}, Orders: []core.WorkOrder{tc.order}, Recovery: tc.recovery, Capabilities: allCaps(), Now: now})
			if got.Kind != tc.kind || got.Actor != tc.actor || got.Label != tc.label || got.Summary != tc.summary || got.Details.StallReason != tc.stall {
				t.Fatalf("projection = %s/%s %q %q stall %q, want %s/%s %q %q stall %q", got.Kind, got.Actor, got.Label, got.Summary, got.Details.StallReason,
					tc.kind, tc.actor, tc.label, tc.summary, tc.stall)
			}
			if (tc.deadline == nil) != (got.Deadline == nil) || tc.deadline != nil && !got.Deadline.Equal(*tc.deadline) {
				t.Fatalf("deadline = %v, want %v", got.Deadline, tc.deadline)
			}
			if got.CurrentOrder == nil || got.CurrentOrder.ID != "o" {
				t.Fatalf("current order = %+v, want o", got.CurrentOrder)
			}
		})
	}
}
