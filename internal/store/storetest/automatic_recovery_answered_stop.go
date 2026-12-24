package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// answeredStopPerson is the person who answers. The fixtures run as the
// system, so a mark that names a fixture's caller shows.
var answeredStopPerson = store.Actor{ID: "user:answered-stop", Role: core.ActorHuman}

// runAnsweredStopClock holds every backend to one rule: only a person's answer
// ends the hold that a stop puts on automatic recovery, and the order, its
// review round, its claim refusal, and its next action all read that answer.
// Each case ticks the clock at explicit times on its own fixture.
func runAnsweredStopClock(t *testing.T, factory Factory) {
	for _, row := range []struct {
		name string
		run  func(*testing.T, *answeredStop)
	}{
		{"History", answeredStopHistory},
		{"Redispatch", answeredStopRedispatch},
		{"Replace", answeredStopReplace},
		{"Lease", answeredStopLease},
		{"Timeout", answeredStopTimeout},
		{"Bound", answeredStopBound},
		{"Revision", answeredStopRevision},
		{"Authority", answeredStopAuthority},
	} {
		t.Run(row.name, func(t *testing.T) { row.run(t, &answeredStop{Fixture: factory.fresh(t, nil)}) })
	}
	t.Run("Round", func(t *testing.T) {
		answeredStopRound(t, &answeredStop{Fixture: factory.fresh(t, nil)}, factory.ReviewSweep)
	})
	t.Run("RoundGuard", func(t *testing.T) {
		answeredStopRoundGuard(t, &answeredStop{Fixture: factory.fresh(t, nil)}, factory.ReviewSweep)
	})
}

type answeredStop struct {
	Fixture
	sessions int
}

func (x *answeredStop) tryClaim(order core.WorkOrder, lease, execution time.Duration) (core.WorkOrder, error) {
	x.sessions++
	session := fmt.Sprintf("answered-stop-%d-%s", x.sessions, order.ID)
	return ClaimWorkOrder(x.Context, x.Backend, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: lease, ExecutionTimeout: execution})
}

func (x *answeredStop) claim(t *testing.T, order core.WorkOrder, lease, execution time.Duration) core.WorkOrder {
	t.Helper()
	claimed, err := x.tryClaim(order, lease, execution)
	requireOK(t, err)
	return claimed
}

// ask claims the order and releases it with a question.
func (x *answeredStop) ask(t *testing.T, order core.WorkOrder, checkpoint core.WorkOrderCheckpoint) core.WorkOrder {
	t.Helper()
	claimed := x.claim(t, order, time.Hour, 2*time.Hour)
	_, err := ReleaseWorkerClaim(x.Context, x.Backend, order.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID,
		Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased, Checkpoint: &checkpoint})
	requireOK(t, err)
	stored := storedOrder(t, x.Fixture, order)
	if stored.State != core.WorkOrderQueued || !stored.RetrySuppressed || stored.LastAttemptOutcome != core.WorkOrderOutcomeReleased || !stored.Checkpoint.Open() {
		t.Fatalf("release with a question stored %+v, want a held order with an open question", stored)
	}
	return stored
}

func (x *answeredStop) release(t *testing.T, order core.WorkOrder, outcome string) core.WorkOrder {
	t.Helper()
	claimed := x.claim(t, order, time.Hour, 2*time.Hour)
	_, err := ReleaseWorkerClaim(x.Context, x.Backend, order.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID,
		Reason: "model at capacity", Cause: core.WorkOrderReleaseCauseSessionExit, Outcome: outcome})
	requireOK(t, err)
	return storedOrder(t, x.Fixture, order)
}

// answer recovers the order as the person and requires the mark: the same
// question, with the person and the time that the act's own event records.
func (x *answeredStop) answer(t *testing.T, stopped core.WorkOrder) core.WorkOrder {
	t.Helper()
	request := core.NewTaskID()
	_, err := RecoverWorkOrder(store.WithActor(x.Context, answeredStopPerson), x.Backend, stopped.ID, request, time.Hour)
	requireOK(t, err)
	stored := storedOrder(t, x.Fixture, stopped)
	x.requireAnswered(t, stopped, stored, x.requestEvent(t, stopped, request))
	if stored.State != core.WorkOrderQueued || stored.RetrySuppressed || stored.LastAttemptOutcome != "" {
		t.Fatalf("answered order = %+v, want it queued and claimable", stored)
	}
	requireResumedQueuedAction(t, x.Backend, x.Context, stopped.TaskID, stopped.ID)
	return stored
}

// expire claims the order for one second and returns a clock time one minute
// after after, when that lease has ended and the time limit has not.
func (x *answeredStop) expire(t *testing.T, order core.WorkOrder, after time.Time) time.Time {
	t.Helper()
	claimed := x.claim(t, order, time.Second, 96*time.Hour)
	at := after.Add(time.Minute)
	if !at.After(claimed.LeaseExpiresAt) || !claimed.ExecutionDeadline.After(at) {
		t.Fatalf("the clock time %s is not between the lease end %s and the time limit %s", at, claimed.LeaseExpiresAt, claimed.ExecutionDeadline)
	}
	return at
}

func (x *answeredStop) requireAnswered(t *testing.T, stopped, stored core.WorkOrder, act core.Event) {
	t.Helper()
	if stored.Checkpoint == nil {
		t.Fatalf("the answer removed the question of order %s", stopped.ID)
	}
	question := *stored.Checkpoint
	question.Answer = nil
	if !reflect.DeepEqual(question, *stopped.Checkpoint) {
		t.Fatalf("answered question = %+v, want the asked one %+v", question, *stopped.Checkpoint)
	}
	mark := stored.Checkpoint.Answer
	if mark == nil || act.ActorID != answeredStopPerson.ID || mark.ActorID != act.ActorID || !mark.At.Equal(act.At.Truncate(time.Microsecond)) {
		t.Fatalf("answer = %+v, want %s at the act's time %s", mark, act.ActorID, act.At)
	}
	if stored.Checkpoint.Open() {
		t.Fatalf("answered question %+v still reads as open", stored.Checkpoint)
	}
}

