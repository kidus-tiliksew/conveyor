package nextaction

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// A stopped verification summary asks for a person's judgment, states its error
// class, the fixed text and the extra rounds, and offers only the retry, to a
// person who can recover work. A review round that also needs recovery, or
// another forge failure behind the stop, adds no choice. Once the stop clears,
// the same task states what is left with that failure's own choices, and every
// other forge failure stays as it was. None of these waits, and no verification
// outcome, carries a deadline: only a working agent and an automatic retry do.
func TestSummaryChoice(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	// Each call returns a new value, so no row shares its stop with another.
	summaryStop := func(rounds int) *StoppedVerificationDelivery {
		return &StoppedVerificationDelivery{ErrorClass: "forge", ErrorMessage: "GitHub publication could not be verified.", AutomaticRounds: rounds}
	}

	retrySummary := Choice{ID: "retry_delivery", Label: "Retry summary", Effect: "Retries every failed verification summary of this task.", Method: "POST", Path: "/v1/tasks/t-1/verification/deliveries/retry", Capability: string(core.CapabilityRecoverWork)}
	retryRound := Choice{ID: "retry_round", Label: "Retry round", Effect: "Retries the review round.", Method: "POST", Path: "/v1/tasks/t-1/review-round/retry", Capability: string(core.CapabilityOperateGates)}
	recoverRound := Choice{ID: "recover_round", Label: "Recover round", Effect: "Recovers the interrupted review round.", Method: "POST", Path: "/v1/tasks/t-1/review-round/recover", Capability: string(core.CapabilityRecoverWork)}
	allowed := func(choice Choice) Choice { choice.Allowed = true; return choice }
	noRecover := []Refusal{{Choice: "recover_round", Text: "review-round recover is refused without an interrupted round"}}
	noRetry := []Refusal{{Choice: "retry_round", Text: "There is no review round to retry."}}
	neither := []Refusal{noRetry[0], noRecover[0]}

	stop := func(rounds int, choice Choice) NextAction {
		delivery, tried := summaryStop(rounds), "Conveyor started no extra round."
		if rounds == 1 {
			tried = "Conveyor started 1 extra round, and it failed too."
		}
		return NextAction{Kind: KindForgeFailure, Actor: ActorOperator, Judgment: true, Label: "Verification summary stopped",
			Summary:   "The verification summary did not reach the pull request. " + delivery.ErrorMessage + " " + tried,
			Question:  "Retry the failed verification summaries?",
			IfIgnored: "The summary stays off the pull request until a person retries it or new evidence replaces it. Nothing else waits for it.",
			Choices:   []Choice{choice}, Details: Details{ReasonCode: StoppedDelivery, VerificationDelivery: delivery}}
	}
	// A forge failure offers a round choice only for the round its route takes,
	// and with no round left its summary says so.
	plain := func(refusals []Refusal, choices ...Choice) NextAction {
		summary := "A forge write failed."
		if len(choices) == 0 {
			summary, choices = "A forge write failed. There is no review round to retry.", []Choice{}
		}
		return NextAction{Kind: KindForgeFailure, Actor: ActorOperator, Label: "Forge failure", Summary: summary, IfIgnored: "The forge failure stays until it is retried.", Choices: choices, Details: Details{Refusals: refusals}}
	}
	recovery := func(refusals []Refusal, choices ...Choice) NextAction {
		return NextAction{Kind: KindReviewRecovery, Actor: ActorOperator, Label: "Review recovery", Summary: "A review round needs recovery.", IfIgnored: "The review stays interrupted.", Choices: choices, Details: Details{Refusals: refusals}}
	}
	running := func(caps map[core.Capability]bool, markers Markers) Input {
		return Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Capabilities: caps, Markers: markers, Now: now}
	}
	both := func() map[core.Capability]bool {
		return map[core.Capability]bool{core.CapabilityRecoverWork: true, core.CapabilityOperateGates: true}
	}

	// A row states what one input projects. With afterStop, the same input is
	// read again once clear has removed the stop alone.
	type row struct {
		name      string
		in        Input
		want      NextAction
		clear     func(*Markers)
		afterStop NextAction
	}
	var rows []row

	recoveryMarks := []struct {
		name                string
		review, interrupted bool
	}{
		{name: "no review recovery"},
		{name: "review recovery", review: true},
		{name: "interrupted review", interrupted: true},
		{name: "both review recovery marks", review: true, interrupted: true},
	}
	for _, role := range []struct {
		name    string
		caps    core.Capability
		allowed bool
	}{
		{"recover work only", core.CapabilityRecoverWork, true},
		{"operate gates only", core.CapabilityOperateGates, false},
		{"view only", core.CapabilityViewWorkspace, false},
	} {
		for _, mark := range recoveryMarks {
			offered := retrySummary
			offered.Allowed = role.allowed
			rows = append(rows, row{name: "stopped summary/" + role.name + "/" + mark.name,
				in:   running(map[core.Capability]bool{role.caps: true}, Markers{ForgeFailure: true, StoppedVerificationDelivery: summaryStop(1), ReviewRecovery: mark.review, InterruptedReview: mark.interrupted}),
				want: stop(1, offered)})
		}
	}
	rows = append(rows, row{name: "stopped summary/no extra round", in: running(nil, Markers{ForgeFailure: true, StoppedVerificationDelivery: summaryStop(0)}), want: stop(0, retrySummary)})

	// left states what a task with these marks shows: retry for a round that
	// timed out, recover for an interrupted one, and why for the other.
	left := func(state func([]Refusal, ...Choice) NextAction, review, interrupted bool, retry, recover Choice) NextAction {
		switch {
		case review && interrupted:
			return state(nil, retry, recover)
		case review:
			return state(noRecover, retry)
		case interrupted:
			return state(noRetry, recover)
		}
		return state(neither)
	}

	// Without capabilities the same round choices are offered, none allowed.
	for _, mark := range recoveryMarks {
		rows = append(rows, row{name: "another forge failure/no capability/" + mark.name, in: running(nil, Markers{ForgeFailure: true, ReviewRecovery: mark.review, InterruptedReview: mark.interrupted}), want: left(plain, mark.review, mark.interrupted, retryRound, recoverRound)})
	}

	// The projection reads one marker for every forge write that failed, so the
	// three publications share it. The HTTP test beside the retry route proves
	// which failure a real task's events select.
	clearStop := func(markers *Markers) { markers.StoppedVerificationDelivery = nil }
	for _, source := range []string{"issue publication", "review publication", "merge"} {
		for _, mark := range recoveryMarks {
			rows = append(rows, row{name: source + " failed behind a stop/" + mark.name,
				in:   running(both(), Markers{ForgeFailure: true, StoppedVerificationDelivery: summaryStop(1), ReviewRecovery: mark.review, InterruptedReview: mark.interrupted}),
				want: stop(1, allowed(retrySummary)), clear: clearStop, afterStop: left(plain, mark.review, mark.interrupted, allowed(retryRound), allowed(recoverRound))})
		}
	}

	// With no other forge failure behind the stop, both forge marks clear.
	clearForge := func(markers *Markers) { markers.ForgeFailure, markers.StoppedVerificationDelivery = false, nil }
	for _, mark := range recoveryMarks {
		after := left(recovery, mark.review, mark.interrupted, allowed(retryRound), allowed(recoverRound))
		if !mark.review && !mark.interrupted {
			after = NextAction{Kind: KindWorking, Actor: ActorFactory, Label: "Working", Summary: "An agent is working on this task.", IfIgnored: "The attempt continues.", Choices: []Choice{}}
		}
		rows = append(rows, row{name: "stop alone/" + mark.name,
			in:   running(both(), Markers{ForgeFailure: true, StoppedVerificationDelivery: summaryStop(1), ReviewRecovery: mark.review, InterruptedReview: mark.interrupted}),
			want: stop(1, allowed(retrySummary)), clear: clearForge, afterStop: after})
	}

	// Every clock of the verify order holds a time, and the outcome still shows
	// none. A claimed order and a scheduled retry show theirs.
	outcome := dispositionInput(now, []Disposition{{ContextID: "ctx", RunID: "run", InputDigest: "d", Subject: "ordinary:o", State: "blocked"}})
	outcome.Capabilities = both()
	verify := &outcome.Orders[0]
	verify.QueueDeadline, verify.ExecutionDeadline, verify.LeaseExpiresAt = now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
	verify.ExecutionStartedAt, verify.NextAutomaticRecoveryAt = now.Add(-time.Hour), now.Add(4*time.Hour)
	record := Choice{ID: "record_dispositions", Label: "Record dispositions…", Effect: "Records whether each change applied, then recovers the order.", Method: "POST", Path: "/v1/work-orders/v/recover", Capability: string(core.CapabilityOperateGates), Allowed: true}
	executionDeadline, retryAt := now.Add(4*time.Hour), now.Add(30*time.Minute)
	working := claimedAndQueued(now)
	working.Orders[0].ExecutionDeadline = executionDeadline
	rows = append(rows,
		row{name: "time/verification outcome", in: outcome, want: NextAction{Kind: KindVerificationDisposition, Actor: ActorOperator, Judgment: true, Label: "Confirm an outcome", Summary: "Verification needs a disposition.",
			Question: "Did the change apply? The verify agent could not observe the result.", IfIgnored: "The verify order stays at the checkpoint.", Choices: []Choice{record}, CurrentOrder: &OrderView{ID: "v"}}},
		row{name: "time/working agent", in: working, want: NextAction{Kind: KindWorking, Actor: ActorAgent, Label: "Working", Summary: "An agent is working on this task.", IfIgnored: "The attempt continues.", Choices: []Choice{}, CurrentOrder: &OrderView{ID: "c"}, Deadline: &executionDeadline}},
		row{name: "time/automatic retry", in: scheduled(now, retryAt), want: NextAction{Kind: KindRetrying, Actor: ActorFactory, Label: "Retrying", Summary: "Conveyor will retry this automatically. A retry is scheduled.", IfIgnored: "The next retry still runs.", Choices: []Choice{}, CurrentOrder: &OrderView{ID: "o"}, Deadline: &retryAt, Details: Details{ReasonCode: "automatic_recovery"}}},
	)

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			requireStated(t, tc.in, tc.want)
			if tc.clear != nil {
				tc.clear(&tc.in.Markers)
				requireStated(t, tc.in, tc.afterStop)
			}
		})
	}
}

