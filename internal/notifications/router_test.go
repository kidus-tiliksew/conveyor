package notifications

// The task hook seam, the occurrence identity rule, and the trigger rules
// (component-operator-notifications invariants 8, 9, 13, and 14, Category
// mapping; req-operator-notifications AC-2.1, AC-2.2; review findings 1 and
// 2). Failure messages print fixed labels and counts.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// scriptedTasks serves each task's state after a write.
type scriptedTasks struct {
	after  map[string]TaskState
	reads  map[string]int
	clocks []time.Time
	err    error
}

func (s *scriptedTasks) read(_ context.Context, taskID string, now time.Time) (TaskState, error) {
	s.clocks = append(s.clocks, now)
	if s.err != nil {
		return TaskState{}, s.err
	}
	s.reads[taskID]++
	return s.after[taskID], nil
}

func newWatchFixture(t *testing.T) (*Router, *fakeQueue, *scriptedTasks) {
	t.Helper()
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service, _ := newTestService(st, q)
	tasks := &scriptedTasks{after: map[string]TaskState{}, reads: map[string]int{}}
	service.Tasks = tasks.read
	return service, q, tasks
}

// write simulates a store write under the watch: it appends the named task
// events into the context's collector, as each backend's event writer does.
func write(ctx context.Context, events ...core.Event) {
	for _, event := range events {
		store.NoteCommittedTaskEvent(ctx, event)
	}
}

// live is a task state whose live occurrence is occurrence.
func live(reason, occurrence string) TaskState {
	return TaskState{Workspace: "ws", Title: "Task title", State: core.TaskRunning, Reason: reason, Occurrence: occurrence}
}

func TestWatchTasksTriggerTable(t *testing.T) {
	cases := []struct {
		label    string
		after    TaskState
		events   []core.Event
		writeErr error
		wantKey  string
	}{
		{"a write that commits the live gate opening notifies", live("plan_approval", "event-41"), []core.Event{{TaskID: "t1", ID: 41, Kind: "task.state_changed", ActorID: "user:usr_a", ActorRole: core.ActorHuman}}, nil, "notif:ws:task:t1:plan_approval:event-41:op"},
		{"a same-reason replacement this write opened notifies", live("job_failure", "event-50"), []core.Event{{TaskID: "t1", ID: 50, Kind: "task.state_changed"}}, nil, "notif:ws:task:t1:job_failure:event-50:op"},
		{"an unrelated write while another write opened the reason notifies nobody", live("plan_approval", "event-60"), []core.Event{{TaskID: "t1", ID: 61, Kind: "pull_request.opened"}}, nil, ""},
		{"a write that leaves an open occurrence open notifies nobody", live("check_hold", "event-70"), []core.Event{{TaskID: "t1", ID: 72, Kind: "merge.check_hold"}}, nil, ""},
		{"a reason in no category notifies nobody", live("review_recovery", "event-80"), []core.Event{{TaskID: "t1", ID: 80, Kind: "x"}}, nil, ""},
		{"a failed write notifies nobody", live("job_failure", "event-90"), []core.Event{{TaskID: "t1", ID: 90, Kind: "task.state_changed"}}, errors.New("refused"), ""},
		{"parked notifies as a failure", TaskState{Workspace: "ws", State: core.TaskParked, Reason: "dispatch_exhausted", Occurrence: "event-46"}, []core.Event{{TaskID: "t1", ID: 46, Kind: "task.state_changed"}}, nil, "notif:ws:task:t1:parked:event-46:op"},
		{"the first merge is a completion", TaskState{Workspace: "ws", State: core.TaskMerged, Reason: "terminal", Occurrence: "event-48"}, []core.Event{{TaskID: "t1", ID: 48, Kind: "task.state_changed"}}, nil, "notif:ws:task:t1:merged:event-48:op"},
		{"a closed task is no completion", TaskState{Workspace: "ws", State: core.TaskClosed, Reason: "terminal"}, []core.Event{{TaskID: "t1", ID: 49, Kind: "task.state_changed"}}, nil, ""},
		{"no committed opening notifies nobody", live("stalled", ""), []core.Event{{TaskID: "t1", ID: 51, Kind: "x"}}, nil, ""},
		{"an event of another task does not open this one", live("plan_approval", "event-52"), []core.Event{{TaskID: "t2", ID: 52, Kind: "task.state_changed"}}, nil, ""},
	}
	for _, c := range cases {
		service, q, tasks := newWatchFixture(t)
		tasks.after["t1"] = c.after
		ctx, done := service.WatchTasks(t.Context(), "t1")
		write(ctx, c.events...)
		done(c.writeErr)
		jobs := q.ofKind("email_send")
		if c.wantKey == "" {
			if len(jobs) != 0 {
				t.Errorf("%s: emails = %d, want 0", c.label, len(jobs))
			}
			continue
		}
		if len(jobs) != 1 || jobs[0].key != c.wantKey {
			t.Errorf("%s: emails = %d, want one with the occurrence key", c.label, len(jobs))
		}
	}
}

