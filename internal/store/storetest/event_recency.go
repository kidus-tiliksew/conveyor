package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runEventRecency pins chronological event recency and cursor semantics when
// event IDs are not monotonic in insertion order. SingleStore's per-aggregator
// AUTO_INCREMENT ranges produce such IDs in production; the controlled-ID
// fixture reproduces them on every backend (component-persistence; DEC-39).
func runEventRecency(t *testing.T, x Fixture) {
	if x.SeedEvents == nil {
		t.Fatal("factory must provide SeedEvents for event recency conformance")
	}
	t.Run("merge gate uses the newest (at,id) state change", func(t *testing.T) { runMergeGateRecency(t, x) })
	t.Run("ListEventsAfter resolves owned anchors chronologically", func(t *testing.T) { runEventAnchorCursor(t, x) })
	t.Run("stream windows page by (at,id) from an inclusive bound", func(t *testing.T) { runEventStreamWindows(t, x) })
	t.Run("activity markers and context filters use chronological recency", func(t *testing.T) { runChronologicalProjections(t, x) })
	t.Run("activity delta keeps a newer lower-ID event after the frontier", func(t *testing.T) { runActivityDeltaFrontier(t, x) })
	t.Run("intervention windows compare time, not ID", func(t *testing.T) { runInterventionWindowRecency(t, x) })
	t.Run("numeric snapshot ceilings expose late lower-ID commits", func(t *testing.T) { runSnapshotCeilingResiduals(t, x) })
	t.Run("no read renumbers committed events", func(t *testing.T) { runCommittedEventIdentity(t, x) })
	t.Run("causal merge windows compare (at,id) tuples", func(t *testing.T) { runCausalMergeRecency(t, x) })
	t.Run("checkpoint candidates fold requirement context chronologically", func(t *testing.T) { runCheckpointCandidateRecency(t, x) })
	t.Run("recovery reads the newest transient failure by (at,id)", func(t *testing.T) { runRecoveryTransientRecency(t, x) })
	t.Run("start-over folds task context by (at,id)", func(t *testing.T) { runStartOverFoldRecency(t, x) })
	t.Run("recovery refusal reads the newest state change by (at,id)", func(t *testing.T) { runPlanRevisionRefusalRecency(t, x) })
	t.Run("confirmation activates pending context by (at,id)", func(t *testing.T) { runPendingContextActivationRecency(t, x) })
	t.Run("ledger lists and verdict status order by (at,id)", func(t *testing.T) { runEventListPositionOrder(t, x) })
	t.Run("dispatch failure records once per queue job", func(t *testing.T) { runDispatchFailureOnce(t, x) })
	t.Run("CompactEvents: compact reads leave historical snapshot bodies in the database", func(t *testing.T) { runCompactEventReads(t, x) })
}

// seedTime is a microsecond-precise time after every ordinary fixture event,
// so seeded events sort last unless a case backdates them.
func seedTime() time.Time {
	return time.Now().UTC().Add(time.Hour).Truncate(time.Second)
}

func stateChanged(taskID string, command core.TaskCommand, at time.Time, rank int64) core.Event {
	return core.Event{ID: rank, TaskID: taskID, Kind: "task.state_changed", At: at, Payload: core.JSONPayload(map[string]any{"command": command})}
}

func transitionToMergeGate(t *testing.T, ctx context.Context, st store.Store, id string) {
	t.Helper()
	for _, command := range []taskops.Command{
		{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true},
		{Kind: core.TaskDispatchStart},
		{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true},
	} {
		if _, err := taskops.New(st).Perform(ctx, id, command); err != nil {
			t.Fatalf("%s on %s: %v", command.Kind, id, err)
		}
	}
}

func runMergeGateRecency(t *testing.T, x Fixture) {
	st := x.Backend
	ctx := store.WithActor(x.Context, store.Actor{ID: "operator-recency", Role: core.ActorUser})
	requestChanges := func(id string) error {
		_, err := taskops.New(st).RequestChanges(ctx, taskops.RequestChanges{TaskID: id, Feedback: "chronological recency", MaxBounces: 5})
		return err
	}
	atGate := func(id string) (core.Task, []core.Event) {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		events, err := st.ListEvents(ctx, id)
		requireOK(t, err)
		return task, events
	}

	// The incident shape: an older state change holds a higher ID than the
	// newer gate.merge. ID-descending recency would select the older one.
	task := newAggregateTask(t, x)
	transitionToMergeGate(t, ctx, st, task.ID)
	at := seedTime()
	seeded := x.SeedEvents(t, ctx, 0, []core.Event{
		stateChanged(task.ID, core.TaskOrderClaim, at, 20),
		stateChanged(task.ID, core.TaskGateMerge, at.Add(2*time.Second), 10),
	})
	if seeded[1].ID >= seeded[0].ID {
		t.Fatalf("fixture did not produce decreasing IDs: %+v", seeded)
	}
	current, events := atGate(task.ID)
	if !store.AtMergeGate(current, events) {
		t.Fatalf("view does not report the merge gate for the newest (at,id) gate.merge: state=%s recovery=%s ids=%v", current.State, current.RecoveryStage, eventIDs(events))
	}
	reversed := make([]core.Event, len(events))
	for i := range events {
		reversed[len(events)-1-i] = events[i]
	}
	if !store.AtMergeGate(current, reversed) {
		t.Fatal("merge-gate recency depends on slice order")
	}
	if err := requestChanges(task.ID); err != nil {
		t.Fatalf("RequestChangesCommand refused a task whose newest gate.merge has a lower ID: %v", err)
	}
	after, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if after.State == core.TaskAwaiting && after.RecoveryStage == core.StageImplement && store.AtMergeGate(after, mustEvents(t, ctx, st, task.ID)) {
		t.Fatalf("request changes left the task at the merge gate: %+v", after)
	}

	// Equal timestamps are ordered by ID: a later-ID non-gate change at the
	// same instant is newer, and both the view and the command refuse.
	tie := newAggregateTask(t, x)
	transitionToMergeGate(t, ctx, st, tie.ID)
	tied := x.SeedEvents(t, ctx, 0, []core.Event{
		stateChanged(tie.ID, core.TaskGateMerge, at, 10),
		stateChanged(tie.ID, core.TaskOrderClaim, at, 20),
	})
	current, events = atGate(tie.ID)
	if store.AtMergeGate(current, events) {
		t.Fatalf("view reports the merge gate behind a same-time higher-ID state change: %+v", tied)
	}
	err = requestChanges(tie.ID)
	if err == nil || !strings.Contains(err.Error(), "not at the merge gate") {
		t.Fatalf("RequestChangesCommand accepted a superseded gate at an equal timestamp: %v", err)
	}
	// The refusal names what the state allows (req-task-lifecycle-and-queue AC-1.1).
	var invalid *core.ErrInvalidTransition
	if !errors.As(err, &invalid) || invalid.From != string(core.TaskAwaiting) || invalid.Command != taskops.RequestChangesCommand ||
		!reflect.DeepEqual(invalid.Allowed, core.TaskTransitionAlternatives(core.TaskAwaiting)) || len(invalid.Allowed) == 0 ||
		!strings.Contains(err.Error(), string(core.TaskInterventionReject)+"->"+string(core.TaskClosed)) {
		t.Fatalf("off-gate refusal does not name the allowed changes: %v", err)
	}

	// A backdated insert does not displace the chronologically newest gate,
	// even when it carries the highest ID.
	backdated := newAggregateTask(t, x)
	transitionToMergeGate(t, ctx, st, backdated.ID)
	x.SeedEvents(t, ctx, 0, []core.Event{stateChanged(backdated.ID, core.TaskOrderClaim, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), 99)})
	current, events = atGate(backdated.ID)
	if !store.AtMergeGate(current, events) {
		t.Fatal("a backdated high-ID state change displaced the merge gate")
	}
	if err := requestChanges(backdated.ID); err != nil {
		t.Fatalf("RequestChangesCommand refused behind a backdated high-ID change: %v", err)
	}
}

func mustEvents(t *testing.T, ctx context.Context, st store.Store, id string) []core.Event {
	t.Helper()
	events, err := st.ListEvents(ctx, id)
	requireOK(t, err)
	return events
}