// requireStated projects in and requires want: the kind and every text first,
// then the round choices one by one, the exact lists, and the deadline in the
// full and the compact answer and in the JSON of both.
func requireStated(t *testing.T, in Input, want NextAction) {
	t.Helper()
	got := Project(in)
	if got.Kind != want.Kind || got.Summary != want.Summary {
		t.Fatalf("stated %s %q, want %s %q", got.Kind, got.Summary, want.Kind, want.Summary)
	}
	if got.Actor != want.Actor || got.Judgment != want.Judgment || got.Label != want.Label || got.Question != want.Question || got.IfIgnored != want.IfIgnored || got.Details.ReasonCode != want.Details.ReasonCode {
		t.Fatalf("stated\n got %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(got.Details.VerificationDelivery, want.Details.VerificationDelivery) {
		t.Fatalf("stopped summary %+v, want %+v", got.Details.VerificationDelivery, want.Details.VerificationDelivery)
	}
	if want.CurrentOrder != nil && (got.CurrentOrder == nil || got.CurrentOrder.ID != want.CurrentOrder.ID) {
		t.Fatalf("current order %+v, want %s", got.CurrentOrder, want.CurrentOrder.ID)
	}
	for _, id := range []string{"retry_round", "recover_round"} {
		offered, isOffered := choiceByID(got, id)
		wanted, isWanted := choiceByID(want, id)
		switch {
		case isWanted && !isOffered:
			t.Fatalf("%s is withheld: %+v", id, got.Details.Refusals)
		case !isWanted && isOffered:
			t.Fatalf("%s is offered and must not be", id)
		case isWanted && offered.Allowed != wanted.Allowed:
			t.Fatalf("%s allowed=%t, want %t", id, offered.Allowed, wanted.Allowed)
		}
	}
	if !reflect.DeepEqual(got.Choices, want.Choices) {
		t.Fatalf("choices\n got %+v\nwant %+v", got.Choices, want.Choices)
	}
	if !reflect.DeepEqual(got.Details.Refusals, want.Details.Refusals) {
		t.Fatalf("refusals %+v, want %+v", got.Details.Refusals, want.Details.Refusals)
	}
	wantJSON := "null"
	if want.Deadline != nil {
		wantJSON = `"` + want.Deadline.Format(time.RFC3339Nano) + `"`
	}
	compact := CompactFrom(got)
	for _, answer := range []struct {
		name     string
		deadline *time.Time
		value    any
	}{{"full", got.Deadline, got}, {"compact", compact.Deadline, compact}} {
		if !reflect.DeepEqual(answer.deadline, want.Deadline) {
			t.Fatalf("%s deadline %v, want %v", answer.name, answer.deadline, want.Deadline)
		}
		raw, err := json.Marshal(answer.value)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if value, present := fields["deadline"]; !present || string(value) != wantJSON {
			t.Fatalf("%s JSON deadline %q present=%t, want %s", answer.name, value, present, wantJSON)
		}
	}
}
