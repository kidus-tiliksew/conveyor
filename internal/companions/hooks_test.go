package companions

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// scriptedStore answers the task and order reads the hooks make from
// scripted values, so each case sets the state before and after a write.
type scriptedStore struct {
	store.Backend
	task    core.Task
	orders  []core.WorkOrder
	stored  []core.WorkOrder
	readErr error
}

// ListTaskWorkOrdersStored answers the persisted states: stored when set,
// otherwise the same orders the projected read answers.
func (s *scriptedStore) ListTaskWorkOrdersStored(context.Context, string) ([]core.WorkOrder, error) {
	if s.stored != nil {
		return append([]core.WorkOrder(nil), s.stored...), s.readErr
	}
	return append([]core.WorkOrder(nil), s.orders...), s.readErr
}

func (s *scriptedStore) GetTask(context.Context, string) (core.Task, error) { return s.task, s.readErr }
func (s *scriptedStore) GetWorkOrder(_ context.Context, id string) (core.WorkOrder, error) {
	for _, order := range s.orders {
		if order.ID == id {
			return order, s.readErr
		}
	}
	return core.WorkOrder{}, store.ErrNotFound
}
func (s *scriptedStore) ListTaskWorkOrders(context.Context, string) ([]core.WorkOrder, error) {
	return append([]core.WorkOrder(nil), s.orders...), s.readErr
}

func hookFixture(t *testing.T) (fixture, *scriptedStore, *Hooks, store.IssuedCompanionConnection) {
	t.Helper()
	f := newFixture(t)
	connection := f.create(t, "Feed", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventWorkOrderClaimable, store.CompanionEventGateResolved}})
	scripted := &scriptedStore{Backend: f.st}
	hooks := &Hooks{Emitter: &Emitter{Store: f.st}, Store: scripted}
	return f, scripted, hooks, connection
}