// requestEvent is the one recovery event that carries the request ID.
func (x *answeredStop) requestEvent(t *testing.T, order core.WorkOrder, request string) core.Event {
	t.Helper()
	var found []core.Event
	for _, event := range listEventsOK(t, x.Backend, x.Context, order.TaskID) {
		var payload struct {
			RequestID string `json:"request_id"`
		}
		if event.Kind != "work_order.recovered" && event.Kind != "work_order.redispatched" {
			continue
		}
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if payload.RequestID == request {
			found = append(found, event)
		}
	}
	if len(found) != 1 {
		t.Fatalf("request %s has %d recovery events, want 1", request, len(found))
	}
	return found[0]
}

func (x *answeredStop) discovered(t *testing.T, taskID string, at time.Time) bool {
	t.Helper()
	ids, err := x.Backend.ListElapsedWorkOrderTaskIDs(x.Context, at)
	requireOK(t, err)
	return slices.Contains(ids, taskID)
}

// snapshot freezes everything the public reads show of one task.
func (x *answeredStop) snapshot(t *testing.T, taskID string) string {
	t.Helper()
	task, err := x.Backend.GetTask(x.Context, taskID)
	requireOK(t, err)
	orders, err := x.Backend.ListTaskWorkOrdersStored(x.Context, taskID)
	requireOK(t, err)
	jobs, err := x.Backend.ListJobs(x.Context, taskID)
	requireOK(t, err)
	if len(orders) == 0 || len(jobs) == 0 {
		t.Fatalf("snapshot of %s read %d orders and %d jobs", taskID, len(orders), len(jobs))
	}
	raw, err := json.Marshal([]any{task, orders, jobs, listEventsOK(t, x.Backend, x.Context, taskID)})
	requireOK(t, err)
	return string(raw)
}

func (x *answeredStop) requireUnchanged(t *testing.T, label, taskID, before string) {
	t.Helper()
	if after := x.snapshot(t, taskID); after != before {
		t.Fatalf("%s changed the task\nbefore %s\nafter  %s", label, before, after)
	}
}

// answeredStopAct is one mechanical recovery as the history records it.
type answeredStopAct struct {
	kind   string
	number int
	// next is the raw next_automatic_recovery_at value, and empty when the
	// event has no such key.
	next string
}

func (x *answeredStop) mechanicalActs(t *testing.T, order core.WorkOrder) []answeredStopAct {
	t.Helper()
	var acts []answeredStopAct
	for _, event := range listEventsOK(t, x.Backend, x.Context, order.TaskID) {
		if event.Kind != "work_order.recovered" && event.Kind != "work_order.redispatched" {
			continue
		}
		var payload map[string]json.RawMessage
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if string(payload["automatic"]) != "true" || string(payload["work_order_id"]) != string(core.JSONPayload(order.ID)) {
			continue
		}
		act := answeredStopAct{kind: event.Kind, next: string(payload["next_automatic_recovery_at"])}
		if raw, ok := payload["recovery_number"]; ok {
			requireOK(t, json.Unmarshal(raw, &act.number))
		}
		acts = append(acts, act)
	}
	return acts
}

func (x *answeredStop) requireActs(t *testing.T, order core.WorkOrder, want ...answeredStopAct) {
	t.Helper()
	if got := x.mechanicalActs(t, order); !slices.Equal(got, want) {
		t.Fatalf("mechanical recoveries of %s = %+v, want %+v", order.ID, got, want)
	}
}

// answeredStopStep is one expected mechanical recovery: its event kind and
// number, the wait before it, and the wait that its event records after it. A
// zero next means that the bound is spent.
type answeredStopStep struct {
	kind   string
	number int
	wait   time.Duration
	next   time.Duration
}

// answeredStopFirst is the first recovery of a window with a bound of two.
var answeredStopFirst = answeredStopStep{kind: "work_order.redispatched", number: 1, wait: time.Minute, next: 5 * time.Minute}

