package companions

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// scriptedStore answers the task and order reads the hooks make from
// scripted values, so each case sets the state before and after a write.
type scriptedStore struct {
	store.Backend
	task   core.Task
	orders []core.WorkOrder
	stored []core.WorkOrder
	// events are the task's stored events, which the gate point reads
	// after the write; eventErr fails that read.
	events   []core.Event
	eventErr error
	readErr  error
	// storedErr and listErr fail only the stored-order read and only the
	// projected-order read; storedReads and listReads count those reads.
	storedErr, listErr     error
	storedReads, listReads int
}

// ReadTaskEventWindow answers the newest events of the query's kind, at
// most Limit, in ascending order.
func (s *scriptedStore) ReadTaskEventWindow(_ context.Context, query store.TaskEventWindowQuery) (store.TaskEventWindow, error) {
	var matched []core.Event
	for _, event := range s.events {
		if query.Kind == "" || event.Kind == query.Kind {
			matched = append(matched, event)
		}
	}
	if query.Limit > 0 && len(matched) > query.Limit {
		matched = matched[len(matched)-query.Limit:]
	}
	return store.TaskEventWindow{Events: matched}, s.eventErr
}

func (s *scriptedStore) ListEvents(context.Context, string) ([]core.Event, error) {
	return append([]core.Event(nil), s.events...), s.eventErr
}

// stateChange is a committed task.state_changed event.
func stateChange(id int64, from, to core.TaskState, role core.ActorRole) core.Event {
	return core.Event{TaskID: "task-g", ID: id, Kind: TaskStateChangedEvent, ActorRole: role, Payload: core.JSONPayload(map[string]any{"from": from, "to": to, "command": "fixture"})}
}

// ListTaskWorkOrdersStored answers the persisted states: stored when set,
// otherwise the same orders the projected read answers.
func (s *scriptedStore) ListTaskWorkOrdersStored(context.Context, string) ([]core.WorkOrder, error) {
	s.storedReads++
	if s.storedErr != nil {
		return nil, s.storedErr
	}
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
	s.listReads++
	if s.listErr != nil {
		return nil, s.listErr
	}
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
			scripted.events = append(scripted.events, event)
		}
		scripted.task = after
		if ordersAfter != nil {
			scripted.orders = ordersAfter
		}
		done(writeErr)
	}
	approved := gateTask
	approved.State = core.TaskQueued
	running := gateTask
	running.State = core.TaskRunning
	// A failed write records nothing.
	write(PointGate, gateTask, approved, nil, []core.Event{stateChange(41, core.TaskAwaiting, core.TaskQueued, core.ActorUser)}, errors.New("rolled back"))
	// A write that moves no state, or opens a gate, records nothing.
	write(PointGate, gateTask, gateTask, nil, []core.Event{{TaskID: "task-g", ID: 42, Kind: "task.note"}}, nil)
	write(PointGate, running, gateTask, nil, []core.Event{stateChange(43, core.TaskRunning, core.TaskAwaiting, core.ActorSystem)}, nil)
	// A move that stays in awaiting_human (the bounce limit) leaves the gate
	// open and records nothing.
	write(PointGate, gateTask, gateTask, nil, []core.Event{stateChange(46, core.TaskAwaiting, core.TaskAwaiting, core.ActorSystem)}, nil)
	// The approval closes the gate.
	write(PointGate, gateTask, approved, nil, []core.Event{stateChange(44, core.TaskAwaiting, core.TaskQueued, core.ActorUser)}, nil)
	// An unlisted point records nothing.
	write("assignment", gateTask, approved, nil, []core.Event{stateChange(45, core.TaskAwaiting, core.TaskQueued, core.ActorUser)}, nil)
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

