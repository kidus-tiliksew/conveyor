package notifications

// The task hook seam and the trigger rules (component-operator-notifications
// invariants 13 and 14, Category mapping; req-operator-notifications AC-2.1,
// AC-2.2). Failure messages print fixed labels and counts.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// scriptedTasks serves a task's state before and after a write: the first
// read of each task returns before, every later read returns after.
type scriptedTasks struct {
	before, after map[string]TaskState
	reads         map[string]int
	clocks        []time.Time
	err           error
}

func (s *scriptedTasks) read(_ context.Context, taskID string, now time.Time) (TaskState, error) {
	s.clocks = append(s.clocks, now)
	if s.err != nil {
		return TaskState{}, s.err
	}
	s.reads[taskID]++
	if s.reads[taskID] == 1 {
		if state, ok := s.before[taskID]; ok {
			return state, nil
		}
	}
	return s.after[taskID], nil
}

func newWatchFixture(t *testing.T) (*Service, *fakeQueue, *scriptedTasks) {
	t.Helper()
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service, _ := newTestService(st, q)
	tasks := &scriptedTasks{before: map[string]TaskState{}, after: map[string]TaskState{}, reads: map[string]int{}}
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

func state(reason string) TaskState {
	return TaskState{Workspace: "ws", Title: "Task title", State: core.TaskRunning, Reason: reason}
}

func TestWatchTasksTriggerTable(t *testing.T) {
	cases := []struct {
		label    string
		before   TaskState
		after    TaskState
		event    *core.Event
		writeErr error
		wantKey  string
		wantCat  string
	}{
		{"a write that opens a gate notifies", state("working"), state("plan_approval"), &core.Event{TaskID: "t1", ID: 41, Kind: "task.transitioned", ActorID: "user:usr_a", ActorRole: core.ActorHuman}, nil, "notif:ws:task:t1:plan_approval:event-41:op", CategoryApprovals},
		{"a write that leaves the reason open notifies nobody", state("plan_approval"), state("plan_approval"), &core.Event{TaskID: "t1", ID: 42, Kind: "x"}, nil, "", ""},
		{"a secondary reason only notifies nobody", state("working"), state("queued"), &core.Event{TaskID: "t1", ID: 43, Kind: "x"}, nil, "", ""},
		{"review_recovery notifies nobody", state("working"), state("review_recovery"), &core.Event{TaskID: "t1", ID: 44, Kind: "x"}, nil, "", ""},
		{"a failed write notifies nobody", state("working"), state("job_failure"), &core.Event{TaskID: "t1", ID: 45, Kind: "x"}, errors.New("refused"), "", ""},
		{"parked notifies as a failure", state("working"), TaskState{Workspace: "ws", State: core.TaskParked, Reason: "dispatch_exhausted"}, &core.Event{TaskID: "t1", ID: 46, Kind: "x"}, nil, "notif:ws:task:t1:parked:event-46:op", CategoryFailures},
		{"parked to dispatch_exhausted is the same occurrence", TaskState{Workspace: "ws", State: core.TaskParked, Reason: "parked"}, TaskState{Workspace: "ws", State: core.TaskParked, Reason: "dispatch_exhausted"}, &core.Event{TaskID: "t1", ID: 47, Kind: "x"}, nil, "", ""},
		{"the first merge is a completion", state("merging"), TaskState{Workspace: "ws", State: core.TaskMerged, Reason: "terminal"}, &core.Event{TaskID: "t1", ID: 48, Kind: "merge.confirmed"}, nil, "notif:ws:task:t1:merged:event-48:op", CategoryCompletions},
		{"a closed task is no completion", state("working"), TaskState{Workspace: "ws", State: core.TaskClosed, Reason: "terminal"}, &core.Event{TaskID: "t1", ID: 49, Kind: "x"}, nil, "", ""},
		{"a write with no event names the order", state("working"), TaskState{Workspace: "ws", State: core.TaskRunning, Reason: "stalled", OrderID: "o1"}, nil, nil, "notif:ws:task:t1:stalled:order-o1:op", CategoryFailures},
		{"a write with no event and no order notifies nobody", state("working"), state("stalled"), nil, nil, "", ""},
		{"a change of time alone notifies nobody", state("stalled"), state("stalled"), nil, nil, "", ""},
	}
	for _, c := range cases {
		service, q, tasks := newWatchFixture(t)
		tasks.before["t1"], tasks.after["t1"] = c.before, c.after
		ctx, done := service.WatchTasks(t.Context(), "t1")
		if c.event != nil {
			write(ctx, *c.event)
		}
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
			continue
		}
		if !strings.Contains(jobs[0].args.(interface{ UniqueKey() string }).UniqueKey(), "task:t1") {
			t.Errorf("%s: key does not hold the task", c.label)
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
	}
	for _, kind := range none {
		if _, _, ok := TaskReasonCategory(kind); ok {
			t.Errorf("%s notifies but is in no category", kind)
		}
	}
}

func TestWatchTasksActorAndAssignee(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.before["t1"] = state("working")
	after := state("plan_approval")
	after.Assignee = "op"
	tasks.after["t1"] = after
	ctx, done := service.WatchTasks(t.Context(), "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 5, Kind: "x", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("the person who made the change was notified")
	}
	service, q, tasks = newWatchFixture(t)
	service.Store.(*fakeStore).prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeAssignedToMe, nil)
	tasks.before["t1"], tasks.after["t1"] = state("working"), after
	ctx, done = service.WatchTasks(t.Context(), "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 6, Kind: "x", ActorID: "system:clock", ActorRole: core.ActorSystem})
	done(nil)
	if len(q.jobs) != 1 {
		t.Fatalf("the assignee with assigned_to_me was not notified of the task's own reason")
	}
}

func TestWatchTasksNestedWatchNotifiesOnce(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.before["t1"], tasks.after["t1"] = state("working"), state("merge_approval")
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
	tasks.before["blocker"] = TaskState{Workspace: "ws", State: core.TaskRunning, Reason: "working"}
	tasks.after["blocker"] = TaskState{Workspace: "ws", State: core.TaskClosed, Reason: "terminal"}
	tasks.after["dep"] = TaskState{Workspace: "ws", State: core.TaskQueued, Reason: "dependency_unsatisfiable", Title: "Dependent"}
	tasks.after["unrelated"] = TaskState{Workspace: "ws", State: core.TaskQueued, Reason: "queued"}
	ctx, done := service.WatchTasks(t.Context(), "blocker")
	write(ctx,
		core.Event{TaskID: "blocker", ID: 20, Kind: "task.closed"},
		core.Event{TaskID: "dep", ID: 21, Kind: "task.dependency_unsatisfiable", ActorID: "user:op", ActorRole: core.ActorHuman},
		core.Event{TaskID: "unrelated", ID: 22, Kind: "task.dependency_unsatisfiable"})
	done(nil)
	jobs := q.ofKind("email_send")
	if len(jobs) != 0 {
		t.Fatalf("the actor of the blocker's close was notified of the dependent (%d emails)", len(jobs))
	}
	service.Store.(*fakeStore).member("ws", "other", "other@example.test", core.WorkspaceRoleOperator)
	tasks.reads = map[string]int{}
	ctx, done = service.WatchTasks(t.Context(), "blocker")
	write(ctx, core.Event{TaskID: "dep", ID: 31, Kind: "task.dependency_unsatisfiable", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	jobs = q.ofKind("email_send")
	if len(jobs) != 1 || !strings.Contains(jobs[0].key, "task:dep:dependency_unsatisfiable:event-31") {
		t.Fatalf("the dependent the write marked was not notified once with that event")
	}
	ctx, done = service.WatchTasks(t.Context(), "blocker")
	done(nil)
	if len(q.ofKind("email_send")) != 1 {
		t.Fatalf("a write that marked no dependent notified a dependent")
	}
}

func TestWatchTasksReadFailureAndDisabled(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.err = errors.New("read failed")
	ctx, done := service.WatchTasks(t.Context(), "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 1, Kind: "x"})
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("a watch whose first read failed notified")
	}
	service.MailEnabled = false
	tasks.err = nil
	_, done = service.WatchTasks(t.Context(), "t1")
	done(nil)
	if len(tasks.reads) != 0 {
		t.Fatalf("a watch with mail disabled read the task")
	}
}

func TestWatchNewTasksAndHeldRouting(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	tasks.after["new"] = state("plan_approval")
	ctx, done := service.WatchNewTasks(t.Context(), "new")
	write(ctx, core.Event{TaskID: "new", ID: 2, Kind: "task.created"})
	done(nil)
	if len(q.jobs) != 1 || tasks.reads["new"] != 1 {
		t.Fatalf("a task created at its plan gate did not notify once after one read")
	}
	_, done = service.WatchNewTasks(t.Context(), "replay")
	done(errors.New("intake replay"))
	if len(q.jobs) != 1 {
		t.Fatalf("an intake replay notified")
	}

	service, q, tasks = newWatchFixture(t)
	tasks.before["t1"], tasks.after["t1"] = state("working"), state("check_hold")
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

func TestWatchTasksReadsBothStatesAtOneClock(t *testing.T) {
	service, _, tasks := newWatchFixture(t)
	calls := 0
	service.Now = func() time.Time {
		calls++
		return testNow.Add(time.Duration(calls) * time.Minute)
	}
	tasks.before["t1"], tasks.after["t1"] = state("working"), state("working")
	_, done := service.WatchTasks(t.Context(), "t1")
	done(nil)
	if len(tasks.clocks) != 2 || !tasks.clocks[0].Equal(tasks.clocks[1]) {
		t.Fatalf("reads = %d, want two at the same clock", len(tasks.clocks))
	}
}