// requireScheduledThenDue drives a stopped order from its first tick to its
// recovery. It requires discovery and one schedule at first, nothing just
// before the scheduled time, and one act when due and on no later tick.
// scheduledCheck reads the order between the first tick and the due one.
func (x *answeredStop) requireScheduledThenDue(t *testing.T, order core.WorkOrder, first time.Time, want answeredStopStep, checkpoint *core.WorkOrderCheckpoint, scheduledCheck func(core.WorkOrder)) time.Time {
	t.Helper()
	earlier := x.mechanicalActs(t, order)
	if !x.discovered(t, order.TaskID, first) {
		t.Fatalf("discovery missed the stop at %s", first)
	}
	tickTask(t, x.Fixture, order.TaskID, first)
	scheduled := storedOrder(t, x.Fixture, order)
	due := first.Add(want.wait)
	if !scheduled.NextAutomaticRecoveryAt.Equal(due) {
		t.Fatalf("the first tick stored %s with next recovery %s, want %s", scheduled.State, scheduled.NextAutomaticRecoveryAt, due)
	}
	x.requireActs(t, order, earlier...)
	if scheduledCheck != nil {
		scheduledCheck(scheduled)
	}
	early := due.Add(-time.Microsecond)
	if x.discovered(t, order.TaskID, early) {
		t.Fatal("discovery selected the order before its recovery time")
	}
	before := x.snapshot(t, order.TaskID)
	if acted := tickTask(t, x.Fixture, order.TaskID, early); acted != 0 {
		t.Fatalf("a tick before the recovery time acted %d times", acted)
	}
	x.requireUnchanged(t, "a tick before the recovery time", order.TaskID, before)
	if !x.discovered(t, order.TaskID, due) {
		t.Fatal("discovery missed the due recovery")
	}
	if acted := tickTask(t, x.Fixture, order.TaskID, due); acted != 1 {
		t.Fatalf("the due tick acted %d times, want 1", acted)
	}
	act := answeredStopAct{kind: want.kind, number: want.number, next: "null"}
	if want.next != 0 {
		act.next = string(core.JSONPayload(due.Add(want.next).UTC().Format(time.RFC3339Nano)))
	}
	x.requireActs(t, order, append(earlier, act)...)
	recovered := storedOrder(t, x.Fixture, order)
	if recovered.State != core.WorkOrderQueued || recovered.RetrySuppressed || recovered.LastAttemptOutcome != "" || recovered.AutomaticRecoveryCount != scheduled.AutomaticRecoveryCount+1 {
		t.Fatalf("recovered order = %+v, want it queued, claimable, and counted once", recovered)
	}
	if !recovered.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("the act left the order scheduled at %s", recovered.NextAutomaticRecoveryAt)
	}
	if !reflect.DeepEqual(recovered.Checkpoint, checkpoint) {
		t.Fatalf("the mechanical recovery changed the question to %+v, want %+v", recovered.Checkpoint, checkpoint)
	}
	before = x.snapshot(t, order.TaskID)
	if acted := tickTask(t, x.Fixture, order.TaskID, due.Add(time.Microsecond)); acted != 0 {
		t.Fatalf("a repeated tick acted %d times", acted)
	}
	x.requireUnchanged(t, "a repeated tick", order.TaskID, before)
	return due
}

// requireHeld requires that the clock neither finds nor changes the order.
func (x *answeredStop) requireHeld(t *testing.T, order core.WorkOrder, at time.Time) {
	t.Helper()
	before := x.snapshot(t, order.TaskID)
	for _, tick := range []time.Time{at, at.Add(time.Hour)} {
		if x.discovered(t, order.TaskID, tick) {
			t.Fatalf("discovery selected order %s while its question waits", order.ID)
		}
		if acted := tickTask(t, x.Fixture, order.TaskID, tick); acted != 0 {
			t.Fatalf("the clock acted %d times on order %s while its question waits", acted, order.ID)
		}
	}
	x.requireUnchanged(t, "the clock", order.TaskID, before)
}

func (x *answeredStop) action(t *testing.T, taskID string, at time.Time) nextaction.NextAction {
	t.Helper()
	action, err := store.ReadNextAction(x.Context, x.Backend, taskID, store.NextActionOptions{Now: at, Capabilities: map[core.Capability]bool{core.CapabilityRecoverWork: true}})
	requireOK(t, err)
	return action
}

func answeredStopQuestion() core.WorkOrderCheckpoint {
	return core.WorkOrderCheckpoint{DecisionRequest: "Which provider should the export use?"}
}

func answeredStopConflict(documentID string) core.WorkOrderCheckpoint {
	return core.WorkOrderCheckpoint{DecisionRequest: "Decide which clause applies.", Class: core.WorkOrderCheckpointClassAuthorityConflict,
		Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: documentID, CitedVersion: 1, StatementOrSectionID: "Section A"}}}
}