// TestWatchGateCancelRacesGateOpening is the controlled interleaving of the
// review finding. The cancel's watch reads the task as running; a plan
// submission then opens the gate and commits first; the cancel takes the
// lock, reads awaiting_human, and commits the move out of it. The watch
// records gate.resolved from that committed transition, named by the
// cancel's own event and without a guessed stage. Each step runs in a fixed
// order, so the test has no timing race.
func TestWatchGateCancelRacesGateOpening(t *testing.T) {
	f, scripted, hooks, connection := hookFixture(t)
	scripted.task = core.Task{ID: "task-g", Workspace: "alpha", State: core.TaskRunning, NextStage: core.StageSpec}
	// 1. The cancel's watch starts and reads running.
	ctx, done := hooks.Watch(f.opCtx, PointGate, "task-g")
	// 2. The plan submission opens the gate in its own write, outside the
	// cancel's watch.
	scripted.events = append(scripted.events, stateChange(70, core.TaskRunning, core.TaskAwaiting, core.ActorAgent))
	scripted.task.State = core.TaskAwaiting
	// 3. The cancel commits the move out of the open gate.
	cancel := stateChange(71, core.TaskAwaiting, core.TaskClosed, core.ActorUser)
	store.NoteCommittedTaskEvent(ctx, core.Event{TaskID: "task-g", ID: 72, Kind: "task.cancelled", ActorRole: core.ActorUser})
	store.NoteCommittedTaskEvent(ctx, cancel)
	scripted.events = append(scripted.events, cancel)
	scripted.task.State = core.TaskClosed
	// 4. The write returns.
	done(nil)
	events := feed(t, f, connection.ID)
	if len(events) != 1 || events[0].EventID != GateResolvedEventID("task-g", 71) || events[0].Payload.TaskID != "task-g" ||
		events[0].Payload.ActorType != string(core.ActorUser) || events[0].Payload.Stage != "" {
		t.Fatalf("a cancel that closed a gate opened after its pre-read recorded %+v", events)
	}
	// The same callback again records nothing new.
	ctx, done = hooks.Watch(f.opCtx, PointGate, "task-g")
	store.NoteCommittedTaskEvent(ctx, cancel)
	done(nil)
	if got := len(feed(t, f, connection.ID)); got != 1 {
		t.Fatalf("a repeated source recorded %d events", got)
	}
}

// TestWatchGateTransitionReads proves the committed-transition read: a
// transition pushed out of the newest-first window by later writes is still
// found through the full read, and a failed read records nothing.
func TestWatchGateTransitionReads(t *testing.T) {
	f, scripted, hooks, connection := hookFixture(t)
	scripted.task = core.Task{ID: "task-g", Workspace: "alpha", State: core.TaskAwaiting, NextStage: core.StageImplement}
	ctx, done := hooks.Watch(f.opCtx, PointGate, "task-g")
	closing := stateChange(80, core.TaskAwaiting, core.TaskQueued, core.ActorUser)
	store.NoteCommittedTaskEvent(ctx, closing)
	scripted.events = append(scripted.events, closing)
	for i := range gateTransitionWindow + 5 {
		scripted.events = append(scripted.events, stateChange(int64(100+i), core.TaskQueued, core.TaskRunning, core.ActorSystem))
	}
	done(nil)
	events := feed(t, f, connection.ID)
	if len(events) != 1 || events[0].EventID != GateResolvedEventID("task-g", 80) || events[0].Payload.Stage != "implement" {
		t.Fatalf("a transition outside the window recorded %+v", events)
	}
	scripted.eventErr = errors.New("event read failed")
	ctx, done = hooks.Watch(f.opCtx, PointGate, "task-g")
	failing := stateChange(90, core.TaskAwaiting, core.TaskQueued, core.ActorUser)
	store.NoteCommittedTaskEvent(ctx, failing)
	scripted.events = append(scripted.events, failing)
	done(nil)
	if got := len(feed(t, f, connection.ID)); got != 1 {
		t.Fatalf("a failed transition read recorded an event: %d", got)
	}
}

// stalePreRead answers the watch's pre-read with the state a task had before
// a concurrent write opened its gate; every other read is the real backend.
type stalePreRead struct {
	store.Backend
	stale map[string]core.TaskState
}