func feed(t *testing.T, f fixture, companionID string) []store.CompanionEvent {
	t.Helper()
	page, err := f.st.ListCompanionEvents(f.opCtx, "alpha", companionID, "", 200)
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

func queuedOrder(id, task string, stage core.Stage) core.WorkOrder {
	return core.WorkOrder{ID: id, TaskID: task, JobID: id, Stage: stage, State: core.WorkOrderQueued}
}

// TestOrdersCommittedClaimable proves the explicit emission points: a
// claimable new or released order records one IDs-only event, a repeat of
// the same source records nothing, and an order that is not claimable
// (claimed, suppressed, or blocked) records nothing.
func TestOrdersCommittedClaimable(t *testing.T) {
	f, scripted, hooks, connection := hookFixture(t)
	scripted.task = core.Task{ID: "task-1", Workspace: "alpha"}
	suppressed := queuedOrder("o-suppressed", "task-1", core.StageImplement)
	suppressed.RetrySuppressed = true
	blocked := queuedOrder("o-blocked", "task-1", core.StageImplement)
	blocked.QueueBlockedAt = time.Now()
	claimed := queuedOrder("o-claimed", "task-1", core.StageImplement)
	claimed.State = core.WorkOrderClaimed
	scripted.orders = []core.WorkOrder{queuedOrder("o-spec", "task-1", core.StageSpec), suppressed, blocked, claimed}
	ids := []string{"o-spec", "o-suppressed", "o-blocked", "o-claimed", "o-missing"}
	hooks.OrdersCommitted(f.opCtx, "task-1", ids, SourceCreated)
	hooks.OrdersCommitted(f.opCtx, "task-1", ids, SourceCreated)
	events := feed(t, f, connection.ID)
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	event := events[0]
	if event.EventID != ClaimableEventID("o-spec", SourceCreated) || event.EventType != store.CompanionEventWorkOrderClaimable ||
		!reflect.DeepEqual(event.Payload, store.CompanionEventPayload{TaskID: "task-1", WorkOrderID: "o-spec", Stage: "spec", ActorType: "system"}) {
		t.Fatalf("event = %+v", event)
	}
	// A release of a later attempt is a new source occurrence.
	hooks.OrdersCommitted(f.opCtx, "task-1", []string{"o-spec"}, "attempt-2")
	if got := len(feed(t, f, connection.ID)); got != 2 {
		t.Fatalf("a new release recorded %d events in total, want 2", got)
	}
	// A failed read records nothing and does not panic; nil hooks do nothing.
	scripted.readErr = errors.New("read failed")
	hooks.OrdersCommitted(f.opCtx, "task-1", []string{"o-spec"}, "attempt-3")
	var none *Hooks
	none.OrdersCommitted(f.opCtx, "task-1", []string{"o-spec"}, "attempt-4")
	if got := len(feed(t, f, connection.ID)); got != 2 {
		t.Fatalf("a failed read recorded an event: %d", got)
	}
}

// TestWatchGateAndClock proves the command-plane points: gate.resolved only
// when a committed write moved the task out of an open gate, named by the
// committed source event; work_order.claimable at the clock only for an
// order that became claimable and whose job the write committed an event
// for; nothing after a failed write or at an unlisted point.
func TestWatchGateAndClock(t *testing.T) {
	f, scripted, hooks, connection := hookFixture(t)
	gateTask := core.Task{ID: "task-g", Workspace: "alpha", State: core.TaskAwaiting, NextStage: core.StageImplement}
	write := func(point string, before, after core.Task, ordersAfter []core.WorkOrder, committed []core.Event, writeErr error) {
		t.Helper()
		scripted.task = before
		ctx, done := hooks.Watch(f.opCtx, point, before.ID)
		for _, event := range committed {
			store.NoteCommittedTaskEvent(ctx, event)
		}
		scripted.task = after
		if ordersAfter != nil {
			scripted.orders = ordersAfter
		}
		done(writeErr)
	}
	approved := gateTask
	approved.State = core.TaskQueued
	// A failed write records nothing.
	write(PointGate, gateTask, approved, nil, []core.Event{{TaskID: "task-g", ID: 41, Kind: "task.state_changed"}}, errors.New("rolled back"))
	// A write that leaves the gate open records nothing.
	write(PointGate, gateTask, gateTask, nil, []core.Event{{TaskID: "task-g", ID: 42, Kind: "task.note"}}, nil)
	// A task with no open gate records nothing.
	write(PointGate, approved, approved, nil, []core.Event{{TaskID: "task-g", ID: 43, Kind: "task.state_changed"}}, nil)
	// The approval closes the gate.
	write(PointGate, gateTask, approved, nil, []core.Event{{TaskID: "task-g", ID: 44, Kind: "task.state_changed", ActorRole: core.ActorUser}}, nil)
	// An unlisted point records nothing.
	write("assignment", gateTask, approved, nil, []core.Event{{TaskID: "task-g", ID: 45, Kind: "task.state_changed"}}, nil)
	events := feed(t, f, connection.ID)
	if len(events) != 1 || events[0].EventID != GateResolvedEventID("task-g", 44) || events[0].EventType != store.CompanionEventGateResolved ||
		events[0].Payload.TaskID != "task-g" || events[0].Payload.ActorType != string(core.ActorUser) || events[0].Payload.Stage != "implement" {
		t.Fatalf("gate events = %+v", events)
	}

	clockTask := core.Task{ID: "task-c", Workspace: "alpha", State: core.TaskRunning}
	backoff := queuedOrder("o-retry", "task-c", core.StageImplement)
	backoff.NextRetryAt = time.Now().Add(time.Hour)
	untouched := queuedOrder("o-untouched", "task-c", core.StageReview)
	untouched.State = core.WorkOrderClaimed
	scripted.orders = []core.WorkOrder{backoff, untouched}
	due := backoff
	due.NextRetryAt = time.Time{}
	untouchedNow := untouched
	untouchedNow.State = core.WorkOrderQueued
	write(PointClock, clockTask, clockTask, []core.WorkOrder{due, untouchedNow}, []core.Event{{TaskID: "task-c", ID: 51, JobID: "o-retry", Kind: "work_order.retry_due"}}, nil)
	events = feed(t, f, connection.ID)
	if len(events) != 2 || events[1].EventID != ClaimableEventID("o-retry", "51") {
		t.Fatalf("clock events = %+v", events)
	}
	// A lapsed lease that the projected read already shows as queued, with
	// its execution deadline still ahead, becomes claimable when the clock
	// write persists the expiry: the before read takes the stored state.
	lapsed := queuedOrder("o-lapsed", "task-c", core.StageImplement)
	lapsed.State, lapsed.LeaseExpiresAt, lapsed.ExecutionDeadline = core.WorkOrderClaimed, time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	projected := queuedOrder("o-lapsed", "task-c", core.StageImplement)
	scripted.stored = []core.WorkOrder{lapsed}
	scripted.orders = []core.WorkOrder{projected}
	write(PointClock, clockTask, clockTask, []core.WorkOrder{projected}, []core.Event{{TaskID: "task-c", ID: 61, JobID: "o-lapsed", Kind: "work_order.expired"}}, nil)
	scripted.stored = nil
	events = feed(t, f, connection.ID)
	if len(events) != 3 || events[2].EventID != ClaimableEventID("o-lapsed", "61") {
		t.Fatalf("an expired lease recorded %+v", events)
	}
	// The same committed source again records nothing new.
	scripted.orders = []core.WorkOrder{backoff, untouched}
	write(PointClock, clockTask, clockTask, []core.WorkOrder{due, untouchedNow}, []core.Event{{TaskID: "task-c", ID: 51, JobID: "o-retry", Kind: "work_order.retry_due"}}, nil)
	if got := len(feed(t, f, connection.ID)); got != 3 {
		t.Fatalf("a repeated source recorded %d events in total", got)
	}
}