func answeredStopHistory(t *testing.T, x *answeredStop) {
	person := store.WithActor(x.Context, answeredStopPerson)
	order := newAggregateOrder(t, x.Fixture)
	stopped := x.ask(t, order, answeredStopConflict("design-"+order.TaskID))
	request := core.NewTaskID()
	first, err := RecoverWorkOrder(person, x.Backend, order.ID, request, time.Hour)
	requireOK(t, err)
	stored := storedOrder(t, x.Fixture, order)
	act := x.requestEvent(t, order, request)
	x.requireAnswered(t, stopped, stored, act)
	if act.Kind != "work_order.redispatched" || !reflect.DeepEqual(first.Checkpoint, stored.Checkpoint) {
		t.Fatalf("the act %s returned %+v, want the stored question %+v", act.Kind, first.Checkpoint, stored.Checkpoint)
	}
	requireResumedQueuedAction(t, x.Backend, x.Context, order.TaskID, order.ID)
	answered := stored.Checkpoint

	// A replay by anyone returns the first answer and writes nothing.
	before := x.snapshot(t, order.TaskID)
	replay, err := RecoverWorkOrder(store.WithActor(x.Context, store.Actor{ID: "user:someone-else", Role: core.ActorHuman}), x.Backend, order.ID, request, time.Hour)
	requireOK(t, err)
	if !reflect.DeepEqual(replay.Checkpoint, answered) {
		t.Fatalf("the replay returned %+v, want the first answer %+v", replay.Checkpoint, answered)
	}
	x.requireUnchanged(t, "a replay", order.TaskID, before)

	// A claim and a renewal keep the answered question for a reader, and the
	// order recovers when that claim is lost.
	claimed, renewed := x.claimAndRenew(t, order)
	if !reflect.DeepEqual(claimed.Checkpoint, answered) || !reflect.DeepEqual(renewed.Checkpoint, answered) || !reflect.DeepEqual(storedOrder(t, x.Fixture, order).Checkpoint, answered) {
		t.Fatalf("claim and renewal questions = %+v and %+v, want %+v", claimed.Checkpoint, renewed.Checkpoint, answered)
	}
	x.requireScheduledThenDue(t, order, renewed.LeaseExpiresAt.Truncate(time.Microsecond).Add(time.Second), answeredStopFirst, answered, nil)

	// Neither a refused act nor a refused claim answers. Nor does a recovery
	// by anyone but a person, or the claim and the renewal after it, so the
	// lost claim of this order stays held.
	machine := newAggregateOrder(t, x.Fixture)
	asked := x.ask(t, machine, answeredStopQuestion())
	before = x.snapshot(t, machine.TaskID)
	if _, err = RedispatchWorkOrder(person, x.Backend, machine.ID, time.Hour); core.RefusalCodeOf(err) != core.OrderNotStaleCode {
		t.Fatalf("redispatch of a stopped order err=%v, want code %s", err, core.OrderNotStaleCode)
	}
	if _, err = x.tryClaim(machine, time.Hour, time.Hour); store.RefusalCode(err) != store.RefusalOperatorCheckpoint {
		t.Fatalf("claim of a stopped order err=%v code=%s, want %s", err, store.RefusalCode(err), store.RefusalOperatorCheckpoint)
	}
	x.requireUnchanged(t, "a refused act", machine.TaskID, before)
	_, err = RecoverWorkOrder(x.Context, x.Backend, machine.ID, core.NewTaskID(), time.Hour)
	requireOK(t, err)
	if got := storedOrder(t, x.Fixture, machine); got.RetrySuppressed || !reflect.DeepEqual(got.Checkpoint, asked.Checkpoint) {
		t.Fatalf("a recovery by the system stored %+v, want the open question %+v", got, asked.Checkpoint)
	}
	_, live := x.claimAndRenew(t, machine)
	lost := live.LeaseExpiresAt.Truncate(time.Microsecond).Add(time.Second)
	tickTask(t, x.Fixture, machine.TaskID, lost)
	if got := storedOrder(t, x.Fixture, machine); got.LastAttemptOutcome != core.WorkOrderOutcomeExpired || !got.NextAutomaticRecoveryAt.IsZero() || !reflect.DeepEqual(got.Checkpoint, asked.Checkpoint) {
		t.Fatalf("the lost claim stored %+v, want the expired order held by its open question %+v", got, asked.Checkpoint)
	}
	x.requireHeld(t, machine, lost.Add(time.Minute))
	x.requireActs(t, machine)

	// A plain or failed release starts a different stop without a question.
	for _, outcome := range []string{core.WorkOrderOutcomeReleased, core.WorkOrderOutcomeChildFailure} {
		other := newAggregateOrder(t, x.Fixture)
		x.answer(t, x.ask(t, other, answeredStopQuestion()))
		got := x.release(t, other, outcome)
		if got.Checkpoint != nil || got.LastAttemptOutcome != outcome || got.LastFailureMessage != "model at capacity" || got.RetrySuppressionReason != "" {
			t.Fatalf("a %s release stored %+v, want its own reason and no question", outcome, got)
		}
		if failed := outcome == core.WorkOrderOutcomeChildFailure; got.RetrySuppressed == failed || got.NextRetryAt.IsZero() == failed || (got.AutomaticRetryCount == 1) != failed {
			t.Fatalf("a %s release stored suppressed=%v next retry %s count %d, want a retry only after a failure", outcome, got.RetrySuppressed, got.NextRetryAt, got.AutomaticRetryCount)
		}
	}
}

// claimAndRenew returns the claimed order and the same order on a longer lease.
func (x *answeredStop) claimAndRenew(t *testing.T, order core.WorkOrder) (core.WorkOrder, core.WorkOrder) {
	t.Helper()
	claimed := x.claim(t, order, time.Minute, time.Hour)
	renewed, err := RenewWorkerClaim(x.Context, x.Backend, order.ID, claimed.ClaimantID, claimed.SessionID, 2*time.Minute)
	requireOK(t, err)
	if !renewed.LeaseExpiresAt.After(claimed.LeaseExpiresAt) {
		t.Fatalf("renewed lease ends at %s, want it after %s", renewed.LeaseExpiresAt, claimed.LeaseExpiresAt)
	}
	return claimed, renewed
}

func answeredStopRedispatch(t *testing.T, x *answeredStop) {
	control := newAggregateOrder(t, x.Fixture)
	x.answer(t, x.ask(t, control, answeredStopQuestion()))
	order := newAggregateOrder(t, x.Fixture)
	stopped := x.ask(t, order, answeredStopQuestion())
	// The retired stale value refuses a redispatch and stays unanswered.
	seedStoredStale(t, x.Fixture, order, false, time.Time{})
	before := x.snapshot(t, order.TaskID)
	if _, err := RedispatchWorkOrder(store.WithActor(x.Context, answeredStopPerson), x.Backend, order.ID, time.Hour); core.RefusalCodeOf(err) != core.OrderNotStaleCode {
		t.Fatalf("redispatch of a stored stale order err=%v, want code %s", err, core.OrderNotStaleCode)
	}
	x.requireUnchanged(t, "the refused redispatch", order.TaskID, before)
	tickTask(t, x.Fixture, order.TaskID, time.Now().UTC().Truncate(time.Microsecond))
	normalized := storedOrder(t, x.Fixture, order)
	if normalized.State != core.WorkOrderQueued || !reflect.DeepEqual(normalized.Checkpoint, stopped.Checkpoint) {
		t.Fatalf("the clock stored %+v, want the queued order with its open question", normalized)
	}

	// The person's recovery of a queued order is recorded as a redispatch.
	request := core.NewTaskID()
	_, err := RecoverWorkOrder(store.WithActor(x.Context, answeredStopPerson), x.Backend, order.ID, request, time.Hour)
	requireOK(t, err)
	act := x.requestEvent(t, order, request)
	if act.Kind != "work_order.redispatched" {
		t.Fatalf("the recovery of a queued order wrote %s, want work_order.redispatched", act.Kind)
	}
	stored := storedOrder(t, x.Fixture, order)
	if stored.Checkpoint.Open() {
		t.Fatalf("the redispatched order kept the open question %+v", stored.Checkpoint)
	}
	x.requireAnswered(t, stopped, stored, act)
}