// seedDecreasing seeds four events whose IDs fall as time advances, with one
// timestamp tie: chronological order is A(30), B(10), C(20), D(5).
func seedDecreasing(t *testing.T, x Fixture, taskID string) []core.Event {
	at := seedTime()
	return x.SeedEvents(t, x.Context, 0, []core.Event{
		{ID: 30, TaskID: taskID, Kind: "fixture.a", At: at},
		{ID: 10, TaskID: taskID, Kind: "fixture.b", At: at.Add(time.Second)},
		{ID: 20, TaskID: taskID, Kind: "fixture.c", At: at.Add(time.Second)},
		{ID: 5, TaskID: taskID, Kind: "fixture.d", At: at.Add(2 * time.Second)},
	})
}

func eventIDs(events []core.Event) []int64 {
	ids := make([]int64, len(events))
	for i, event := range events {
		ids[i] = event.ID
	}
	return ids
}

func requireChronological(t *testing.T, name string, events []core.Event) {
	t.Helper()
	for i := 1; i < len(events); i++ {
		if !store.TaskEventBefore(events[i-1], events[i]) {
			t.Fatalf("%s is not ordered by (at,id): %v", name, eventIDs(events))
		}
	}
}

func requireIDs(t *testing.T, name string, got []core.Event, want ...int64) {
	t.Helper()
	ids := eventIDs(got)
	if len(ids) != len(want) {
		t.Fatalf("%s ids=%v want=%v", name, ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("%s ids=%v want=%v", name, ids, want)
		}
	}
}

func runEventAnchorCursor(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task, other := newAggregateTask(t, x), newAggregateTask(t, x)
	seeded := seedDecreasing(t, x, task.ID)
	a, b, c, d := seeded[0], seeded[1], seeded[2], seeded[3]

	all, err := st.ListEventsAfter(ctx, task.ID, 0)
	requireOK(t, err)
	requireChronological(t, "ListEventsAfter(0)", all)
	if len(all) < 4 {
		t.Fatalf("zero anchor returned %v", eventIDs(all))
	}
	requireIDs(t, "zero-anchor tail", all[len(all)-4:], a.ID, b.ID, c.ID, d.ID)
	ledger, err := st.ListEvents(ctx, task.ID)
	requireOK(t, err)
	requireIDs(t, "zero anchor matches ListEvents", all, eventIDs(ledger)...)

	for _, step := range []struct {
		anchor core.Event
		want   []int64
	}{{a, []int64{b.ID, c.ID, d.ID}}, {b, []int64{c.ID, d.ID}}, {c, []int64{d.ID}}, {d, nil}} {
		got, err := st.ListEventsAfter(ctx, task.ID, step.anchor.ID)
		requireOK(t, err)
		requireIDs(t, "after "+step.anchor.Kind, got, step.want...)
	}
	// The first ordinary event anchors a traversal through decreasing IDs.
	got, err := st.ListEventsAfter(ctx, task.ID, all[0].ID)
	requireOK(t, err)
	requireIDs(t, "after first event", got, eventIDs(all[1:])...)

	foreignEvents := mustEvents(t, ctx, st, other.ID)
	for name, anchor := range map[string]int64{"missing": d.ID + 7919, "other task": foreignEvents[0].ID} {
		if _, err := st.ListEventsAfter(ctx, task.ID, anchor); !errors.Is(err, store.ErrEventAnchorNotFound) || !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s anchor err=%v, want ErrEventAnchorNotFound", name, err)
		}
	}
	foreign := store.WithWorkspace(ctx, "other-"+core.NewTaskID())
	if _, err := st.ListEventsAfter(foreign, task.ID, a.ID); !errors.Is(err, store.ErrEventAnchorNotFound) {
		t.Fatalf("foreign-workspace anchor err=%v", err)
	}
	empty, err := st.ListEventsAfter(foreign, task.ID, 0)
	requireOK(t, err)
	if len(empty) != 0 {
		t.Fatalf("foreign workspace read %v", eventIDs(empty))
	}
}

func drainStream(t *testing.T, st store.Store, ctx context.Context, q store.TaskEventStreamQuery) []core.Event {
	t.Helper()
	var out []core.Event
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("stream window did not terminate")
		}
		page, err := st.ReadTaskEventStream(ctx, q)
		requireOK(t, err)
		if len(page.Events) > q.Limit {
			t.Fatalf("page exceeded its limit: %d > %d", len(page.Events), q.Limit)
		}
		out = append(out, page.Events...)
		if !page.More {
			return out
		}
		if len(page.Events) == 0 {
			t.Fatal("empty page reported more events")
		}
		last := page.Events[len(page.Events)-1]
		q.After = &store.TaskEventPosition{At: last.At, ID: last.ID}
	}
}

func runEventStreamWindows(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := newAggregateTask(t, x)
	seeded := seedDecreasing(t, x, task.ID)
	a, b, c, d := seeded[0], seeded[1], seeded[2], seeded[3]
	all, err := st.ListEventsAfter(ctx, task.ID, 0)
	requireOK(t, err)

	for _, limit := range []int{1, 2, 3, store.TaskEventStreamMaxEvents} {
		got := drainStream(t, st, ctx, store.TaskEventStreamQuery{TaskID: task.ID, Limit: limit})
		requireIDs(t, "drained stream", got, eventIDs(all)...)
	}
	page, err := st.ReadTaskEventStream(ctx, store.TaskEventStreamQuery{TaskID: task.ID, Limit: len(all)})
	requireOK(t, err)
	if page.More || len(page.Events) != len(all) {
		t.Fatalf("exact page more=%v len=%d", page.More, len(page.Events))
	}
	page, err = st.ReadTaskEventStream(ctx, store.TaskEventStreamQuery{TaskID: task.ID, Limit: len(all) - 1})
	requireOK(t, err)
	if !page.More {
		t.Fatal("short page did not report lookahead")
	}

	// Since is inclusive on recorded time and ignores numeric ID.
	requireIDs(t, "since B", drainStream(t, st, ctx, store.TaskEventStreamQuery{TaskID: task.ID, Since: b.At, Limit: 2}), b.ID, c.ID, d.ID)
	requireIDs(t, "since B after B", drainStream(t, st, ctx, store.TaskEventStreamQuery{TaskID: task.ID, Since: b.At, After: &store.TaskEventPosition{At: b.At, ID: b.ID}, Limit: 2}), c.ID, d.ID)
	requireIDs(t, "since D", drainStream(t, st, ctx, store.TaskEventStreamQuery{TaskID: task.ID, Since: d.At, Limit: 2}), d.ID)
	requireIDs(t, "since after D", drainStream(t, st, ctx, store.TaskEventStreamQuery{TaskID: task.ID, Since: d.At.Add(time.Second), Limit: 2}))

	// A lower-ID event that becomes visible later at a tied earlier time is
	// returned by an overlapping rescan in its chronological position.
	base := a.ID - 30
	late := x.SeedEvents(t, ctx, base, []core.Event{{ID: 1, TaskID: task.ID, Kind: "fixture.late", At: b.At}})[0]
	requireIDs(t, "rescan with delayed event", drainStream(t, st, ctx, store.TaskEventStreamQuery{TaskID: task.ID, Since: d.At.Add(-store.TaskEventStreamReconciliationWindow), Limit: 2}), a.ID, late.ID, b.ID, c.ID, d.ID)

	for _, q := range []store.TaskEventStreamQuery{{TaskID: task.ID}, {TaskID: task.ID, Limit: store.TaskEventStreamMaxEvents + 1}, {Limit: 1}} {
		if _, err := st.ReadTaskEventStream(ctx, q); err == nil {
			t.Fatalf("accepted invalid stream query %+v", q)
		}
	}
	if _, err := st.ReadTaskEventStream(store.WithWorkspace(ctx, "other-"+core.NewTaskID()), store.TaskEventStreamQuery{TaskID: task.ID, Limit: 1}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign-workspace stream err=%v", err)
	}
}