func TestWatchTasksClaimFailureIdentityFromTheWriterResult(t *testing.T) {
	record := core.WorkOrderClaimFailure{WorkOrderID: "o1", FirstFailedAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	occurrence := ClaimFailureOccurrence(record)
	service, q, tasks := newWatchFixture(t)
	tasks.after["t1"] = live("stalled", occurrence)
	ctx, done := service.WatchTasks(t.Context(), "t1")
	NoteOpening(ctx, "t1", occurrence)
	done(nil)
	if jobs := q.ofKind("email_send"); len(jobs) != 1 || !strings.Contains(jobs[0].key, ":stalled:"+occurrence+":") {
		t.Fatalf("a claim-failure stall the write's record names did not notify once")
	}
	service, q, tasks = newWatchFixture(t)
	tasks.after["t1"] = live("stalled", occurrence)
	_, done = service.WatchTasks(t.Context(), "t1")
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("a claim-failure stall no write result names notified")
	}
}

func event(id int64, kind, jobID string, payload any) core.Event {
	raw, _ := json.Marshal(payload)
	return core.Event{ID: id, Kind: kind, JobID: jobID, Payload: raw}
}

func transition(id int64, to core.TaskState, command core.TaskCommand) core.Event {
	return event(id, "task.state_changed", "", map[string]any{"to": to, "command": command})
}

func TestLiveOccurrenceTable(t *testing.T) {
	cases := []struct {
		label  string
		reason string
		order  string
		events []core.Event
		want   string
	}{
		{"a gate's newest entry is live", "plan_approval", "", []core.Event{transition(1, core.TaskAwaiting, core.TaskGateSpec), transition(2, core.TaskQueued, core.TaskInterventionApproveSpec), transition(3, core.TaskAwaiting, core.TaskGateSpec)}, "event-3"},
		{"another gate's entry is not this gate", "plan_approval", "", []core.Event{transition(1, core.TaskAwaiting, core.TaskGateSpec), transition(2, core.TaskAwaiting, core.TaskGateMerge)}, "event-1"},
		{"a parked task parked again is a new park", ReasonParked, "", []core.Event{transition(1, core.TaskParked, core.TaskTriagePark), transition(2, core.TaskQueued, core.TaskRecover), transition(3, core.TaskParked, core.TaskDispatchFailFinal)}, "event-3"},
		{"a changed hold keeps the hold's first event", "check_hold", "", []core.Event{event(1, "merge.check_hold", "", nil), event(2, "merge.check_hold", "", nil)}, "event-1"},
		{"a hold after a clear is a new hold", "check_hold", "", []core.Event{event(1, "merge.check_hold", "", nil), event(2, "merge.check_hold_cleared", "", nil), event(3, "merge.check_hold", "", nil)}, "event-3"},
		{"a second dependency marker keeps the first", "dependency_unsatisfiable", "", []core.Event{event(4, "task.dependency_unsatisfiable", "", nil), event(9, "task.dependency_unsatisfiable", "", nil)}, "event-4"},
		{"a stall of the named order starts at its first opening since its claim", "stalled", "o1", []core.Event{event(1, "work_order.created", "o1", nil), event(2, "work_order.claimed", "o1", nil), event(3, "work_order.timed_out", "o1", nil), event(4, "work_order.released", "o2", nil)}, "event-3"},
		{"an execution timeout of a claimed order opens a stall", "stalled", "o1", []core.Event{event(2, "work_order.claimed", "o1", nil), event(5, "work_order.timed_out", "o1", nil)}, "event-5"},
		{"a checkpoint release of the named order", "agent_question", "o1", []core.Event{event(1, "work_order.released", "o1", nil), event(7, "work_order.released", "o2", nil)}, "event-1"},
		{"events out of order are read by ID", "merge_conflict", "", []core.Event{event(8, "merge.conflict_dispatch_exhausted", "", nil), event(3, "merge.conflict_dispatch_exhausted", "", nil)}, "event-3"},
		{"no opening", "forge_failure", "", []core.Event{event(1, "merge.requested", "", nil)}, ""},
		{"a reason with no rule", "working", "", []core.Event{event(1, "task.state_changed", "", nil)}, ""},
	}
	for _, c := range cases {
		if got := LiveOccurrence(c.reason, c.order, c.events); got != c.want {
			t.Errorf("%s: live = %q, want %q", c.label, got, c.want)
		}
	}
}