func answeredStopReplace(t *testing.T, x *answeredStop) {
	order := newAggregateOrder(t, x.Fixture)
	answered := x.answer(t, x.ask(t, order, answeredStopQuestion())).Checkpoint
	due := x.requireScheduledThenDue(t, order, x.expire(t, order, time.Now().UTC().Truncate(time.Microsecond)), answeredStopFirst, answered, nil)
	recovered := x.mechanicalActs(t, order)

	forged := answeredStopQuestion()
	forged.DecisionRequest = "Which region should the export use?"
	fresh := forged
	forged.Answer = &core.WorkOrderCheckpointAnswer{ActorID: answeredStopPerson.ID, At: time.Now().UTC().Truncate(time.Microsecond)}
	stopped := x.ask(t, order, forged)
	if !reflect.DeepEqual(*stopped.Checkpoint, fresh) {
		t.Fatalf("the new release stored %+v, want the fresh question %+v with no answer", *stopped.Checkpoint, fresh)
	}
	events := listEventsOK(t, x.Backend, x.Context, order.TaskID)
	recorded := 0
	for _, event := range events {
		if event.Kind != "work_order.released" {
			continue
		}
		var payload struct {
			Checkpoint map[string]json.RawMessage `json:"checkpoint"`
		}
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if _, marked := payload.Checkpoint["answer"]; marked || len(payload.Checkpoint) == 0 {
			t.Fatalf("release event checkpoint = %v, want the question with no answer", payload.Checkpoint)
		}
		recorded++
	}
	if recorded != 2 {
		t.Fatalf("read %d release events, want 2", recorded)
	}

	held := due.Add(time.Minute)
	x.requireHeld(t, order, held)
	x.requireActs(t, order, recovered...)
	answered = x.answer(t, stopped).Checkpoint
	x.requireScheduledThenDue(t, order, x.expire(t, order, held.Add(time.Hour)), answeredStopFirst, answered, nil)
}

func answeredStopLease(t *testing.T, x *answeredStop) {
	held := newAggregateOrder(t, x.Fixture)
	x.ask(t, held, answeredStopQuestion())
	order := newAggregateOrder(t, x.Fixture)
	answered := x.answer(t, x.ask(t, order, answeredStopConflict("design-"+order.TaskID))).Checkpoint
	claimed := x.claim(t, order, time.Minute, time.Hour)
	first := claimed.LeaseExpiresAt.Truncate(time.Microsecond).Add(time.Second)
	due := x.requireScheduledThenDue(t, order, first, answeredStopFirst, answered, func(scheduled core.WorkOrder) {
		if scheduled.State != core.WorkOrderQueued || scheduled.LastAttemptOutcome != core.WorkOrderOutcomeExpired || !scheduled.RetrySuppressed || scheduled.AutomaticRecoveryCount != 0 {
			t.Fatalf("the expiry stored %+v, want a held expired order with no recovery counted", scheduled)
		}
		if _, err := x.tryClaim(order, time.Minute, time.Hour); store.RefusalCode(err) != store.RefusalLegacyLeaseWait {
			t.Fatalf("claim while the recovery waits err=%v code=%s, want %s and not the answered conflict", err, store.RefusalCode(err), store.RefusalLegacyLeaseWait)
		}
		if action := x.action(t, order.TaskID, first); action.Kind != nextaction.KindRetrying || action.Details.Checkpoint != "" {
			t.Fatalf("next action = %s with question %q, want the scheduled retry", action.Kind, action.Details.Checkpoint)
		}
	})
	x.claim(t, order, 4*time.Hour, 8*time.Hour)
	before := x.snapshot(t, order.TaskID)
	if x.discovered(t, order.TaskID, due.Add(time.Hour)) || tickTask(t, x.Fixture, order.TaskID, due.Add(time.Hour)) != 0 {
		t.Fatal("the clock acted on a live claim")
	}
	x.requireUnchanged(t, "a tick on a live claim", order.TaskID, before)

	x.requireHeld(t, held, due)
	x.requireActs(t, held)
	if action := x.action(t, held.TaskID, due); action.Kind != nextaction.KindAgentQuestion {
		t.Fatalf("next action of the unanswered stop = %s, want the question", action.Kind)
	}
}

func answeredStopTimeout(t *testing.T, x *answeredStop) {
	order := newAggregateOrder(t, x.Fixture)
	answered := x.answer(t, x.ask(t, order, answeredStopQuestion())).Checkpoint
	claimed := x.claim(t, order, time.Hour, time.Minute)
	// The execution limit ends while the lease is still live, so only a clock
	// that applies the timeout before the recovery decision schedules at once.
	first := claimed.ExecutionDeadline.Truncate(time.Microsecond).Add(time.Second)
	if !claimed.LeaseExpiresAt.After(first) {
		t.Fatalf("lease ends at %s, want it live at %s", claimed.LeaseExpiresAt, first)
	}
	timedOut := answeredStopFirst
	timedOut.kind = "work_order.recovered"
	x.requireScheduledThenDue(t, order, first, timedOut, answered, func(scheduled core.WorkOrder) {
		if scheduled.State != core.WorkOrderTimedOut || scheduled.SessionID != "" || scheduled.LastAttemptID != claimed.AttemptID || !reflect.DeepEqual(scheduled.Checkpoint, answered) {
			t.Fatalf("the timeout stored %+v, want the timed-out attempt %s with the answered question", scheduled, claimed.AttemptID)
		}
	})
}