func runChronologicalProjections(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := newAggregateTask(t, x)
	seeded := seedDecreasing(t, x, task.ID)
	markers, err := st.ListActivityMarkersForTasks(ctx, []string{task.ID})
	requireOK(t, err)
	if len(markers) != 1 || markers[0].LastEventID != seeded[3].ID || !markers[0].LastEventAt.Equal(seeded[3].At) {
		t.Fatalf("activity marker=%+v, want newest (at,id) event %d at %s", markers, seeded[3].ID, seeded[3].At)
	}

	// Context membership folds attach/remove events chronologically: an older
	// higher-ID removal does not cancel a newer lower-ID attachment.
	attached := newAggregateTask(t, x)
	design := "design-" + core.NewTaskID()
	at := seedTime()
	x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 20, TaskID: attached.ID, Kind: store.TaskContextDesignRemoved, At: at, Payload: core.JSONPayload(map[string]any{"id": design})},
		{ID: 10, TaskID: attached.ID, Kind: store.TaskContextDesignAdded, At: at.Add(time.Second), Payload: core.JSONPayload(map[string]any{"id": design, "version": 1})},
	})
	removed := newAggregateTask(t, x)
	x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 20, TaskID: removed.ID, Kind: store.TaskContextDesignAdded, At: at, Payload: core.JSONPayload(map[string]any{"id": design, "version": 1})},
		{ID: 10, TaskID: removed.ID, Kind: store.TaskContextDesignRemoved, At: at.Add(time.Second), Payload: core.JSONPayload(map[string]any{"id": design})},
	})
	tasks, err := st.ListTasksFiltered(ctx, store.TaskFilter{GoverningDesignIDs: []string{design}})
	requireOK(t, err)
	if len(tasks) != 1 || tasks[0].ID != attached.ID {
		ids := []string{}
		for _, task := range tasks {
			ids = append(ids, task.ID)
		}
		t.Fatalf("governing-design filter=%v, want only %s", ids, attached.ID)
	}
}

// runActivityDeltaFrontier captures an activity frontier, then commits newer
// events whose IDs are lower than the frontier's, including timestamp ties,
// across several tasks. Selecting markers strictly after the captured tuple
// must return exactly the tasks that changed (component-persistence;
// component-http-api).
func runActivityDeltaFrontier(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	first, second, third := newAggregateTask(t, x), newAggregateTask(t, x), newAggregateTask(t, x)
	ids := []string{first.ID, second.ID, third.ID}
	at := seedTime()
	seeded := x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 500, TaskID: first.ID, Kind: "fixture.activity", At: at},
		{ID: 400, TaskID: second.ID, Kind: "fixture.activity", At: at},
		{ID: 900, TaskID: third.ID, Kind: "fixture.activity", At: at.Add(-time.Minute)},
	})
	base := seeded[0].ID - 500
	markers, err := st.ListActivityMarkersForTasks(ctx, ids)
	requireOK(t, err)
	frontier := store.ActivityFrontier(markers)
	if frontier.ID != seeded[0].ID || !frontier.At.Equal(seeded[0].At) {
		t.Fatalf("frontier=%+v, want the maximum (at,id) tuple %d at %s", frontier, seeded[0].ID, seeded[0].At)
	}
	changed := func(frontier store.TaskEventPosition) []string {
		t.Helper()
		markers, err := st.ListActivityMarkersForTasks(ctx, ids)
		requireOK(t, err)
		out := []string{}
		for _, marker := range markers {
			if store.ActivityMarkerAfter(marker, frontier) {
				out = append(out, marker.TaskID)
			}
		}
		sort.Strings(out)
		return out
	}
	if got := changed(frontier); len(got) != 0 {
		t.Fatalf("unchanged delta=%v", got)
	}

	// A later event with a lower ID than the frontier commits on the second
	// task, and the third task gains an event at the frontier's own time with
	// a lower ID, which is chronologically before the frontier.
	x.SeedEvents(t, ctx, base, []core.Event{
		{ID: 100, TaskID: second.ID, Kind: "fixture.activity", At: at.Add(time.Second)},
		{ID: 200, TaskID: third.ID, Kind: "fixture.activity", At: at},
	})
	want := []string{second.ID}
	if got := changed(frontier); !slices.Equal(got, want) {
		t.Fatalf("delta after a newer lower-ID event=%v want %v", got, want)
	}
	markers, err = st.ListActivityMarkersForTasks(ctx, ids)
	requireOK(t, err)
	next := store.ActivityFrontier(markers)
	if next.ID != base+100 || !next.At.Equal(at.Add(time.Second)) {
		t.Fatalf("advanced frontier=%+v, want the newer lower-ID event", next)
	}

	// At an equal timestamp a higher ID is after the frontier, and a lower ID
	// is not.
	x.SeedEvents(t, ctx, base, []core.Event{
		{ID: 101, TaskID: first.ID, Kind: "fixture.activity", At: at.Add(time.Second)},
		{ID: 99, TaskID: third.ID, Kind: "fixture.activity", At: at.Add(time.Second)},
	})
	want = []string{first.ID}
	if got := changed(next); !slices.Equal(got, want) {
		t.Fatalf("timestamp-tie delta=%v want %v", got, want)
	}
}

func runInterventionWindowRecency(t *testing.T, x Fixture) {
	st := x.Backend
	ctx := store.WithActor(x.Context, store.Actor{ID: "operator-window", Role: core.ActorHuman})
	task := newAggregateTask(t, x)
	at := seedTime()
	requireOK(t, st.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, ActorID: "operator-window", ActorRole: core.ActorHuman, Action: core.InterventionRedirect, ReasonCode: "fixture", At: at}))
	x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 50, TaskID: task.ID, Kind: "fixture.window", At: at.Add(-time.Second)},
		{ID: 40, TaskID: task.ID, Kind: "fixture.window", At: at},
		{ID: 10, TaskID: task.ID, Kind: "fixture.window", At: at.Add(time.Second)},
	})
	count, err := st.CountEventsSinceHumanIntervention(ctx, task.ID, "fixture.window")
	requireOK(t, err)
	if count != 1 {
		t.Fatalf("events since the human intervention=%d, want only the strictly later lower-ID event", count)
	}
}

// runSnapshotCeilingResiduals pins the documented behavior of the two numeric
// snapshot ceilings the existing schema and API retain. A task-event window
// refuses a traversal when a lower-ID event commits under its captured ceiling;
// a document page includes such an event and the change is visible in Total.
func runSnapshotCeilingResiduals(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := newAggregateTask(t, x)
	at := seedTime()
	seeded := x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 20, TaskID: task.ID, Kind: "fixture.window", At: at},
		{ID: 30, TaskID: task.ID, Kind: "fixture.window", At: at.Add(time.Second)},
	})
	base := seeded[0].ID - 20
	window, err := st.ReadTaskEventWindow(ctx, store.TaskEventWindowQuery{TaskID: task.ID, Kind: "fixture.window", Limit: 1, MaxBytes: store.TaskEventWindowMaxBytes})
	requireOK(t, err)
	if window.Boundary.MaxID != seeded[1].ID || window.Boundary.Count != 2 || !window.More {
		t.Fatalf("captured boundary=%+v more=%v", window.Boundary, window.More)
	}
	x.SeedEvents(t, ctx, base, []core.Event{{ID: 25, TaskID: task.ID, Kind: "fixture.window", At: at.Add(2 * time.Second)}})
	last := window.Events[len(window.Events)-1]
	if _, err := st.ReadTaskEventWindow(ctx, store.TaskEventWindowQuery{TaskID: task.ID, Kind: "fixture.window", Boundary: &window.Boundary, After: &store.TaskEventPosition{At: last.At, ID: last.ID}, Limit: 1, MaxBytes: store.TaskEventWindowMaxBytes}); !errors.Is(err, store.ErrTaskEventHistoryChanged) {
		t.Fatalf("late lower-ID commit under the ceiling err=%v, want ErrTaskEventHistoryChanged", err)
	}

	document := "design-" + core.NewTaskID()
	docEvent := func(rank int64, at time.Time) core.Event {
		return core.Event{ID: rank, TaskID: task.ID, Kind: "system_design.consulted", At: at, Payload: core.JSONPayload(map[string]any{"document_id": document})}
	}
	pinned := x.SeedEvents(t, ctx, base, []core.Event{docEvent(40, at), docEvent(60, at.Add(time.Second))})
	page, err := st.ListDocumentEventPage(ctx, core.LineageSystemDesign, document, store.DocumentEventQuery{Limit: 1})
	requireOK(t, err)
	if page.SnapshotID != pinned[1].ID || page.Total != 2 {
		t.Fatalf("captured document page=%+v", page)
	}
	x.SeedEvents(t, ctx, base, []core.Event{docEvent(50, at.Add(2*time.Second)), docEvent(70, at.Add(3*time.Second))})
	next, err := st.ListDocumentEventPage(ctx, core.LineageSystemDesign, document, store.DocumentEventQuery{Limit: 1, Offset: 1, SnapshotID: page.SnapshotID})
	requireOK(t, err)
	if next.Total != 3 || next.SnapshotID != page.SnapshotID {
		t.Fatalf("document snapshot residual changed: total=%d snapshot=%d, want the lower-ID late commit visible as Total 3", next.Total, next.SnapshotID)
	}
}

// committedEvent is the identity a committed event keeps for its lifetime.
type committedEvent struct {
	ID            int64
	At            int64
	Kind, Payload string
}