func TestWatchTasksCategoryMapping(t *testing.T) {
	approvals := []string{"plan_approval", "plan_revision", "merge_approval", "merge_execution", "agent_question", "verification_disposition"}
	failures := []string{"job_failure", "review_bounce_limit", "check_hold", "merge_conflict", "forge_failure", "stalled", "dependency_unsatisfiable", "parked", "dispatch_exhausted"}
	none := []string{"review_recovery", "working", "queued", "blocked", "retrying", "merging", "terminal", ""}
	for _, kind := range approvals {
		if _, category, ok := TaskReasonCategory(kind); !ok || category != CategoryApprovals {
			t.Errorf("%s is not an approval", kind)
		}
	}
	for _, kind := range failures {
		if _, category, ok := TaskReasonCategory(kind); !ok || category != CategoryFailures {
			t.Errorf("%s is not a failure", kind)
		}
		reason, _, _ := TaskReasonCategory(kind)
		if _, ruled := occurrenceRules[reason]; !ruled {
			t.Errorf("%s has no occurrence rule", kind)
		}
	}
	for _, kind := range approvals {
		if _, ruled := occurrenceRules[kind]; !ruled {
			t.Errorf("%s has no occurrence rule", kind)
		}
	}
	for _, kind := range none {
		if _, _, ok := TaskReasonCategory(kind); ok {
			t.Errorf("%s notifies but is in no category", kind)
		}
	}
}