// answeredStopBound repeats the stop until the bound is spent, resets it by a
// person, lets a window end, and turns automatic recovery off.
func answeredStopBound(t *testing.T, x *answeredStop) {
	restore := setAutomaticRecoveryBound(t, x.Backend, x.Context, 2)
	defer restore()
	order := newAggregateOrder(t, x.Fixture)
	answered := x.answer(t, x.ask(t, order, answeredStopQuestion())).Checkpoint
	due := x.requireScheduledThenDue(t, order, x.expire(t, order, time.Now().UTC().Truncate(time.Microsecond)), answeredStopFirst, answered, nil)
	last := answeredStopStep{kind: "work_order.redispatched", number: 2, wait: 5 * time.Minute}
	due = x.requireScheduledThenDue(t, order, x.expire(t, order, due), last, answered, nil)

	spent := x.expire(t, order, due)
	if !x.discovered(t, order.TaskID, spent) {
		t.Fatal("discovery missed the stop past the bound")
	}
	tickTask(t, x.Fixture, order.TaskID, spent)
	stopped := storedOrder(t, x.Fixture, order)
	if stopped.RetrySuppressionReason != core.AutomaticRecoveryExhaustedReason || stopped.AutomaticRecoveryCount != 2 || !stopped.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("the stop past the bound stored %+v, want it exhausted at two recoveries", stopped)
	}
	before := x.snapshot(t, order.TaskID)
	if later := spent.Add(time.Hour); x.discovered(t, order.TaskID, later) || tickTask(t, x.Fixture, order.TaskID, later) != 0 {
		t.Fatal("the clock acted on an exhausted order")
	}
	x.requireUnchanged(t, "a tick after exhaustion", order.TaskID, before)
	exhausted := 0
	for _, act := range automaticOrderActs(t, x.Fixture, order) {
		if act.kind == "work_order.recovery_exhausted" {
			exhausted++
		}
	}
	if exhausted != 1 {
		t.Fatalf("recorded %d exhaustion stops, want 1", exhausted)
	}

	// A person's later recovery resets the count and keeps the first answer.
	_, err := RecoverWorkOrder(store.WithActor(x.Context, store.Actor{ID: "user:someone-else", Role: core.ActorHuman}), x.Backend, order.ID, core.NewTaskID(), time.Hour)
	requireOK(t, err)
	if reset := storedOrder(t, x.Fixture, order); reset.AutomaticRecoveryCount != 0 || !reset.AutomaticRecoveryWindowStartedAt.IsZero() || !reflect.DeepEqual(reset.Checkpoint, answered) {
		t.Fatalf("a person's recovery stored %+v, want a new count and the first answer %+v", reset, answered)
	}
	due = x.requireScheduledThenDue(t, order, x.expire(t, order, spent), answeredStopFirst, answered, nil)
	// The next window counts from one again.
	due = x.requireScheduledThenDue(t, order, x.expire(t, order, due.Add(config.DefaultRecoveryWindow)), answeredStopFirst, answered, nil)

	acts := x.mechanicalActs(t, order)
	if len(acts) != 4 {
		t.Fatalf("read %d mechanical recoveries, want 4", len(acts))
	}
	off := setAutomaticRecoveryBound(t, x.Backend, x.Context, 0)
	idle := x.expire(t, order, due)
	tickTask(t, x.Fixture, order.TaskID, idle)
	if got := storedOrder(t, x.Fixture, order); got.LastAttemptOutcome != core.WorkOrderOutcomeExpired || !got.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("with recovery off the clock stored %+v, want an expired order with no schedule", got)
	}
	x.requireHeld(t, order, idle.Add(time.Minute))
	x.requireActs(t, order, acts...)
	off()
	if !x.discovered(t, order.TaskID, idle.Add(time.Minute)) {
		t.Fatal("discovery missed the stop after recovery was turned on again")
	}
}

func answeredStopRevision(t *testing.T, x *answeredStop) {
	control := newAggregateOrder(t, x.Fixture)
	recovers := x.answer(t, x.ask(t, control, answeredStopQuestion())).Checkpoint
	x.requireScheduledThenDue(t, control, x.expire(t, control, time.Now().UTC().Truncate(time.Microsecond)), answeredStopFirst, recovers, nil)
	fixture := newPlanRevisionFixtureIn(t, x.Backend, x.Context, core.StageImplement, core.PlanNotRequired, false, false)
	answered := x.answer(t, x.ask(t, fixture.order, answeredStopQuestion())).Checkpoint
	fixture.order = x.claim(t, fixture.order, time.Hour, 2*time.Hour)
	fixture.sessionID, fixture.workerID = fixture.order.SessionID, fixture.order.ClaimantID
	_, err := requestPlanRevision(x.Context, x.Backend, fixture.order.TaskID, fixture.order.ID, fixture.workerID, fixture.sessionID, "replan")
	requireOK(t, err)
	if action := x.action(t, fixture.order.TaskID, time.Now().UTC()); action.Kind != nextaction.KindPlanRevision || action.Details.Checkpoint != "" {
		t.Fatalf("next action = %s with question %q, want the plan revision alone", action.Kind, action.Details.Checkpoint)
	}
	_, err = taskops.New(x.Backend).Perform(x.Context, fixture.order.TaskID, taskops.Command{Kind: core.TaskInterventionRedirect, NextStage: core.StageImplement, ProjectStages: true})
	requireOK(t, err)
	if held := storedOrder(t, x.Fixture, fixture.order); held.LastFailureMessage != core.WorkOrderReleaseReasonPlanRevisionRequested || !reflect.DeepEqual(held.Checkpoint, answered) {
		t.Fatalf("the revision release stored %+v, want its own reason beside the answered question", held)
	}
	// The release's attempt holds the order, and a later plain release of the
	// same order is scheduled.
	requirePlanRevisionReleaseHeld(t, x.Backend, x.Context, fixture)
}