func committedEvents(events []core.Event) []committedEvent {
	out := make([]committedEvent, len(events))
	for i, event := range events {
		out[i] = committedEvent{ID: event.ID, At: event.At.UnixNano(), Kind: event.Kind, Payload: string(event.Payload)}
	}
	return out
}

// runCommittedEventIdentity pins that later appends, a repair record that
// names an earlier event, and repeated reads leave every committed event's
// ID, time, and place in the order as they were (component-persistence).
func runCommittedEventIdentity(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := newAggregateTask(t, x)
	at := seedTime()
	add := func(kind string, at time.Time) {
		t.Helper()
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: kind, At: at}))
	}
	add("fixture.first", at)
	add("fixture.second", at.Add(time.Minute))
	add("fixture.third", at.Add(time.Hour))
	first := mustEvents(t, ctx, st, task.ID)
	original := committedEvents(first)
	if len(first) < 3 || first[len(first)-2].Kind != "fixture.second" {
		t.Fatalf("fixture events are missing or out of order: %+v", original)
	}
	repaired := first[len(first)-2].ID

	// The backdated event lands between two committed ones.
	add("fixture.later", at.Add(2*time.Hour))
	add("fixture.backdated", at.Add(30*time.Second))
	requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "dispatch.reconciled", At: at.Add(3 * time.Hour), Payload: core.JSONPayload(map[string]any{"repairs_event_id": repaired})}))

	var reread []committedEvent
	for _, read := range []string{"read after the repair", "repeated read"} {
		current := committedEvents(mustEvents(t, ctx, st, task.ID))
		added := map[string]int{"fixture.later": 0, "fixture.backdated": 0, "dispatch.reconciled": 0}
		kept := make([]committedEvent, 0, len(current))
		for _, event := range current {
			if _, isNew := added[event.Kind]; isNew {
				added[event.Kind]++
				continue
			}
			kept = append(kept, event)
		}
		for kind, count := range added {
			if count != 1 {
				t.Fatalf("%s returned %s %d times, want once", read, kind, count)
			}
		}
		if !slices.Equal(kept, original) {
			t.Fatalf("%s changed a committed event's ID, time, or order:\n got %+v\nwant %+v", read, kept, original)
		}
		if reread != nil && !slices.Equal(current, reread) {
			t.Fatalf("%s differs from the read before it:\n got %+v\nwant %+v", read, current, reread)
		}
		reread = current
	}
}

// runCausalMergeRecency pins ResolveCausalSystemDesignMerge's proposal
// suppression and design-context windows: "before the causal merge" and "the
// newest earlier proposal" are (at,id) comparisons, with decreasing IDs,
// timestamp ties and backdated inserts.
func runCausalMergeRecency(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	resolver, ok := st.(monitor.Store)
	if !ok {
		t.Fatal("backend does not implement monitor.Store")
	}
	at := seedTime()
	type scenario struct {
		delivery core.Task
		document string
		merge    core.Event
		seeded   []core.Event
	}
	// Each scenario owns its delivery task and confirmed design so windows
	// cannot observe another scenario's events.
	setup := func(t *testing.T, name string, mergeRank int64, mergeAt time.Time, events func(task core.Task, document string) []core.Event) scenario {
		t.Helper()
		delivery := newAggregateTask(t, x)
		document := createConfirmedDesign(t, st, ctx, "recency-"+name+"-"+strings.ToLower(core.NewTaskID()), "internal/recency/**").ID
		head := "head-" + name
		merge := core.Event{ID: mergeRank, TaskID: delivery.ID, Kind: "merge.confirmed", At: mergeAt, Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "head_sha": head})}
		seeded := x.SeedEvents(t, ctx, 0, append([]core.Event{merge}, events(delivery, document)...))
		return scenario{delivery: delivery, document: document, merge: seeded[0], seeded: seeded[1:]}
	}
	resolve := func(t *testing.T, ctx context.Context, sc scenario, drift string) monitor.SystemDesignMergeJudgment {
		t.Helper()
		var payload struct {
			HeadSHA string `json:"head_sha"`
		}
		requireOK(t, json.Unmarshal(sc.merge.Payload, &payload))
		judgment, err := resolver.ResolveCausalSystemDesignMerge(ctx, sc.document, "conveyor", payload.HeadSHA, sc.merge.ID, drift, []string{"internal/recency/a.go"}, false)
		requireOK(t, err)
		return judgment
	}
	attach := func(task core.Task, document string, rank int64, at time.Time) core.Event {
		return core.Event{ID: rank, TaskID: task.ID, Kind: store.TaskContextDesignAdded, At: at, Payload: core.JSONPayload(map[string]any{"id": document, "version": 1})}
	}
	proposal := func(task core.Task, document string, rank int64, at time.Time) core.Event {
		return core.Event{ID: rank, Kind: "system_design.version_proposed", At: at, Payload: core.JSONPayload(map[string]any{"workspace_id": x.Workspace, "document_id": document, "origin_task_id": task.ID, "version": 1})}
	}

	for _, tc := range []struct {
		name      string
		mergeRank int64
		mergeAt   time.Time
		context   func(task core.Task, document string) []core.Event
		attached  int
	}{
		// An earlier attachment holds a higher ID than the merge.
		{"earlier-higher-id", 100, at.Add(time.Second), func(task core.Task, d string) []core.Event { return []core.Event{attach(task, d, 200, at)} }, 1},
		// A backdated-looking lower ID appended after the merge is later.
		{"later-lower-id", 100, at, func(task core.Task, d string) []core.Event {
			return []core.Event{attach(task, d, 50, at.Add(time.Second))}
		}, 0},
		// Equal timestamps break ties by ID.
		{"tie-lower-id", 100, at, func(task core.Task, d string) []core.Event { return []core.Event{attach(task, d, 90, at)} }, 1},
		{"tie-higher-id", 100, at, func(task core.Task, d string) []core.Event { return []core.Event{attach(task, d, 110, at)} }, 0},
		// An earlier removal with a higher ID precedes a later lower-ID
		// attachment, so the chronological fold keeps the attachment.
		{"fold-chronologically", 100, at.Add(2 * time.Second), func(task core.Task, d string) []core.Event {
			removed := core.Event{ID: 300, TaskID: task.ID, Kind: store.TaskContextDesignRemoved, At: at, Payload: core.JSONPayload(map[string]any{"id": d})}
			return []core.Event{removed, attach(task, d, 250, at.Add(time.Second))}
		}, 1},
	} {
		t.Run("context "+tc.name, func(t *testing.T) {
			sc := setup(t, tc.name, tc.mergeRank, tc.mergeAt, tc.context)
			judgment := resolve(t, ctx, sc, "drift-"+tc.name)
			if !judgment.CausalEventValid || judgment.Proposal.EventID != 0 || judgment.AttachedVersion != tc.attached {
				t.Fatalf("judgment=%+v, want attached version %d", judgment, tc.attached)
			}
		})
	}

	t.Run("proposal earlier with a higher ID suppresses idempotently", func(t *testing.T) {
		sc := setup(t, "proposal-earlier", 100, at.Add(time.Second), func(task core.Task, d string) []core.Event { return []core.Event{proposal(task, d, 300, at)} })
		judgment := resolve(t, ctx, sc, "drift-proposal-earlier")
		if !judgment.CausalEventValid || judgment.Proposal.EventID != sc.seeded[0].ID || judgment.Proposal.Status != "confirmed" {
			t.Fatalf("judgment=%+v, want suppression by proposal %d", judgment, sc.seeded[0].ID)
		}
		again := resolve(t, ctx, sc, "drift-proposal-earlier")
		if again.Proposal != judgment.Proposal {
			t.Fatalf("repeated judgment=%+v, want %+v", again.Proposal, judgment.Proposal)
		}
		foreign, err := resolver.ResolveCausalSystemDesignMerge(store.WithWorkspace(ctx, "other-"+core.NewTaskID()), sc.document, "conveyor", "head-proposal-earlier", sc.merge.ID, "drift-proposal-earlier", nil, false)
		requireOK(t, err)
		if foreign.CausalEventValid || foreign.Proposal.EventID != 0 {
			t.Fatalf("foreign workspace judgment=%+v", foreign)
		}
	})
	t.Run("proposal selection takes the newest earlier tuple", func(t *testing.T) {
		sc := setup(t, "proposal-newest", 100, at, func(task core.Task, d string) []core.Event {
			return []core.Event{proposal(task, d, 400, at.Add(-2*time.Second)), proposal(task, d, 350, at.Add(-time.Second))}
		})
		judgment := resolve(t, ctx, sc, "drift-proposal-newest")
		if judgment.Proposal.EventID != sc.seeded[1].ID {
			t.Fatalf("judgment=%+v, want the chronologically newest earlier proposal %d", judgment, sc.seeded[1].ID)
		}
	})
	t.Run("proposal recorded after the merge is excluded", func(t *testing.T) {
		sc := setup(t, "proposal-later", 100, at, func(task core.Task, d string) []core.Event {
			return []core.Event{proposal(task, d, 50, at.Add(time.Second))}
		})
		judgment := resolve(t, ctx, sc, "drift-proposal-later")
		if !judgment.CausalEventValid || judgment.Proposal.EventID != 0 {
			t.Fatalf("judgment=%+v, want no suppression by a later lower-ID proposal", judgment)
		}
	})
}