func (s *stalePreRead) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := s.Backend.GetTask(ctx, id)
	if state, ok := s.stale[id]; ok && err == nil {
		delete(s.stale, id)
		task.State = state
	}
	return task, err
}

// TestCancelThroughPlaneRecordsGateResolved runs Plane.Cancel on the
// volatile backend with the Companion watch installed. The watch's pre-read
// answers running, as it does when a plan submission opens the gate after
// that read; the cancellation commits the move out of awaiting_human, and
// gate.resolved is recorded under the cancellation's committed state-change
// event. Cancelling a task with no open gate records nothing.
func TestCancelThroughPlaneRecordsGateResolved(t *testing.T) {
	f := newFixture(t)
	connection := f.create(t, "Gates", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	newTask := func(id string, state core.TaskState) {
		t.Helper()
		task := core.Task{ID: id, Workspace: "alpha", Repo: "app", Title: id, Body: "fixture", BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		if err := f.st.CreateTask(f.opCtx, task); err != nil {
			t.Fatal(err)
		}
	}
	newTask("gated", core.TaskAwaiting)
	newTask("ungated", core.TaskRunning)
	reads := &stalePreRead{Backend: f.st, stale: map[string]core.TaskState{"gated": core.TaskRunning}}
	hooks := &Hooks{Emitter: &Emitter{Store: f.st}, Store: reads}
	taskops.InstallCompanionWatch(hooks.Watch)
	t.Cleanup(func() { taskops.InstallCompanionWatch(nil) })
	for _, id := range []string{"gated", "ungated"} {
		if _, err := taskops.New(f.st).Cancel(f.opCtx, core.Intervention{TaskID: id, Action: core.InterventionCancel, ReasonCode: "obsolete"}); err != nil {
			t.Fatalf("cancel %s: %v", id, err)
		}
	}
	events, err := f.st.ListEvents(f.opCtx, "gated")
	if err != nil {
		t.Fatal(err)
	}
	var source int64
	for _, event := range events {
		if event.Kind == TaskStateChangedEvent {
			source = event.ID
		}
	}
	feedEvents := feed(t, f, connection.ID)
	if source == 0 || len(feedEvents) != 1 || feedEvents[0].EventID != GateResolvedEventID("gated", source) || feedEvents[0].Payload.TaskID != "gated" {
		t.Fatalf("gate events = %+v, want one for state change %d", feedEvents, source)
	}
}

// TestWatchReadFailuresRecordNothing injects a backend error into the reads
// of the clock point (the stored orders before the write and the projected
// orders after it) and into the gate point's workspace read after a failed
// pre-read: each records nothing and raises nothing into the write.
func TestWatchReadFailuresRecordNothing(t *testing.T) {
	f, scripted, hooks, connection := hookFixture(t)
	clockTask := core.Task{ID: "task-c", Workspace: "alpha", State: core.TaskRunning}
	due := queuedOrder("o-due", "task-c", core.StageImplement)
	backoff := due
	backoff.NextRetryAt = time.Now().Add(time.Hour)
	// A failed task read before the write: the watch installs nothing.
	scripted.task, scripted.orders, scripted.readErr = clockTask, []core.WorkOrder{backoff}, errors.New("task read failed")
	ctx, done := hooks.Watch(f.opCtx, PointClock, "task-c")
	store.NoteCommittedTaskEvent(ctx, core.Event{TaskID: "task-c", ID: 90, JobID: "o-due", Kind: "work_order.retry_due"})
	scripted.readErr, scripted.orders = nil, []core.WorkOrder{due}
	done(nil)
	// A failed stored-order read before the write, with the task read
	// succeeding: the watch reaches that read and installs nothing.
	scripted.orders, scripted.storedErr = []core.WorkOrder{backoff}, errors.New("stored order read failed")
	reads := scripted.storedReads
	ctx, done = hooks.Watch(f.opCtx, PointClock, "task-c")
	store.NoteCommittedTaskEvent(ctx, core.Event{TaskID: "task-c", ID: 91, JobID: "o-due", Kind: "work_order.retry_due"})
	scripted.storedErr, scripted.orders = nil, []core.WorkOrder{due}
	done(nil)
	if scripted.storedReads != reads+1 {
		t.Fatalf("the stored-order read ran %d times, want once", scripted.storedReads-reads)
	}
	// A failed projected-order read after the write: nothing is recorded.
	scripted.orders = []core.WorkOrder{backoff}
	reads = scripted.listReads
	ctx, done = hooks.Watch(f.opCtx, PointClock, "task-c")
	store.NoteCommittedTaskEvent(ctx, core.Event{TaskID: "task-c", ID: 92, JobID: "o-due", Kind: "work_order.retry_due"})
	scripted.orders, scripted.listErr = []core.WorkOrder{due}, errors.New("order read failed")
	done(nil)
	scripted.listErr = nil
	if scripted.listReads != reads+1 {
		t.Fatalf("the projected-order read ran %d times, want once", scripted.listReads-reads)
	}
	// The gate point after a failed pre-read reads the workspace after the
	// write; that read failing records nothing.
	scripted.readErr = errors.New("task read failed")
	ctx, done = hooks.Watch(f.opCtx, PointGate, "task-g")
	closing := stateChange(93, core.TaskAwaiting, core.TaskQueued, core.ActorUser)
	store.NoteCommittedTaskEvent(ctx, closing)
	scripted.events = append(scripted.events, closing)
	done(nil)
	if events := feed(t, f, connection.ID); len(events) != 0 {
		t.Fatalf("failed reads recorded %+v", events)
	}
}

// TestWatchAssignmentClaimable proves the assignment point
// (component-companions invariants 7, 8, and 10): after an assignment to a
// connection commits, each queued order of the task that the connection may
// claim records one IDs-only work_order.claimable named by the order and the
// committed set event. The claim's own refusals decide from the stored task,
// its orders, and its events, never from projected order fields: an order a
// same-stage successor or a later stage supersedes, an order outside the
// connection's stages, a suppressed, blocked, backed-off, claimed, or
// conflicting order, an unmerged dependency, a pending plan-revision
// decision, an unavailable connection, a member assignment, a task
// reassigned before the read, a rolled-back try, a failed write, and a
// failed read record nothing, and a repeated callback records nothing twice.
// A later assignment is a new occurrence.
func TestWatchAssignmentClaimable(t *testing.T) {
	f, scripted, hooks, connection := hookFixture(t)
	assignee := &core.TaskAssignee{CompanionID: connection.ID, Name: "Feed", CompanionStages: []string{"plan", "implement"}}
	base := time.Now().UTC().Add(-time.Hour)
	at := func(order core.WorkOrder, minutes int) core.WorkOrder {
		order.CreatedAt = base.Add(time.Duration(minutes) * time.Minute)
		return order
	}
	// The eligible order is the newest implement order. The older spec and
	// implement orders are superseded as the claim's recovery refusal reads
	// them, and the review order is outside the connection's stages. No
	// order carries a projected refusal field.
	eligible := at(queuedOrder("o-impl", "task-a", core.StageImplement), 5)
	baseOrders := []core.WorkOrder{at(queuedOrder("o-spec-old", "task-a", core.StageSpec), 0), at(queuedOrder("o-impl-old", "task-a", core.StageImplement), 1), eligible, at(queuedOrder("o-review", "task-a", core.StageReview), 6)}
	scripted.orders = append([]core.WorkOrder(nil), baseOrders...)
	setEvent := func(id int64, payload map[string]any) core.Event {
		return core.Event{TaskID: "task-a", ID: id, Kind: AssignmentSetEvent, Payload: core.JSONPayload(payload)}
	}
	connectionSet := func(id int64) core.Event {
		return setEvent(id, map[string]any{"assignee_companion_id": connection.ID, "assignee_companion_name": "Feed"})
	}
	assign := func(event core.Event, writeErr error) {
		t.Helper()
		watched, done := hooks.Watch(f.opCtx, PointAssignment, "task-a")
		store.NoteCommittedTaskEvent(watched, event)
		done(writeErr)
	}
	running := core.Task{ID: "task-a", Workspace: "alpha", State: core.TaskRunning, NextStage: core.StageImplement, Assignee: assignee}
	scripted.task = running
	scripted.events = []core.Event{connectionSet(7)}
	assign(scripted.events[0], errors.New("rolled back"))
	if got := len(feed(t, f, connection.ID)); got != 0 {
		t.Fatalf("a failed write recorded %d events", got)
	}
	assign(scripted.events[0], nil)
	assign(scripted.events[0], nil)
	events := feed(t, f, connection.ID)
	if len(events) != 1 || events[0].EventID != ClaimableEventID("o-impl", "assignment-7") ||
		!reflect.DeepEqual(events[0].Payload, store.CompanionEventPayload{TaskID: "task-a", WorkOrderID: "o-impl", Stage: "implement", ActorType: "system"}) {
		t.Fatalf("events = %+v", events)
	}
	withEligible := func(edit func(*core.WorkOrder)) []core.WorkOrder {
		orders := append([]core.WorkOrder(nil), baseOrders...)
		edit(&orders[2])
		return orders
	}
	claimedVerify := at(queuedOrder("o-verify", "task-a", core.StageVerify), 2)
	claimedVerify.State = core.WorkOrderClaimed
	future := time.Now().Add(time.Hour)
	blockedTask := running
	blockedTask.BlockingTaskIDs = []string{"task-dependency"}
	gated := running
	gated.State = core.TaskAwaiting
	planGate := core.Event{TaskID: "task-a", ID: 50, Kind: TaskStateChangedEvent, Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskAwaiting, "command": core.TaskGatePlanRevision})}
	successor := at(queuedOrder("o-impl-new", "task-a", core.StageImplement), 7)
	successor.State = core.WorkOrderCancelled
	laterImplement := at(queuedOrder("o-impl-later", "task-a", core.StageImplement), 8)
	laterImplement.State = core.WorkOrderClaimed
	next := int64(8)
	for _, c := range []struct {
		name   string
		event  core.Event
		task   core.Task
		orders []core.WorkOrder
		extra  []core.Event
		err    error
	}{
		{"member assignment", setEvent(next, map[string]any{"assignee_user_id": "usr_a"}), core.Task{ID: "task-a", Workspace: "alpha", State: core.TaskRunning, Assignee: &core.TaskAssignee{UserID: "usr_a"}}, nil, nil, nil},
		{"reassigned before the read", connectionSet(next + 1), core.Task{ID: "task-a", Workspace: "alpha", State: core.TaskRunning, Assignee: &core.TaskAssignee{CompanionID: "cmp_other"}}, nil, nil, nil},
		{"unavailable connection", connectionSet(next + 2), core.Task{ID: "task-a", Workspace: "alpha", State: core.TaskRunning, NextStage: core.StageImplement, Assignee: &core.TaskAssignee{CompanionID: connection.ID, CompanionStages: []string{"implement"}, CompanionUnavailable: store.CompanionUnavailableOwner}}, nil, nil, nil},
		{"rolled-back try", core.Event{TaskID: "task-a", ID: 99, Kind: AssignmentSetEvent}, running, nil, nil, nil},
		{"failed read", connectionSet(next + 3), running, nil, nil, errors.New("read failed")},
		{"suppressed", connectionSet(next + 4), running, withEligible(func(o *core.WorkOrder) { o.RetrySuppressed = true }), nil, nil},
		{"blocked in the queue", connectionSet(next + 5), running, withEligible(func(o *core.WorkOrder) { o.QueueBlockedAt = time.Now() }), nil, nil},
		{"retry backoff", connectionSet(next + 6), running, withEligible(func(o *core.WorkOrder) { o.NextRetryAt = future }), nil, nil},
		{"claimed", connectionSet(next + 7), running, withEligible(func(o *core.WorkOrder) { o.State = core.WorkOrderClaimed }), nil, nil},
		{"conflicting claimed verify order", connectionSet(next + 8), running, append(append([]core.WorkOrder(nil), baseOrders...), claimedVerify), nil, nil},
		{"same-stage successor", connectionSet(next + 9), running, append(append([]core.WorkOrder(nil), baseOrders...), laterImplement), nil, nil},
		{"unmerged dependency", connectionSet(next + 10), blockedTask, nil, nil, nil},
		{"pending plan-revision decision", connectionSet(next + 11), gated, nil, []core.Event{planGate}, nil},
	} {
		previous := scripted.task
		scripted.task, scripted.readErr = c.task, c.err
		if c.orders != nil {
			scripted.orders = c.orders
		}
		saved := scripted.events
		scripted.events = append(append([]core.Event(nil), scripted.events...), c.extra...)
		if c.event.ID != 99 {
			scripted.events = append(scripted.events, c.event)
		}
		assign(c.event, nil)
		scripted.task, scripted.readErr, scripted.orders = previous, nil, append([]core.WorkOrder(nil), baseOrders...)
		scripted.events = append(saved, c.event)
		if got := len(feed(t, f, connection.ID)); got != 1 {
			t.Fatalf("%s recorded %d events in total, want 1", c.name, got)
		}
	}
	// A cancelled later order supersedes nothing, and a later assignment to
	// the same connection is a new occurrence.
	scripted.orders = append(append([]core.WorkOrder(nil), baseOrders...), successor)
	later := connectionSet(40)
	scripted.events = append(scripted.events, later)
	assign(later, nil)
	if events := feed(t, f, connection.ID); len(events) != 2 || events[1].EventID != ClaimableEventID("o-impl", "assignment-40") {
		t.Fatalf("a later assignment = %+v", events)
	}
}