func TestWatchTasksActorAndAssignee(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	after := live("plan_approval", "event-5")
	after.Assignee = "op"
	tasks.after["t1"] = after
	ctx, done := service.WatchTasks(t.Context(), "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 5, Kind: "x", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("the person who made the opening write was notified")
	}
	service, q, tasks = newWatchFixture(t)
	service.Store.(*fakeStore).prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeAssignedToMe, nil)
	after.Occurrence = "event-6"
	tasks.after["t1"] = after
	ctx, done = service.WatchTasks(t.Context(), "t1")
	// The opening event's actor is the actor, not the write's last event.
	write(ctx, core.Event{TaskID: "t1", ID: 6, Kind: "x", ActorID: "system:clock", ActorRole: core.ActorSystem},
		core.Event{TaskID: "t1", ID: 7, Kind: "y", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	if len(q.jobs) != 1 {
		t.Fatalf("the assignee with assigned_to_me was not notified of the task's own reason")
	}
}

func TestWatchTasksNestedWatchNotifiesOnce(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.after["t1"] = live("merge_approval", "event-9")
	outer, outerDone := service.WatchTasks(t.Context(), "t1")
	inner, innerDone := service.WatchTasks(outer, "t1")
	write(inner, core.Event{TaskID: "t1", ID: 9, Kind: "x"})
	innerDone(nil)
	outerDone(nil)
	if got := len(q.jobs); got != 1 {
		t.Fatalf("a write inside another watch of the same task notified %d times, want 1", got)
	}
	if !strings.Contains(q.jobs[0].key, "event-9") {
		t.Fatalf("the outer watch did not see the inner write's event")
	}
}

func TestWatchTasksDependentsFromTheWriteResult(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	service.Store.(*fakeStore).member("ws", "other", "other@example.test", core.WorkspaceRoleOperator)
	tasks.after["blocker"] = TaskState{Workspace: "ws", State: core.TaskClosed, Reason: "terminal"}
	tasks.after["dep"] = TaskState{Workspace: "ws", State: core.TaskQueued, Reason: "dependency_unsatisfiable", Title: "Dependent", Occurrence: "event-21"}
	tasks.after["unrelated"] = TaskState{Workspace: "ws", State: core.TaskQueued, Reason: "queued"}
	ctx, done := service.WatchTasks(t.Context(), "blocker")
	write(ctx,
		core.Event{TaskID: "blocker", ID: 20, Kind: "task.state_changed"},
		core.Event{TaskID: "dep", ID: 21, Kind: "task.dependency_unsatisfiable", ActorID: "user:op", ActorRole: core.ActorHuman},
		core.Event{TaskID: "unrelated", ID: 22, Kind: "task.dependency_unsatisfiable"})
	done(nil)
	jobs := q.ofKind("email_send")
	if len(jobs) != 1 || !strings.Contains(jobs[0].key, "task:dep:dependency_unsatisfiable:event-21") || !strings.HasSuffix(jobs[0].key, ":other") {
		t.Fatalf("the dependent the write marked was not notified once, without its actor (%d emails)", len(jobs))
	}
	// A second blocker closes: the dependent's live occurrence is still the
	// first marker, so the second marker notifies nobody.
	ctx, done = service.WatchTasks(t.Context(), "blocker2")
	write(ctx, core.Event{TaskID: "dep", ID: 31, Kind: "task.dependency_unsatisfiable"})
	done(nil)
	if len(q.ofKind("email_send")) != 1 {
		t.Fatalf("a second marker on an unsatisfiable dependent notified again")
	}
}

func TestWatchTasksReadFailureAndDisabled(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.err = errors.New("read failed")
	ctx, done := service.WatchTasks(t.Context(), "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 1, Kind: "x"})
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("a watch whose read failed notified")
	}
	service.MailEnabled = false
	tasks.err = nil
	tasks.reads = map[string]int{}
	_, done = service.WatchTasks(t.Context(), "t1")
	done(nil)
	if len(tasks.reads) != 0 {
		t.Fatalf("a watch with mail disabled read the task")
	}
}

func TestWatchNewTasksAndHeldRouting(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.after["new"] = live("plan_approval", "event-2")
	ctx, done := service.WatchNewTasks(t.Context(), "new")
	write(ctx, core.Event{TaskID: "new", ID: 2, Kind: "task.created"})
	done(nil)
	if len(q.jobs) != 1 || tasks.reads["new"] != 1 {
		t.Fatalf("a task created at its plan gate did not notify once after one read")
	}
	// A plan gate a later write opened is not the create write's.
	tasks.after["queued"] = live("plan_approval", "event-8")
	ctx, done = service.WatchNewTasks(t.Context(), "queued")
	write(ctx, core.Event{TaskID: "queued", ID: 3, Kind: "task.created"})
	done(nil)
	if len(q.jobs) != 1 {
		t.Fatalf("a create write was credited with a gate a later write opened")
	}

	service, q, tasks = newWatchFixture(t)
	tasks.after["t1"] = live("check_hold", "event-3")
	locked, release := service.HoldUntilUnlocked(t.Context())
	ctx, done = service.WatchTasks(locked, "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 3, Kind: "merge.check_hold"})
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("a watch inside the lock routed before the lock was released")
	}
	release()
	if len(q.jobs) != 1 {
		t.Fatalf("the held notification was not routed after release")
	}
}

func TestWatchTasksReadsAtTheClockTheWatchStarted(t *testing.T) {
	service, _, tasks := newWatchFixture(t)
	calls := 0
	service.Now = func() time.Time {
		calls++
		return testNow.Add(time.Duration(calls) * time.Minute)
	}
	tasks.after["t1"] = live("working", "")
	_, done := service.WatchTasks(t.Context(), "t1")
	done(nil)
	if len(tasks.clocks) != 1 || !tasks.clocks[0].Equal(testNow.Add(time.Minute)) {
		t.Fatalf("reads = %d, want one at the clock the watch started", len(tasks.clocks))
	}
}

// StoreTaskStates passes the live trusted-author resolver to the next-action
// read, as the HTTP and dispatch reads do, so an enforcing task's approval
// reason reads the same everywhere (CodeRabbit thread on router.go;
// req-risk-based-review AC-9.3).
func TestStoreTaskStatesPassesTheTrustedAuthors(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "ws")
	st := store.NewMemory()
	task := core.Task{ID: "enforcing", Workspace: "ws", Repo: "app", Title: "Enforcing", State: core.TaskApproved, PolicyVersion: 1, CreatedAt: time.Now()}
	task.SetupContract.Risk = &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal("create task failed")
	}
	calls := 0
	read := StoreTaskStates(st, func(_ context.Context, got core.Task) ([]string, error) {
		if got.ID == task.ID {
			calls++
		}
		return []string{"trusted-author"}, nil
	})
	if _, err := read(ctx, task.ID, time.Now()); err != nil {
		t.Fatal("task state read failed")
	}
	if calls != 1 {
		t.Fatalf("trusted-author resolver calls = %d, want 1", calls)
	}
	failing := StoreTaskStates(st, func(context.Context, core.Task) ([]string, error) { return nil, errors.New("config read failed") })
	if _, err := failing(ctx, task.ID, time.Now()); err == nil {
		t.Fatal("a failed trusted-author read did not fail the task state read")
	}
}