// runCheckpointCandidateRecency folds requirement attach/remove events in
// (at,id) order when selecting checkpoint context candidates.
func runCheckpointCandidateRecency(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: "session", ClientToken: "fixture", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	_, err = ReleaseWorkerClaim(ctx, st, order.ID, "worker", core.WorkOrderRelease{SessionID: "session", Reason: "operator checkpoint reached", Outcome: core.WorkOrderOutcomeReleased, Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Confirm the recency proposal"}})
	requireOK(t, err)
	attached, removed := "req-attached-"+core.NewTaskID(), "req-removed-"+core.NewTaskID()
	at := seedTime()
	requirement := func(kind, id string, rank int64, at time.Time) core.Event {
		return core.Event{ID: rank, TaskID: order.TaskID, Kind: kind, At: at, Payload: core.JSONPayload(map[string]any{"id": id})}
	}
	x.SeedEvents(t, ctx, 0, []core.Event{
		// Older higher-ID removal, newer lower-ID attachment: attached.
		requirement(store.TaskContextRequirementRemoved, attached, 20, at),
		requirement(store.TaskContextRequirementAdded, attached, 10, at.Add(time.Second)),
		// Older higher-ID attachment, newer lower-ID removal: removed.
		requirement(store.TaskContextRequirementAdded, removed, 40, at),
		requirement(store.TaskContextRequirementRemoved, removed, 30, at.Add(time.Second)),
	})
	contains := func(candidates []store.CheckpointContextCandidate) bool {
		for _, candidate := range candidates {
			if candidate.ID == order.TaskID {
				return true
			}
		}
		return false
	}
	candidates, err := st.ListCheckpointContextCandidates(ctx, attached)
	requireOK(t, err)
	if contains(candidates) {
		t.Fatalf("task with a chronologically attached requirement is a candidate: %+v", candidates)
	}
	candidates, err = st.ListCheckpointContextCandidates(ctx, removed)
	requireOK(t, err)
	if !contains(candidates) {
		t.Fatalf("task whose requirement was chronologically removed is not a candidate: %+v", candidates)
	}
}

// runRecoveryTransientRecency checks that operator recovery records the
// consecutive transient-failure count of the chronologically newest failure,
// not of a stale failure event holding a higher ID.
func runRecoveryTransientRecency(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: "session", ClientToken: "fixture", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	released, err := ReleaseWorkerClaim(ctx, st, order.ID, "worker", core.WorkOrderRelease{SessionID: "session", Reason: "connection reset", Outcome: core.WorkOrderOutcomeChildFailure, FailureCategory: core.WorkOrderFailureTransientConnectivity, FailureDetail: "dial tcp: connection reset"})
	requireOK(t, err)
	if released.LastFailureCategory != core.WorkOrderFailureTransientConnectivity {
		t.Fatalf("release did not record a transient failure: %+v", released)
	}
	x.SeedEvents(t, ctx, 0, []core.Event{{ID: 1, TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.child_failed", At: time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond), Payload: core.JSONPayload(map[string]any{"consecutive_transient_failures": 7})}})
	requestID := "recover-recency-" + core.NewTaskID()
	_, err = RecoverWorkOrder(ctx, st, order.ID, requestID, time.Hour)
	requireOK(t, err)
	for _, event := range mustEvents(t, ctx, st, order.TaskID) {
		var payload struct {
			RequestID   string `json:"request_id"`
			Consecutive int    `json:"consecutive_transient_failures"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.RequestID != requestID {
			continue
		}
		if payload.Consecutive != 1 {
			t.Fatalf("recovery recorded %d consecutive transient failures, want 1 from the newest failure", payload.Consecutive)
		}
		return
	}
	t.Fatal("recovery event missing")
}

// runStartOverFoldRecency pins start-over's context folds to event position: a
// later-committed attachment event with a lower ID decides what the successor
// inherits, and a replay reads the first recorded drop by (at,id)
// (component-persistence).
func runStartOverFoldRecency(t *testing.T, x Fixture) {
	st, ctx := x.Backend, store.WithActor(x.Context, store.Actor{ID: "operator-recency", Role: core.ActorHuman})
	removed, kept := recencyRequirement(t, x, true), recencyRequirement(t, x, true)
	at := seedTime()
	attachment := func(taskID string, rank int64, kind, id string, at time.Time) core.Event {
		return core.Event{ID: rank, TaskID: taskID, Kind: kind, At: at, Payload: core.JSONPayload(store.RequirementAttachmentPayload(id, 1))}
	}
	task := newAggregateTask(t, x)
	seeded := x.SeedEvents(t, ctx, 0, []core.Event{
		attachment(task.ID, 20, store.TaskContextRequirementAdded, removed, at),
		attachment(task.ID, 10, store.TaskContextRequirementRemoved, removed, at.Add(time.Second)),
		attachment(task.ID, 40, store.TaskContextRequirementRemoved, kept, at),
		attachment(task.ID, 30, store.TaskContextRequirementAdded, kept, at.Add(time.Second)),
	})
	if seeded[1].ID >= seeded[0].ID || seeded[3].ID >= seeded[2].ID {
		t.Fatalf("fixture did not produce decreasing IDs: %+v", seeded)
	}
	result, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: task.ID, RequestID: "fold-recency", Reason: "retry"})
	requireOK(t, err)
	inherited, err := store.TaskContextForTask(ctx, st, result.Successor.ID)
	requireOK(t, err)
	if len(inherited.Requirements) != 1 || inherited.Requirements[0].ID != kept {
		t.Fatalf("successor inherited %+v, want only %s by (at,id)", inherited.Requirements, kept)
	}

	plain := newAggregateTask(t, x)
	first, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: plain.ID, RequestID: "drop-recency", Reason: "retry"})
	requireOK(t, err)
	if !first.Created || len(first.DroppedContext) != 0 {
		t.Fatalf("first start-over=%+v", first)
	}
	dropped := func(rank int64, id string, at time.Time) core.Event {
		return core.Event{ID: rank, TaskID: first.Successor.ID, Kind: store.TaskStartOverContextDropped, At: at, Payload: store.StartOverDroppedContextPayload([]core.TaskStartOverDroppedContext{{Kind: "requirement", ID: id, Reason: "missing"}})}
	}
	x.SeedEvents(t, ctx, 0, []core.Event{dropped(20, "first-by-position", at), dropped(10, "lower-id", at.Add(time.Second))})
	replay, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: plain.ID, RequestID: "drop-recency", Reason: "retry"})
	requireOK(t, err)
	if replay.Created || len(replay.DroppedContext) != 1 || replay.DroppedContext[0].ID != "first-by-position" {
		t.Fatalf("replayed drops=%+v, want the first by (at,id)", replay)
	}
}

// recencyRequirement creates a requirement with one version, confirmed or
// pending, and returns its ID.
func recencyRequirement(t *testing.T, x Fixture, confirm bool) string {
	t.Helper()
	label := core.NewTaskID()
	version := authorityRequirementVersion("Hold event position " + label + ".")
	version.Origin = core.RequirementOriginOperator
	requirement, created, err := x.Backend.CreateRequirement(x.Context, core.Requirement{ID: "req-recency-" + label, Title: "Event position " + label}, version)
	requireOK(t, err)
	if confirm {
		_, _, err = x.Backend.ConfirmRequirementVersion(x.Context, requirement.ID, created.Version)
		requireOK(t, err)
	}
	return requirement.ID
}

// runPlanRevisionRefusalRecency pins the recovery refusal to the newest state
// change by (at,id): a later-committed plan-revision gate with a lower ID still
// holds the order at the decision gate (component-persistence).
func runPlanRevisionRefusalRecency(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{ID: fixtureTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskAwaiting, NextStage: core.StageImplement, CreatedAt: now}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, st.CreateTask(ctx, task))
	order := core.WorkOrder{ID: task.ID + "-implement-1", JobID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now.Add(-2 * time.Hour), QueueDeadline: now.Add(-time.Hour)}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	at := seedTime()
	x.SeedEvents(t, ctx, 0, []core.Event{
		stateChanged(task.ID, core.TaskOrderClaim, at, 30),
		{ID: 20, TaskID: task.ID, Kind: "work_order.plan_revision_requested", At: at.Add(time.Second), Payload: core.JSONPayload(map[string]any{"work_order_id": order.ID, "attempt_id": "attempt-1", "rationale": "The API moved.", "plan_version": 1})},
		stateChanged(task.ID, core.TaskGatePlanRevision, at.Add(2*time.Second), 10),
	})
	want := "work order " + order.ID + " cannot be recovered while task " + task.ID + " awaits the pending plan-revision decision; use the plan-revision decision gate"
	if _, err := RecoverWorkOrder(ctx, st, order.ID, "plan-revision-recency-"+order.ID, time.Hour); err == nil || RefusalDiagnostic(err) != want || core.RefusalCodeOf(err) != core.OrderPlanRevisionPendingCode {
		t.Fatalf("recover err=%v want %q", err, want)
	}
	// The order waited past its stored queue deadline unclaimed and never went
	// stale, so redispatch finds nothing to redispatch. This replaces the
	// retired expectation that redispatch of a queue-clock stale order reached
	// the plan-revision refusal (component-work-orders invariant 5).
	if _, err := RedispatchWorkOrder(ctx, st, order.ID, time.Hour); err == nil || !strings.Contains(err.Error(), "is not stale") {
		t.Fatalf("redispatch err=%v want a waiting order that is not stale", err)
	}
}

// runPendingContextActivationRecency pins confirmation's activation fold: a
// later-committed pending attachment with a lower ID activates over an earlier
// removal with a higher ID (component-persistence).
func runPendingContextActivationRecency(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	requirement := recencyRequirement(t, x, false)
	task := newAggregateTask(t, x)
	at := seedTime()
	x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 20, TaskID: task.ID, Kind: store.TaskContextRequirementRemoved, At: at, Payload: core.JSONPayload(map[string]any{"id": requirement})},
		{ID: 10, TaskID: task.ID, Kind: store.TaskContextRequirementAdded, At: at.Add(time.Second), Payload: core.JSONPayload(map[string]any{"id": requirement, "pending_version": 1, "unconfirmed": true})},
	})
	_, _, err := st.ConfirmRequirementVersion(ctx, requirement, 1)
	requireOK(t, err)
	for _, event := range mustEvents(t, ctx, st, task.ID) {
		if event.Kind == store.TaskContextRequirementActive {
			return
		}
	}
	t.Fatal("confirmation did not activate the pending attachment that is newest by (at,id)")
}

// runEventListPositionOrder pins the ledger lists that return one document's
// or session's history, a verdict's latest record, and a task's interventions
// to (at,id) (component-persistence).
func runEventListPositionOrder(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	at := seedTime()
	seedPair := func(taskID, kind string, payload map[string]any) []int64 {
		t.Helper()
		seeded := x.SeedEvents(t, ctx, 0, []core.Event{
			{ID: 20, TaskID: taskID, Kind: kind, At: at, Payload: core.JSONPayload(payload)},
			{ID: 10, TaskID: taskID, Kind: kind, At: at.Add(time.Second), Payload: core.JSONPayload(payload)},
		})
		return eventIDs(seeded)
	}
	requireOrder := func(name string, events []core.Event, err error, want []int64) {
		t.Helper()
		requireOK(t, err)
		if got := eventIDs(events); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s order=%v want %v by (at,id)", name, got, want)
		}
	}

	design := "design-" + core.NewTaskID()
	want := seedPair("", "system_design.title_changed", map[string]any{"workspace_id": x.Workspace, "document_id": design})
	events, err := st.ListSystemDesignEvents(ctx, design)
	requireOrder("ListSystemDesignEvents", events, err, want)

	// The scoped requirement reads replaced the workspace-wide aggregate and
	// keep its (at, id) order (component-document-corpus).
	requirement := "requirement-" + core.NewTaskID()
	want = seedPair("", "requirement.title_changed", map[string]any{"workspace_id": x.Workspace, "requirement_id": requirement})
	events, err = st.ListRequirementEvents(ctx, requirement)
	requireOrder("ListRequirementEvents", events, err, want)
	byRequirement, err := st.ListRequirementEventsForRequirements(ctx, []string{requirement})
	requireOrder("ListRequirementEventsForRequirements", byRequirement[requirement], err, want)

	categorized := "design-" + core.NewTaskID()
	want = seedPair("", store.SystemDesignCategoryChangedEvent, map[string]any{"workspace_id": x.Workspace, "document_id": categorized})
	events, err = st.ListSystemDesignEvents(ctx, categorized)
	requireOrder("ListSystemDesignEvents category", events, err, want)
	categorized = "requirement-" + core.NewTaskID()
	want = seedPair("", store.RequirementCategoryChangedEvent, map[string]any{"workspace_id": x.Workspace, "requirement_id": categorized})
	events, err = st.ListRequirementEvents(ctx, categorized)
	requireOrder("ListRequirementEvents category", events, err, want)

	reference := "ref-" + core.NewTaskID()
	want = seedPair("", "reference_document.deleted", map[string]any{"workspace_id": x.Workspace, "document_id": reference})
	events, err = st.ListReferenceDocumentEvents(ctx, reference)
	requireOrder("ListReferenceDocumentEvents", events, err, want)

	session := "session-" + core.NewTaskID()
	want = seedPair(newAggregateTask(t, x).ID, "fixture.window", map[string]any{"workspace_id": x.Workspace, "session_id": session})
	events, err = st.(interface {
		ListPlanningSessionEvents(context.Context, string) ([]core.Event, error)
	}).ListPlanningSessionEvents(ctx, session)
	requireOrder("ListPlanningSessionEvents", events, err, want)

	order := newAggregateOrder(t, x)
	verdict := func(rank int64, outcome string, at time.Time) core.Event {
		return core.Event{ID: rank, TaskID: order.TaskID, JobID: order.JobID, Kind: "review.completed", At: at, Payload: core.JSONPayload(map[string]any{"review_work_order_id": order.ID, "verdict": outcome, "review_round": 1, "review_seat": 1})}
	}
	x.SeedEvents(t, ctx, 0, []core.Event{verdict(20, "approve", at), verdict(10, "request_changes", at.Add(time.Second))})
	node := core.LineageNode{Type: core.LineageVerdict, ID: core.VerdictLineageID(order.ID)}
	statuses, err := st.ListLineageNodeStatuses(ctx, []core.LineageNode{node})
	requireOK(t, err)
	if statuses[node].Outcome != "request_changes" {
		t.Fatalf("verdict status=%+v, want the newest review.completed by (at,id)", statuses[node])
	}

	intervened := newAggregateTask(t, x)
	intervene := func(comment string, at time.Time) {
		t.Helper()
		requireOK(t, st.CreateIntervention(store.WithActor(ctx, store.Actor{ID: "operator-window", Role: core.ActorHuman}), core.Intervention{TaskID: intervened.ID, ActorID: "operator-window", ActorRole: core.ActorHuman, Action: core.InterventionRedirect, ReasonCode: "fixture", Comment: comment, At: at}))
	}
	intervene("later", at.Add(time.Second))
	intervene("earlier", at)
	interventions, err := st.ListInterventions(ctx, intervened.ID)
	requireOK(t, err)
	if len(interventions) != 2 || interventions[0].Comment != "earlier" || interventions[1].Comment != "later" {
		t.Fatalf("interventions=%+v, want (at,id) order", interventions)
	}
}

const (
	// compactSnapshotMarker opens the historical design body, so a body that
	// crosses the read appears in the payload bytes.
	compactSnapshotMarker = "compact-snapshot-body-marker:"
	// compactSnapshotBodyBytes is the size of each historical event's design
	// body.
	compactSnapshotBodyBytes = 1 << 20
	// compactReadPayloadBound bounds the compact read's payload bytes. The
	// fixture's compact payloads total a few KiB, and one embedded body alone
	// is 1 MiB.
	compactReadPayloadBound = 64 << 10
)

// runCompactEventReads pins ListCompactEvents against ListEvents over a
// ledger that holds compact work-order events beside historical ones that
// embed snapshot bodies (component-task-lifecycle invariant 51).
// The payload column is the only column that can carry a body, and each
// driver returns exactly the bytes it receives for it, so the payload bytes
// the compact read returns bound what it transferred.
func runCompactEventReads(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("compact-worker"), SessionID: "compact-session", ClientToken: "compact-token", Agent: "claude-code", Model: "claude-opus-5-5", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)

	// A historical work order as releases before the compact projection
	// serialized it: the complete JSON with both snapshot bodies.
	historical := claimed
	historical.Progress = "historical progress before the compact projection"
	historical.GovernanceSnapshot = &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{
		ID: "design-compact-read", Title: "Compact read", Category: "Component design", Version: 3,
		Content: compactSnapshotMarker + strings.Repeat("s", compactSnapshotBodyBytes),
		Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/**"}}},
	}}}
	historical.ServedRequirementSnapshot = []core.ServedRequirementContext{{ID: "req-compact-read", Title: "Compact read", Version: 2}}
	updated := historical
	updated.Progress = "historical update before the compact projection"
	at := seedTime()
	x.SeedEvents(t, ctx, 0, []core.Event{
		{ID: 1, TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.claimed", At: at, Payload: core.JSONPayload(historical)},
		{ID: 2, TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", At: at.Add(time.Second), Payload: core.JSONPayload(updated)},
		// Only work_order.* payloads are projected: this key survives.
		{ID: 3, TaskID: order.TaskID, Kind: "review.completed", At: at.Add(2 * time.Second), Payload: core.JSONPayload(map[string]any{"governance_snapshot": "kept on other kinds", "verdict": "approve", "review_work_order_id": "compact-review"})},
	})

	full, err := st.ListEvents(ctx, order.TaskID)
	requireOK(t, err)
	compact, err := st.ListCompactEvents(ctx, order.TaskID)
	requireOK(t, err)
	if len(compact) != len(full) {
		t.Fatalf("compact read returned %d events, full read %d", len(compact), len(full))
	}

	historicalWant := map[string]json.RawMessage{
		"work_order.claimed": store.CompactEventPayload("work_order.claimed", core.JSONPayload(historical)),
		"work_order.updated": store.CompactEventPayload("work_order.updated", core.JSONPayload(updated)),
	}
	liveWant := store.WorkOrderEventPayload(claimed)

	fullBytes, compactBytes, historicalSeen, compactWorkOrderEvents := 0, 0, 0, 0
	for i := range full {
		f, c := full[i], compact[i]
		if f.ID != c.ID || f.TaskID != c.TaskID || f.JobID != c.JobID || f.Kind != c.Kind || f.ActorID != c.ActorID || f.ActorRole != c.ActorRole || !f.At.Equal(c.At) {
			t.Fatalf("event %d identity differs: full=%+v compact=%+v", i, eventIdentity(f), eventIdentity(c))
		}
		fullBytes += len(f.Payload)
		compactBytes += len(c.Payload)
		if bytes.Contains(c.Payload, []byte(compactSnapshotMarker)) {
			t.Fatalf("compact %s event %d carries the snapshot body", c.Kind, c.ID)
		}
		want := exactJSON(t, f.Payload)
		if strings.HasPrefix(f.Kind, "work_order.") {
			if fields, ok := want.(map[string]any); ok {
				delete(fields, "governance_snapshot")
				delete(fields, "served_requirement_snapshot")
			}
		}
		if got := exactJSON(t, c.Payload); !reflect.DeepEqual(got, want) {
			t.Fatalf("compact %s event %d payload=%v, want the full payload without snapshot keys %v", c.Kind, c.ID, got, want)
		}
		if bytes.Contains(f.Payload, []byte(compactSnapshotMarker)) {
			historicalSeen++
			if got, want := exactJSON(t, c.Payload), exactJSON(t, historicalWant[f.Kind]); !reflect.DeepEqual(got, want) {
				t.Fatalf("historical %s event %d decodes to %v, want CompactEventPayload %v", f.Kind, f.ID, got, want)
			}
		} else if strings.HasPrefix(f.Kind, "work_order.") {
			compactWorkOrderEvents++
			if f.Kind == "work_order.claimed" {
				if got, want := exactJSON(t, f.Payload), exactJSON(t, liveWant); !reflect.DeepEqual(got, want) {
					t.Fatalf("live %s event %d decodes to %v, want WorkOrderEventPayload %v", f.Kind, f.ID, got, want)
				}
			}
		}

		if f.Kind == "review.completed" && !bytes.Contains(c.Payload, []byte("kept on other kinds")) {
			t.Fatalf("compact read projected a review.completed payload: %s", c.Payload)
		}
	}
	if historicalSeen != 2 || compactWorkOrderEvents == 0 {
		t.Fatalf("fixture read %d historical and %d compact work-order events, want 2 and at least 1", historicalSeen, compactWorkOrderEvents)
	}
	if fullBytes <= 2*compactSnapshotBodyBytes {
		t.Fatalf("full read payloads total %d bytes, want the two embedded bodies (> %d)", fullBytes, 2*compactSnapshotBodyBytes)
	}
	if compactBytes >= compactReadPayloadBound {
		t.Fatalf("compact read payloads total %d bytes, want < %d", compactBytes, compactReadPayloadBound)
	}

	// Every fold the switched consumers run sees the same facts.
	task, err := st.GetTask(ctx, order.TaskID)
	requireOK(t, err)
	orders, err := st.ListTaskWorkOrders(ctx, order.TaskID)
	requireOK(t, err)
	now := at.Add(time.Hour)
	recovery := config.DefaultRecoveryPolicy()
	flow := store.FoldTaskFlow(full, nextaction.NextAction{}, recovery, now)
	if encoded := string(core.JSONPayload(flow)); !strings.Contains(encoded, historical.Progress) {
		t.Fatalf("task flow does not fold the historical events: %s", encoded)
	}
	requireSameFold(t, "FoldTaskFlow", flow, store.FoldTaskFlow(compact, nextaction.NextAction{}, recovery, now))
	requireSameFold(t, "FilterFactoryActs", store.FilterFactoryActs(full, time.Time{}, 100), store.FilterFactoryActs(compact, time.Time{}, 100))
	requireSameFold(t, "FoldNextActionHistory", store.FoldNextActionHistory(full, orders), store.FoldNextActionHistory(compact, orders))
	requireSameFold(t, "PlanRevisionGateState", foldResults(store.PlanRevisionGateState(task, full)), foldResults(store.PlanRevisionGateState(task, compact)))
	requireSameFold(t, "CurrentReviewOrders", store.CurrentReviewOrders(orders, full), store.CurrentReviewOrders(orders, compact))
	requireSameFold(t, "InterruptedReviewRecoveryNeeded", store.InterruptedReviewRecoveryNeeded(task, orders, full), store.InterruptedReviewRecoveryNeeded(task, orders, compact))
	requireSameFold(t, "ReviewRecoveryNeeded", store.ReviewRecoveryNeeded(orders, full), store.ReviewRecoveryNeeded(orders, compact))
	requireSameFold(t, "ReviewVerdictDiagnostics", store.ReviewVerdictDiagnostics(orders, full, now), store.ReviewVerdictDiagnostics(orders, compact, now))
	requireSameFold(t, "MergeConflictDispatchState", store.MergeConflictDispatchState(full, "", "", orders), store.MergeConflictDispatchState(compact, "", "", orders))
	requireSameFold(t, "ActiveTaskContextReferences", foldResults(store.ActiveTaskContextReferences(full)), foldResults(store.ActiveTaskContextReferences(compact)))
	requireSameFold(t, "AtMergeGate", store.AtMergeGate(task, full), store.AtMergeGate(task, compact))
	requireSameFold(t, "LatestForgeFailure", store.LatestForgeFailure(full), store.LatestForgeFailure(compact))
	// The checkpoint match binds the retained attempt to its claim event.
	retained := claimed
	retained.LastAttemptID = claimed.AttemptID
	claim := core.WorkOrderClaimIdentity{WorkerID: claimed.WorkerID, ClaimantID: claimed.ClaimantID, SessionID: claimed.SessionID}
	matched := 0
	for i := range full {
		want := store.ReleasedCheckpointClaimEventMatches(full[i], retained, claim)
		if got := store.ReleasedCheckpointClaimEventMatches(compact[i], retained, claim); got != want {
			t.Fatalf("ReleasedCheckpointClaimEventMatches(event %d) compact=%v full=%v", full[i].ID, got, want)
		}
		if want {
			matched++
		}
	}
	if matched == 0 {
		t.Fatal("no claimed event matched the claim identity on either read")
	}
}

type compactEventIdentity struct {
	ID                                 int64
	TaskID, JobID, Kind, ActorID, Role string
	At                                 time.Time
}

func eventIdentity(e core.Event) compactEventIdentity {
	return compactEventIdentity{e.ID, e.TaskID, e.JobID, e.Kind, e.ActorID, string(e.ActorRole), e.At}
}

// exactJSON decodes payload keeping each number's exact text, so a changed
// numeric rendering is a difference.
func exactJSON(t *testing.T, payload json.RawMessage) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode payload %q: %v", payload, err)
	}
	return value
}

func foldResults(values ...any) []any { return values }

func requireSameFold(t *testing.T, name string, full, compact any) {
	t.Helper()
	if !reflect.DeepEqual(full, compact) {
		t.Fatalf("%s differs between the reads:\nfull:    %#v\ncompact: %#v", name, full, compact)
	}
}

// dispatchFailureSteps lists a task's dispatch.failed events, by job ID and
// error, and its state changes, by command, in event order.
func dispatchFailureSteps(t *testing.T, ctx context.Context, st store.Store, taskID string) []string {
	t.Helper()
	steps := []string{}
	for _, event := range mustEvents(t, ctx, st, taskID) {
		var payload struct {
			store.DispatchFailure
			Command string `json:"command"`
		}
		switch event.Kind {
		case store.DispatchFailedEventKind:
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			steps = append(steps, "failed "+payload.JobID+": "+payload.Error)
		case "task.state_changed":
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			steps = append(steps, payload.Command)
		}
	}
	return steps
}

// runDispatchFailureOnce pins the final dispatch failure evidence: one
// dispatch.failed for each queue job, whatever its attempt number, with the
// first recorded error, and before dispatch.fail_final's state change
// (component-durable-queue rule 9).
func runDispatchFailureOnce(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	requireSteps := func(t *testing.T, taskID string, want ...string) {
		t.Helper()
		if got := dispatchFailureSteps(t, ctx, st, taskID); !slices.Equal(got, want) {
			t.Fatalf("steps=%q, want %q", got, want)
		}
	}
	failure := func(jobID, message string) store.DispatchFailure {
		return store.DispatchFailure{JobID: jobID, Attempt: 6, MaxAttempts: 6, Error: message}
	}
	final := func(f store.DispatchFailure) taskops.Command {
		return taskops.Command{Kind: core.TaskDispatchFailFinal, RecoveryStage: core.StageImplement, ProjectStages: true,
			FailureMessage: f.Error, Attempt: f.Attempt, MaxAttempts: f.MaxAttempts, FailureJobID: f.JobID}
	}
	perform := func(t *testing.T, taskID string, command taskops.Command) {
		t.Helper()
		_, err := taskops.New(st).Perform(ctx, taskID, command)
		requireOK(t, err)
	}
	// newTask returns a queued task and the steps its creation recorded.
	newTask := func(t *testing.T) (string, []string) {
		t.Helper()
		task := newAggregateTask(t, x)
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if current.State == core.TaskRunning {
			perform(t, task.ID, taskops.Command{Kind: core.TaskStageBounce, NextStage: core.StageImplement, ProjectStages: true})
		}
		return task.ID, dispatchFailureSteps(t, ctx, st, task.ID)
	}

	t.Run("competing records leave one failure", func(t *testing.T) {
		id, before := newTask(t)
		const writers = 6
		recorded, errs := make([]store.DispatchFailure, writers), make([]error, writers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range 5 {
					recorded[i], errs[i] = st.RecordDispatchFailure(ctx, id, failure("job@1", "writer "+string(rune('a'+i))))
					if !errors.Is(errs[i], store.ErrRetryable) {
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		for i := range writers {
			requireOK(t, errs[i])
			if recorded[i] != recorded[0] {
				t.Fatalf("writer %d saw %+v, writer 0 saw %+v", i, recorded[i], recorded[0])
			}
		}
		requireSteps(t, id, append(before, "failed job@1: "+recorded[0].Error)...)
	})
	t.Run("replay keeps the first error and each job has its own", func(t *testing.T) {
		id, before := newTask(t)
		if _, found, err := st.GetDispatchFailure(ctx, id, "job@1"); err != nil || found {
			t.Fatalf("lookup before any failure found=%t err=%v", found, err)
		}
		// A failure that names no job belongs to an earlier attempt or release.
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: id, Kind: store.DispatchFailedEventKind, Payload: core.JSONPayload(map[string]any{"attempt": 6, "max_attempts": 6, "error": "unkeyed"})}))
		first := failure("job@1", "original")
		for _, message := range []string{"original", "rescued"} {
			got, err := st.RecordDispatchFailure(ctx, id, failure("job@1", message))
			requireOK(t, err)
			if got != first {
				t.Fatalf("recorded=%+v, want %+v", got, first)
			}
		}
		got, err := st.RecordDispatchFailure(ctx, id, failure("job@2", "second generation"))
		requireOK(t, err)
		if got.JobID != "job@2" || got.Error != "second generation" {
			t.Fatalf("second job recorded=%+v", got)
		}
		if got, found, err := st.GetDispatchFailure(ctx, id, "job@1"); err != nil || !found || got != first {
			t.Fatalf("lookup=%+v found=%t err=%v, want %+v", got, found, err, first)
		}
		requireSteps(t, id, append(before, "failed : unkeyed", "failed job@1: original", "failed job@2: second generation")...)
	})
	t.Run("lookup returns the first failure by (at,id)", func(t *testing.T) {
		id, _ := newTask(t)
		at := seedTime()
		later, earlier := failure("job@1", "later").Event(id), failure("job@1", "earlier").Event(id)
		later.ID, later.At = 10, at.Add(time.Second)
		earlier.ID, earlier.At = 20, at
		x.SeedEvents(t, ctx, 0, []core.Event{earlier, later})
		if got, found, err := st.GetDispatchFailure(ctx, id, "job@1"); err != nil || !found || got.Error != "earlier" {
			t.Fatalf("lookup=%+v found=%t err=%v, want the earlier failure", got, found, err)
		}
	})
	t.Run("the final command records an absent failure before its state change", func(t *testing.T) {
		id, before := newTask(t)
		perform(t, id, final(failure("job@1", "repair")))
		requireSteps(t, id, append(before, "failed job@1: repair", "dispatch.fail_final")...)
		// The command's own record is the job's failure for later callers.
		got, err := st.RecordDispatchFailure(ctx, id, failure("job@1", "rescued"))
		requireOK(t, err)
		if got.Error != "repair" {
			t.Fatalf("recorded=%+v, want the command's failure", got)
		}
		requireSteps(t, id, append(before, "failed job@1: repair", "dispatch.fail_final")...)
	})
	t.Run("the final command repeats no recorded failure", func(t *testing.T) {
		id, before := newTask(t)
		_, err := st.RecordDispatchFailure(ctx, id, failure("job@1", "original"))
		requireOK(t, err)
		perform(t, id, final(failure("job@1", "another reason")))
		requireSteps(t, id, append(before, "failed job@1: original", "dispatch.fail_final")...)
	})
	t.Run("a command without a job keeps its evidence", func(t *testing.T) {
		id, before := newTask(t)
		retry := final(failure("", "attempt failed"))
		retry.Kind, retry.NextStage, retry.RecoveryStage = core.TaskDispatchFailRetry, core.StageImplement, ""
		perform(t, id, retry)
		perform(t, id, final(failure("", "unkeyed")))
		requireSteps(t, id, append(before, "dispatch.fail_retry", "failed : attempt failed", "failed : unkeyed", "dispatch.fail_final")...)
		silent, before := newTask(t)
		perform(t, silent, final(store.DispatchFailure{JobID: "job@1"}))
		requireSteps(t, silent, append(before, "dispatch.fail_final")...)
	})
	t.Run("a refused command records nothing", func(t *testing.T) {
		id, before := newTask(t)
		perform(t, id, final(store.DispatchFailure{}))
		if _, err := taskops.New(st).Perform(ctx, id, final(failure("job@1", "too late"))); err == nil {
			t.Fatal("a parked task accepted dispatch.fail_final")
		}
		if _, err := st.RecordDispatchFailure(ctx, id, failure("", "no job")); err == nil {
			t.Fatal("a failure without a job was recorded")
		}
		if _, err := st.RecordDispatchFailure(ctx, "missing-"+core.NewTaskID(), failure("job@1", "no task")); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing task err=%v", err)
		}
		requireSteps(t, id, append(before, "dispatch.fail_final")...)
	})
}