// answeredStopAuthority keeps the two ways out of an authority conflict apart:
// confirmed documents recover an unanswered one, and a person's answer leaves
// nothing for them to recover.
func answeredStopAuthority(t *testing.T, x *answeredStop) {
	design, initial, err := x.Backend.CreateSystemDesign(x.Context, core.SystemDesign{ID: "answered-stop-" + core.NewTaskID(), Title: "Answered stop", Category: "Component design"}, core.SystemDesignVersion{Content: designContent("initial"), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = x.Backend.ConfirmSystemDesignVersion(x.Context, design.ID, initial.Version)
	requireOK(t, err)
	confirmed, person := newAggregateOrder(t, x.Fixture), newAggregateOrder(t, x.Fixture)
	stopped := x.ask(t, confirmed, answeredStopConflict(design.ID))
	answered := x.answer(t, x.ask(t, person, answeredStopConflict(design.ID))).Checkpoint
	at := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	revision, err := x.Backend.ProposeSystemDesignVersion(x.Context, core.SystemDesignVersion{DocumentID: design.ID, Content: designContent("revised"), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = x.Backend.ConfirmSystemDesignVersion(x.Context, design.ID, revision.Version)
	requireOK(t, err)
	if !x.discovered(t, confirmed.TaskID, at) || x.discovered(t, person.TaskID, at) {
		t.Fatal("discovery must select the unanswered conflict and not the answered one")
	}
	if acted := tickTask(t, x.Fixture, confirmed.TaskID, at); acted != 1 {
		t.Fatalf("the confirmation tick acted %d times, want 1", acted)
	}
	recovered := storedOrder(t, x.Fixture, confirmed)
	if recovered.Checkpoint != nil || recovered.LastAttemptOutcome != "" || recovered.AutomaticRecoveryCount != stopped.AutomaticRecoveryCount || !recovered.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("the confirmation stored %+v, want the conflict cleared and nothing counted", recovered)
	}
	x.requireActs(t, confirmed, answeredStopAct{kind: "work_order.recovered"})

	// A conflict with the current version has nothing newer to recover it.
	waiting := newAggregateOrder(t, x.Fixture)
	conflict := answeredStopConflict(design.ID)
	conflict.Citations[0].CitedVersion = revision.Version
	x.ask(t, waiting, conflict)
	before := x.snapshot(t, waiting.TaskID)
	if acted := tickTask(t, x.Fixture, waiting.TaskID, at); acted != 0 {
		t.Fatalf("the clock recovered an unresolved conflict %d times", acted)
	}
	x.requireUnchanged(t, "a tick on an unresolved conflict", waiting.TaskID, before)

	before = x.snapshot(t, person.TaskID)
	if acted := tickTask(t, x.Fixture, person.TaskID, at); acted != 0 {
		t.Fatalf("the confirmation recovered an answered conflict %d times", acted)
	}
	x.requireUnchanged(t, "the confirmation", person.TaskID, before)
	x.requireScheduledThenDue(t, person, x.expire(t, person, at), answeredStopFirst, answered, nil)
}

// answeredStopRoundCase is one two-seat round. Seat A asked a question and
// seat B stopped with none.
type answeredStopRoundCase struct {
	taskID string
	a, b   core.WorkOrder
}

func (x *answeredStop) roundWithQuestion(t *testing.T) answeredStopRoundCase {
	t.Helper()
	task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, x.Backend.CreateTask(x.Context, task))
	jobs, orders := reviewRound(task.ID, 1)
	requireOK(t, CreateReviewRound(x.Context, x.Backend, task.ID, jobs, orders))
	return answeredStopRoundCase{taskID: task.ID, a: x.ask(t, orders[0], answeredStopQuestion()), b: x.release(t, orders[1], core.WorkOrderOutcomeReleased)}
}

// eligibleSeats reads the round as the review sweep does and names the seats
// that an in-place recovery would take.
func (x *answeredStop) eligibleSeats(t *testing.T, taskID string) []string {
	t.Helper()
	task, err := x.Backend.GetTask(x.Context, taskID)
	requireOK(t, err)
	orders, err := x.Backend.ListWorkOrdersForTasks(x.Context, []string{taskID})
	requireOK(t, err)
	events, err := x.Backend.ListAutomaticReviewEvents(x.Context, []string{taskID})
	requireOK(t, err)
	recovery := store.InterruptedReviewRecoveryNeeded(task, store.CurrentReviewOrders(orders, events[taskID]), events[taskID])
	if recovery == nil {
		return nil
	}
	return orderIDs(recovery.EligibleOrders)
}

// answerRound recovers the round as the person and requires the mark on seat
// A alone, because seat B asked nothing.
func (x *answeredStop) answerRound(t *testing.T, c answeredStopRoundCase) core.WorkOrder {
	t.Helper()
	request := store.InterruptedReviewRecoveryRequest{TaskID: c.taskID, RequestID: core.NewTaskID(), Round: 1}
	person := store.WithActor(x.Context, answeredStopPerson)
	result, err := RecoverInterruptedReviewRound(person, x.Backend, request, time.Hour)
	requireOK(t, err)
	var act core.Event
	for _, event := range listEventsOK(t, x.Backend, x.Context, c.taskID) {
		if event.Kind == "review.seat_recovered" && event.JobID == c.a.JobID {
			act = event
		}
	}
	a := storedOrder(t, x.Fixture, c.a)
	x.requireAnswered(t, c.a, a, act)
	if b := storedOrder(t, x.Fixture, c.b); b.Checkpoint != nil || b.RetrySuppressed || a.RetrySuppressed {
		t.Fatalf("the round recovery stored seats %+v and %+v, want both claimable and one question", a, b)
	}
	before := x.snapshot(t, c.taskID)
	replay, err := RecoverInterruptedReviewRound(person, x.Backend, request, time.Hour)
	requireOK(t, err)
	if len(result.RecoveredOrders) != 2 || len(replay.RecoveredOrders) != 2 || !reflect.DeepEqual(result.RecoveredOrders[0].Checkpoint, a.Checkpoint) || !reflect.DeepEqual(replay.RecoveredOrders[0].Checkpoint, a.Checkpoint) {
		t.Fatalf("the act and its replay returned %+v and %+v, want the stored answer %+v", result.RecoveredOrders, replay.RecoveredOrders, a.Checkpoint)
	}
	x.requireUnchanged(t, "a replay", c.taskID, before)
	return a
}

func (x *answeredStop) sweep(t *testing.T, sweep ReviewSweepFunc, at time.Time) int {
	t.Helper()
	requireReviewSweep(t, sweep)
	policy := config.RecoveryPolicy{AutomaticRecoveries: 2, Window: config.DefaultRecoveryWindow, WindowText: config.DefaultRecoveryWindowText}
	acted, err := sweep(x.Context, x.Backend, automaticReviewSweepConfig(x.Workspace, policy), automaticSweepHead, at)
	requireOK(t, err)
	return acted
}

// requireRoundsNotDiscovered requires that the order clock's list holds the
// plain release of an implementation order and none of the review rounds.
func (x *answeredStop) requireRoundsNotDiscovered(t *testing.T, at time.Time, taskIDs ...string) {
	t.Helper()
	listed := x.release(t, newAggregateOrder(t, x.Fixture), core.WorkOrderOutcomeReleased)
	if !x.discovered(t, listed.TaskID, at) {
		t.Fatal("discovery missed the plain release of an implementation order")
	}
	for _, taskID := range taskIDs {
		if x.discovered(t, taskID, at) {
			t.Fatalf("the order clock selected review round task %s", taskID)
		}
	}
}

func (x *answeredStop) requireRoundActs(t *testing.T, taskID string, want int) {
	t.Helper()
	if got := len(automaticRoundEvents(t, x.Backend, x.Context, taskID, "review.round_recovered")); got != want {
		t.Fatalf("task %s has %d automatic round recoveries, want %d", taskID, got, want)
	}
}

func answeredStopRound(t *testing.T, x *answeredStop, sweep ReviewSweepFunc) {
	c := x.roundWithQuestion(t)
	a := x.answerRound(t, c)
	// Seat B stops again by itself, under a live lease, with no question.
	b := x.release(t, c.b, core.WorkOrderOutcomeReleased)
	if !b.RetrySuppressed || b.Checkpoint != nil {
		t.Fatalf("seat B stored %+v, want a plain release", b)
	}
	at := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	if eligible := x.eligibleSeats(t, c.taskID); !slices.Equal(eligible, []string{b.ID}) {
		t.Fatalf("eligible seats = %v, want seat B %s alone", eligible, b.ID)
	}
	// A plain release of a review seat belongs to the round sweep, so the
	// order clock's list never holds the task.
	x.requireRoundsNotDiscovered(t, at, c.taskID)
	x.requireRoundActs(t, c.taskID, 0)
	if acted := x.sweep(t, sweep, at); acted != 1 {
		t.Fatalf("the sweep acted %d times, want 1", acted)
	}
	x.requireRoundActs(t, c.taskID, 1)
	if got := storedOrder(t, x.Fixture, b); got.RetrySuppressed || got.LastAttemptOutcome != "" || got.RedispatchCount != b.RedispatchCount+1 {
		t.Fatalf("the sweep stored seat B %+v, want it claimable", got)
	}
	if got := storedOrder(t, x.Fixture, a); !reflect.DeepEqual(got, a) {
		t.Fatalf("the sweep changed seat A to %+v, want %+v", got, a)
	}
	if acted := x.sweep(t, sweep, at.Add(time.Hour)); acted != 0 {
		t.Fatalf("a second sweep acted %d times", acted)
	}
	x.requireRoundActs(t, c.taskID, 1)
}

func answeredStopRoundGuard(t *testing.T, x *answeredStop, sweep ReviewSweepFunc) {
	held, control := x.roundWithQuestion(t), x.roundWithQuestion(t)
	x.answerRound(t, control)
	x.release(t, control.b, core.WorkOrderOutcomeReleased)
	if eligible := x.eligibleSeats(t, held.taskID); !slices.Equal(eligible, []string{held.a.ID, held.b.ID}) {
		t.Fatalf("eligible seats of the unanswered round = %v, want both seats", eligible)
	}
	at := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	x.requireRoundsNotDiscovered(t, at, held.taskID, control.taskID)
	before := x.snapshot(t, held.taskID)
	for i, want := range []int{1, 0} {
		if acted := x.sweep(t, sweep, at.Add(time.Duration(i)*time.Hour)); acted != want {
			t.Fatalf("sweep %d acted %d times, want %d", i+1, acted, want)
		}
		x.requireRoundActs(t, control.taskID, 1)
		x.requireRoundActs(t, held.taskID, 0)
	}
	// The store decides again, so a sweep that read the round before the
	// question arrived changes nothing.
	_, err := RecoverInterruptedReviewRound(store.WithActor(x.Context, store.AutomaticReviewActor(held.taskID)), x.Backend,
		store.InterruptedReviewRecoveryRequest{TaskID: held.taskID, RequestID: core.NewTaskID(), Round: 1, Automatic: true}, time.Hour)
	if !errors.Is(err, store.ErrReviewRetryConflict) {
		t.Fatalf("an automatic recovery of the unanswered round err=%v, want a conflict", err)
	}
	x.requireUnchanged(t, "the sweeps", held.taskID, before)

	// The answer alone releases the round.
	x.answerRound(t, held)
	x.release(t, held.b, core.WorkOrderOutcomeReleased)
	if acted := x.sweep(t, sweep, at.Add(2*time.Hour)); acted != 1 {
		t.Fatalf("the sweep after the answer acted %d times, want 1", acted)
	}
	x.requireRoundActs(t, held.taskID, 1)
}