// failingEventStore refuses every Companion event write.
type failingEventStore struct {
	store.Backend
}

func (failingEventStore) AppendCompanionEvent(context.Context, string, store.CompanionEventInput) (store.CompanionEvent, error) {
	return store.CompanionEvent{}, errors.New("event write failed")
}

// TestAssignmentThroughPlaneRecordsClaimable proves the assignment point on
// a real backend through the command plane: assigning a task to a
// connection records work_order.claimable for its queued order in the
// connection's stages, and an unchanged assignment and a clear record
// nothing more.
func TestAssignmentThroughPlaneRecordsClaimable(t *testing.T) {
	f := newFixture(t)
	connection := f.create(t, "Worker", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}, SubscribedEventTypes: []string{store.CompanionEventWorkOrderClaimable}})
	hooks := &Hooks{Emitter: &Emitter{Store: f.st}, Store: f.st}
	taskops.InstallCompanionWatch(hooks.Watch)
	t.Cleanup(func() { taskops.InstallCompanionWatch(nil) })
	task := core.Task{ID: "task-p", Workspace: "alpha", Repo: "app", Title: "task-p", Body: "fixture", BaseBranch: "main", Branch: "conveyor/task-p", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := f.st.CreateTask(f.opCtx, task); err != nil {
		t.Fatal(err)
	}
	if err := f.st.CreateJob(f.opCtx, core.Job{ID: "job-p", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	order := core.WorkOrder{ID: "order-p", TaskID: task.ID, JobID: "job-p", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	if err := storetest.For(f.st).CreateWorkOrder(f.opCtx, order); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(f.st)
	for range 2 {
		if _, err := plane.SetAssignee(f.opCtx, task.ID, "", connection.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := plane.SetAssignee(f.opCtx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	events := feed(t, f, connection.ID)
	if len(events) != 1 || events[0].Payload.WorkOrderID != order.ID || events[0].EventType != store.CompanionEventWorkOrderClaimable {
		t.Fatalf("events = %+v", events)
	}
	// An emitter that cannot record the event never fails the assignment.
	failing := &Hooks{Emitter: &Emitter{Store: failingEventStore{Backend: f.st}}, Store: f.st}
	taskops.InstallCompanionWatch(failing.Watch)
	assigned, err := plane.SetAssignee(f.opCtx, task.ID, "", connection.ID)
	if err != nil || !assigned.Assignee.IsCompanion() || assigned.Assignee.CompanionID != connection.ID {
		t.Fatalf("assignment beside a failing emitter = %+v, %v", assigned.Assignee, err)
	}
	if got := len(feed(t, f, connection.ID)); got != 1 {
		t.Fatalf("a failing emitter recorded %d events in total, want 1", got)
	}
}

// TestRequestChangesGateEvent runs Plane.RequestChanges on the volatile backend
// with the Companion watch installed. Below the bounce limit the request sends
// the task back, which closes the merge gate, so the feed gets one event for
// that committed move. At the limit the task stays at the gate and the same feed
// gets nothing more.
func TestRequestChangesGateEvent(t *testing.T) {
	f := newFixture(t)
	connection := f.create(t, "Requests", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	plane := taskops.New(f.st)
	// request opens the merge gate of a new task, asks for changes, and returns
	// the committed state change of the request.
	request := func(id string, maxBounces int) (int64, taskTransition) {
		t.Helper()
		task := core.Task{ID: id, Workspace: "alpha", Repo: "app", Title: id, Body: "fixture", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageReview, RecoveryStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		if err := f.st.CreateTask(f.opCtx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := plane.Perform(f.system, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
		hooks := &Hooks{Emitter: &Emitter{Store: f.st}, Store: f.st}
		taskops.InstallCompanionWatch(hooks.Watch)
		defer taskops.InstallCompanionWatch(nil)
		if _, err := plane.RequestChanges(f.opCtx, taskops.RequestChanges{TaskID: id, Feedback: "rebase on main", MaxBounces: maxBounces}); err != nil {
			t.Fatalf("request changes of %s: %v", id, err)
		}
		events, err := f.st.ListEvents(f.opCtx, id)
		if err != nil {
			t.Fatal(err)
		}
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Kind == TaskStateChangedEvent {
				var moved taskTransition
				if err := json.Unmarshal(events[i].Payload, &moved); err != nil {
					t.Fatal(err)
				}
				return events[i].ID, moved
			}
		}
		t.Fatalf("no state change of %s", id)
		return 0, taskTransition{}
	}
	t.Cleanup(func() { taskops.InstallCompanionWatch(nil) })

	closed, moved := request("below", 3)
	if moved != (taskTransition{From: core.TaskAwaiting, To: core.TaskQueued}) {
		t.Fatalf("below the limit the task moved %+v", moved)
	}
	events := feed(t, f, connection.ID)
	if len(events) != 1 || events[0].EventID != GateResolvedEventID("below", closed) || events[0].EventType != store.CompanionEventGateResolved {
		t.Fatalf("below the limit the feed holds %+v, want one closed gate for state change %d", events, closed)
	}
	payload := events[0].Payload
	if want := (store.CompanionEventPayload{TaskID: "below", ActorType: string(core.ActorUser)}); !reflect.DeepEqual(payload, want) {
		t.Fatalf("event payload %+v, want %+v", payload, want)
	}

	held, stayed := request("limit", 1)
	if held == 0 || stayed != (taskTransition{From: core.TaskAwaiting, To: core.TaskAwaiting}) {
		t.Fatalf("at the limit the task moved %+v", stayed)
	}
	if after := feed(t, f, connection.ID); !reflect.DeepEqual(after, events) {
		t.Fatalf("at the limit the feed changed to %+v", after)
	}
}
