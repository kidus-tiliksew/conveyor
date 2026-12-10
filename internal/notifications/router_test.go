package notifications

// The task hook seam, the occurrence identity rule, and the trigger rules
// (component-operator-notifications invariants 8, 9, 13, and 14, Category
// mapping; req-operator-notifications AC-2.1, AC-2.2; review findings 1 and
// 2). Failure messages print fixed labels and counts.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// scriptedTasks serves each task's state after a write. A state in before
// is served once, to the first read of the task: the stall comparison's
// read before the write.
type scriptedTasks struct {
	after  map[string]TaskState
	before map[string]TaskState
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
	if state, ok := s.before[taskID]; ok {
		delete(s.before, taskID)
		return state, nil
	}
	return s.after[taskID], nil
}

func newWatchFixture(t *testing.T) (*Router, *fakeQueue, *scriptedTasks) {
	t.Helper()
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service, _ := newTestService(st, q)
	tasks := &scriptedTasks{after: map[string]TaskState{}, before: map[string]TaskState{}, reads: map[string]int{}}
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
	stalled := live("stalled", "")
	stalled.OrderID = "o1"
	service, q, tasks := newWatchFixture(t)
	tasks.before["t1"] = live("queued", "")
	tasks.after["t1"] = stalled
	ctx, done := service.WatchTasks(t.Context(), "t1")
	NoteOpening(ctx, "t1", occurrence)
	done(nil)
	if jobs := q.ofKind("email_send"); len(jobs) != 1 || !strings.Contains(jobs[0].key, ":stalled:"+occurrence+":") {
		t.Fatalf("a claim-failure stall the write's record names did not notify once")
	}
	// The claim that recorded the failure was the recipient's own MCP claim:
	// the opening carries that person as its actor, so the recipient is not
	// told of their own action; a system write carries no person actor and
	// still notifies (CodeRabbit thread on workorder/service.go:387).
	service, q, tasks = newWatchFixture(t)
	tasks.before["t1"] = live("queued", "")
	tasks.after["t1"] = stalled
	own := store.WithActor(t.Context(), store.Actor{ID: store.UserActorID("op"), Role: core.ActorHuman})
	ctx, done = service.WatchTasks(own, "t1")
	NoteOpening(ctx, "t1", occurrence)
	done(nil)
	if len(q.ofKind("email_send")) != 0 {
		t.Fatalf("the claimant was told of the claim failure their own claim recorded")
	}
	service, q, tasks = newWatchFixture(t)
	tasks.before["t1"] = live("queued", "")
	tasks.after["t1"] = stalled
	system := store.WithActor(t.Context(), store.SystemActor())
	ctx, done = service.WatchTasks(system, "t1")
	NoteOpening(ctx, "t1", occurrence)
	done(nil)
	if len(q.ofKind("email_send")) != 1 {
		t.Fatalf("a claim failure a system write recorded did not notify")
	}

	service, q, tasks = newWatchFixture(t)
	tasks.before["t1"] = live("queued", "")
	tasks.after["t1"] = stalled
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
	hold := func(id int64, kind, head string) core.Event {
		return event(id, kind, "", map[string]any{"head_sha": head, "reason": "failed"})
	}
	// at sets an event's time on 2026-12-08, hour:minute UTC.
	at := func(e core.Event, hour, minute int) core.Event {
		e.At = time.Date(2026, 12, 8, hour, minute, 0, 0, time.UTC)
		return e
	}
	dep := func(id int64, kind, dependency string) core.Event {
		return event(id, kind, "", map[string]any{"depends_on_task_id": dependency})
	}
	heads := func(id int64, kind, approved, base string) core.Event {
		return event(id, kind, "", map[string]any{"approved_head": approved, "new_head": base})
	}
	cases := []struct {
		label  string
		reason string
		scope  OccurrenceScope
		events []core.Event
		want   string
	}{
		{"a gate's newest entry is live", "plan_approval", OccurrenceScope{}, []core.Event{transition(1, core.TaskAwaiting, core.TaskGateSpec), transition(2, core.TaskQueued, core.TaskInterventionApproveSpec), transition(3, core.TaskAwaiting, core.TaskGateSpec)}, "event-3"},
		{"another gate's entry is not this gate", "plan_approval", OccurrenceScope{}, []core.Event{transition(1, core.TaskAwaiting, core.TaskGateSpec), transition(2, core.TaskAwaiting, core.TaskGateMerge)}, "event-1"},
		{"a parked task parked again is a new park", ReasonParked, OccurrenceScope{}, []core.Event{transition(1, core.TaskParked, core.TaskTriagePark), transition(2, core.TaskQueued, core.TaskRecover), transition(3, core.TaskParked, core.TaskDispatchFailFinal)}, "event-3"},
		{"a changed hold keeps the hold's first event", "check_hold", OccurrenceScope{CheckHead: "h1"}, []core.Event{hold(1, "merge.check_hold", "h1"), hold(2, "merge.check_hold", "h1")}, "event-1"},
		{"a hold after a clear is a new hold", "check_hold", OccurrenceScope{CheckHead: "h1"}, []core.Event{hold(1, "merge.check_hold", "h1"), hold(2, "merge.check_hold_cleared", "h1"), hold(3, "merge.check_hold", "h1")}, "event-3"},
		{"a hold of another head is not the folded head's", "check_hold", OccurrenceScope{CheckHead: "h2"}, []core.Event{hold(1, "merge.check_hold", "h1"), hold(2, "merge.check_hold", "h2"), hold(3, "merge.check_hold_cleared", "h1")}, "event-2"},
		{"a state change leaves the folded hold open", "check_hold", OccurrenceScope{CheckHead: "h1"}, []core.Event{hold(1, "merge.check_hold", "h1"), transition(2, core.TaskApproved, core.TaskInterventionApproveReview), hold(3, "merge.check_hold", "h1")}, "event-1"},
		{"no folded head holds nothing", "check_hold", OccurrenceScope{}, []core.Event{hold(1, "merge.check_hold", "")}, ""},
		{"a second dependency marker keeps the first", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{dep(4, "task.dependency_unsatisfiable", "b1"), dep(9, "task.dependency_unsatisfiable", "b2")}, "event-4"},
		{"removing one of two unsatisfiable dependencies leaves the run open", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{dep(4, "task.dependency_unsatisfiable", "b1"), dep(9, "task.dependency_unsatisfiable", "b2"), dep(10, "task.dependency_removed", "b1")}, "event-4"},
		{"removing the last unsatisfiable dependency ends the run", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{dep(4, "task.dependency_unsatisfiable", "b1"), dep(10, "task.dependency_removed", "b1"), dep(11, "task.dependency_removed", "b3")}, ""},
		{"a new marker after the run ended opens a new run", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{dep(4, "task.dependency_unsatisfiable", "b1"), dep(10, "task.dependency_removed", "b1"), dep(12, "task.dependency_unsatisfiable", "b2")}, "event-12"},
		{"a state change leaves the run open", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{dep(4, "task.dependency_unsatisfiable", "b1"), transition(5, core.TaskQueued, core.TaskRecover)}, "event-4"},
		{"a removed dependency added again is unsatisfiable again", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{dep(4, "task.dependency_unsatisfiable", "b1"), dep(10, "task.dependency_removed", "b1"), dep(13, "task.dependency_added", "b1")}, "event-4"},
		{"stalled has no event rule: the hook compares before and after", "stalled", OccurrenceScope{OrderID: "o1"}, []core.Event{event(3, "work_order.timed_out", "o1", nil)}, ""},
		{"a checkpoint release of the named order", "agent_question", OccurrenceScope{OrderID: "o1"}, []core.Event{event(1, "work_order.released", "o1", nil), event(7, "work_order.released", "o2", nil)}, "event-1"},
		{"events out of order are read by ID", "merge_conflict", OccurrenceScope{}, []core.Event{heads(8, "merge.conflict_dispatch_exhausted", "a", "b"), heads(3, "merge.conflict_dispatch_exhausted", "a", "b"), heads(1, "merge.blocked", "a", "b")}, "event-3"},
		{"a new blocked episode is a new conflict", "merge_conflict", OccurrenceScope{}, []core.Event{heads(1, "merge.blocked", "a", "b"), heads(2, "merge.conflict_dispatch_exhausted", "a", "b"), heads(3, "merge.blocked", "a", "c"), heads(4, "merge.conflict_dispatch_exhausted", "a", "c")}, "event-4"},
		{"an exhaustion of another episode's heads opens nothing", "merge_conflict", OccurrenceScope{}, []core.Event{heads(1, "merge.blocked", "a", "c"), heads(2, "merge.conflict_dispatch_exhausted", "a", "b")}, ""},
		{"a state change leaves the conflict episode open", "merge_conflict", OccurrenceScope{}, []core.Event{heads(1, "merge.blocked", "a", "b"), heads(2, "merge.conflict_dispatch_exhausted", "a", "b"), transition(3, core.TaskApproved, core.TaskInterventionApproveReview)}, "event-2"},
		{"a hold with a later ID but an earlier clear time stays open, as the store folds it", "check_hold", OccurrenceScope{CheckHead: "h1"}, []core.Event{at(hold(20, "merge.check_hold", "h1"), 10, 0), at(hold(21, "merge.check_hold_cleared", "h1"), 9, 59)}, "event-20"},
		{"a refresh after the clear in time keeps the first hold after the clear", "check_hold", OccurrenceScope{CheckHead: "h1"}, []core.Event{at(hold(30, "merge.check_hold_cleared", "h1"), 9, 0), at(hold(32, "merge.check_hold", "h1"), 9, 5), at(hold(31, "merge.check_hold", "h1"), 9, 10)}, "event-32"},
		{"an issue failure written at a later time than its publication stays open", "forge_failure", OccurrenceScope{}, []core.Event{at(event(5, "github_issue.publication_failed", "", map[string]any{}), 10, 0), at(event(6, "github_issue.publication_published", "", map[string]any{}), 9, 59)}, "event-5"},
		{"an exhaustion with a lower ID but a later time than its blocked episode opens it", "merge_conflict", OccurrenceScope{}, []core.Event{at(heads(4, "merge.blocked", "a", "b"), 9, 0), at(heads(3, "merge.conflict_dispatch_exhausted", "a", "b"), 9, 30)}, "event-3"},
		{"a dependency removed earlier in time than its marker stays unsatisfiable", "dependency_unsatisfiable", OccurrenceScope{}, []core.Event{at(dep(8, "task.dependency_unsatisfiable", "b1"), 9, 30), at(dep(9, "task.dependency_removed", "b1"), 9, 10)}, "event-8"},
		{"no opening", "forge_failure", OccurrenceScope{}, []core.Event{event(1, "merge.requested", "", nil)}, ""},
		{"a reason with no rule", "working", OccurrenceScope{}, []core.Event{event(1, "task.state_changed", "", nil)}, ""},
	}
	for _, c := range cases {
		if got := LiveOccurrence(c.reason, c.scope, c.events); got != c.want {
			t.Errorf("%s: live = %q, want %q", c.label, got, c.want)
		}
	}
}

// The forge fold keeps the issue publication, each review order's
// publication, and the merge as separate surfaces, as store.LatestForgeFailure
// does, and names the opening event of the surface LatestForgeFailure selects
// (review finding 1; approved plan, identifier table, forge_failure: "Opening
// publication/merge failure event ID, not the last retry event"). Each case
// also checks that LatestForgeFailure selects the surface the case expects.
func TestForgeFailureOccurrenceFollowsTheStoreFold(t *testing.T) {
	base := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	at := func(e core.Event) core.Event {
		e.At = base.Add(time.Duration(e.ID) * time.Minute)
		return e
	}
	issueFailed := func(id int64) core.Event {
		return at(event(id, "github_issue.publication_failed", "", map[string]any{"forge_error_category": "rate_limited"}))
	}
	issuePublished := func(id int64) core.Event {
		return at(event(id, "github_issue.publication_published", "", map[string]any{}))
	}
	reviewFailed := func(id int64, order string) core.Event {
		return at(event(id, "review.publication_failed", "", map[string]any{"review_work_order_id": order}))
	}
	reviewPublished := func(id int64, order string) core.Event {
		return at(event(id, "review.publication_published", "", map[string]any{"review_work_order_id": order}))
	}
	mergeFailed := func(id int64, head string) core.Event {
		return at(event(id, "merge.failed", "", map[string]any{"head_sha": head}))
	}
	submitted := func(id int64, order, head string) core.Event {
		return at(event(id, "work_order.updated", order, map[string]any{"id": order, "stage": core.StageImplement, "state": core.WorkOrderSubmitted, "head_sha": head}))
	}
	exhausted := func(id int64) core.Event {
		return at(event(id, "merge.conflict_dispatch_exhausted", "", map[string]any{"approved_head": "a", "new_head": "b"}))
	}
	cases := []struct {
		label   string
		events  []core.Event
		want    string
		surface string
	}{
		{"an issue failure, then a review failure: the review's", []core.Event{issueFailed(1), reviewFailed(2, "r1")}, "event-2", "GitHub review publication"},
		{"the issue published: the review failure stays open", []core.Event{issueFailed(1), reviewFailed(2, "r1"), issuePublished(3)}, "event-2", "GitHub review publication"},
		{"the review published: the issue failure stays open", []core.Event{issueFailed(1), reviewFailed(2, "r1"), reviewPublished(3, "r1")}, "event-1", "GitHub issue publication"},
		{"a retried issue failure keeps its opening and is selected again", []core.Event{issueFailed(1), reviewFailed(2, "r1"), issueFailed(3)}, "event-1", "GitHub issue publication"},
		{"two review orders: one order's answer leaves the other's", []core.Event{reviewFailed(1, "r1"), reviewFailed(2, "r2"), reviewPublished(3, "r2")}, "event-1", "GitHub review publication"},
		{"a review failure keyed by its job", []core.Event{at(event(1, "review.publication_failed", "r9", map[string]any{})), at(event(2, "review.publication_published", "r9", map[string]any{}))}, "", ""},
		{"a merge failure after an issue failure", []core.Event{issueFailed(1), mergeFailed(2, "h1")}, "event-2", "GitHub merge"},
		{"a new head answers the merge failure only", []core.Event{issueFailed(1), mergeFailed(2, "h1"), submitted(3, "o2", "h2")}, "event-1", "GitHub issue publication"},
		{"the same head does not answer the merge failure", []core.Event{mergeFailed(1, "h1"), submitted(2, "o2", "h1"), mergeFailed(3, "h1")}, "event-1", "GitHub merge"},
		{"a dispatched conflict fix answers the merge failure", []core.Event{reviewFailed(1, "r1"), mergeFailed(2, "h1"), at(event(3, "merge.conflict_fix_dispatched", "", map[string]any{"work_order_id": "c1"}))}, "event-1", "GitHub review publication"},
		{"a selected conflict is no publication or merge failure", []core.Event{mergeFailed(1, "h1"), exhausted(2)}, "conflict-event-2", "Merge conflict dispatch"},
		{"a cleared conflict leaves the merge failure", []core.Event{mergeFailed(1, "h1"), exhausted(2), at(event(3, "merge.conflict_cleared", "", map[string]any{}))}, "event-1", "GitHub merge"},
		{"a state change leaves the failure open", []core.Event{issueFailed(1), at(transition(2, core.TaskAwaiting, core.TaskGateSpec))}, "event-1", "GitHub issue publication"},
	}
	for _, c := range cases {
		if got := LiveOccurrence("forge_failure", OccurrenceScope{}, c.events); got != c.want {
			t.Errorf("%s: live = %q, want %q", c.label, got, c.want)
		}
		selected := store.LatestForgeFailure(c.events)
		if (selected == nil) != (c.surface == "") || (selected != nil && selected.Surface != c.surface) {
			t.Errorf("%s: the store fold selected another surface", c.label)
		}
	}
}

// The assignee comes from the committed events up to the event that opened
// the occurrence, not from the task row the hook reads later (review
// finding 2).
func TestAssigneeAtTheOpeningEvent(t *testing.T) {
	// timed sets an event's time on 2026-12-08, hour:minute UTC.
	timed := func(e core.Event, hour, minute int) core.Event {
		e.At = time.Date(2026, 12, 8, hour, minute, 0, 0, time.UTC)
		return e
	}
	created := event(1, "task.created", "", map[string]any{"assignee": map[string]any{"user_id": "alice"}})
	cases := []struct {
		label   string
		events  []core.Event
		opening int64
		current string
		want    string
	}{
		{"the creation's assignee", []core.Event{created, event(5, "task.state_changed", "", nil)}, 5, "alice", "alice"},
		{"an assignment after the opening is not used", []core.Event{created, event(5, "task.state_changed", "", nil), event(6, "task.assignee.set", "", map[string]any{"assignee_user_id": "bob"})}, 5, "bob", "alice"},
		{"an assignment before the opening is used", []core.Event{created, event(3, "task.assignee.set", "", map[string]any{"assignee_user_id": "bob"}), event(5, "task.state_changed", "", nil)}, 5, "bob", "bob"},
		{"a clear before the opening", []core.Event{created, event(3, "task.assignee.cleared", "", map[string]any{"assignee_user_id": ""}), event(5, "task.state_changed", "", nil)}, 5, "", ""},
		{"no history keeps the read assignee", []core.Event{event(5, "task.state_changed", "", nil)}, 5, "carol", "carol"},
		{"no history and a later assignment: unknown", []core.Event{event(5, "task.state_changed", "", nil), event(6, "task.assignee.set", "", map[string]any{"assignee_user_id": "bob"})}, 5, "bob", ""},
		{"an assignment with a higher ID but an earlier time is before the opening", []core.Event{timed(created, 9, 0), timed(event(32, "task.assignee.set", "", map[string]any{"assignee_user_id": "bob"}), 9, 5), timed(event(31, "task.state_changed", "", nil), 9, 10)}, 31, "bob", "bob"},
		{"an assignment with a lower ID but a later time is after the opening", []core.Event{timed(created, 9, 0), timed(event(30, "task.assignee.set", "", map[string]any{"assignee_user_id": "bob"}), 9, 15), timed(event(31, "task.state_changed", "", nil), 9, 10)}, 31, "bob", "alice"},
	}
	for _, c := range cases {
		if got := assigneeAt(c.events, c.opening, c.current); got != c.want {
			t.Errorf("%s: assignee = %q, want %q", c.label, got, c.want)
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
		if _, ruled := occurrenceRules[reason]; !ruled && reason != ReasonStalled {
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
	// Temporary until the routing task 261210-9663d9 lands: subscribed
	// filters by the assignee.
	service.Store.(*fakeStore).prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
	after.Occurrence = "event-6"
	tasks.after["t1"] = after
	ctx, done = service.WatchTasks(t.Context(), "t1")
	// The opening event's actor is the actor, not the write's last event.
	write(ctx, core.Event{TaskID: "t1", ID: 6, Kind: "x", ActorID: "system:clock", ActorRole: core.ActorSystem},
		core.Event{TaskID: "t1", ID: 7, Kind: "y", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	if len(q.jobs) != 1 {
		t.Fatalf("the assignee with subscribed was not notified of the task's own reason")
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
	// "other" saves the all scope, so the unassigned dependent is in scope
	// (temporary until the routing task 261210-9663d9 lands: the unsaved
	// subscribed scope filters by the assignee until then).
	service.Store.(*fakeStore).prefs["other"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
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
	if len(q.jobs) != 1 || tasks.reads["new"] != 2 {
		t.Fatalf("a task created at its plan gate did not notify once after one read before and one after the write")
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
	if len(q.jobs) != 0 || tasks.reads["t1"] != 0 {
		t.Fatalf("a watch inside the lock read the task or routed before the lock was released")
	}
	release()
	if len(q.jobs) != 1 || tasks.reads["t1"] != 1 {
		t.Fatalf("the held hook did not read once and route after release")
	}
	// Work added after the release runs at once.
	tasks.after["t2"] = live("check_hold", "event-4")
	ctx, done = service.WatchTasks(locked, "t2")
	write(ctx, core.Event{TaskID: "t2", ID: 4, Kind: "merge.check_hold"})
	done(nil)
	if len(q.jobs) != 2 {
		t.Fatalf("a watch after the release did not route at once")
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
	// One read before the write and one after it, both at the clock the
	// watch started (approved plan, item 4: "the same clock for the
	// comparison").
	if len(tasks.clocks) != 2 || !tasks.clocks[0].Equal(testNow.Add(time.Minute)) || !tasks.clocks[1].Equal(tasks.clocks[0]) {
		t.Fatalf("reads = %d, want two at the clock the watch started", len(tasks.clocks))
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

// The review's case on the store: an issue publication failure, then a
// review publication failure, then the issue publishes. The review write
// opens the forge occurrence the store selects and notifies; the issue's
// answer leaves the review occurrence open, notifies nobody, and keeps the
// review notice through digest pruning (review finding 1, round 2).
func TestForgeFailureOverlappingSurfacesOnTheStore(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "ws")
	st := store.NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "forge", Workspace: "ws", Repo: "app", Title: "Forge title", State: core.TaskRunning, PolicyVersion: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal("create task failed")
	}
	service, q, _ := newWatchFixture(t)
	service.Tasks = StoreTaskStates(st, nil)
	occurrence := StoreTaskOccurrence(service.Tasks, time.Now)
	keys := func() []string {
		var out []string
		for _, job := range q.jobs {
			out = append(out, job.key)
		}
		return out
	}
	step := func(kind string, payload map[string]any) string {
		watched, done := service.WatchTasks(ctx, "forge")
		err := st.AppendEvent(watched, core.Event{TaskID: "forge", Kind: kind, Payload: core.JSONPayload(payload)})
		done(err)
		if err != nil {
			t.Fatal("append failed")
		}
		_, live, err := occurrence(ctx, "forge")
		if err != nil {
			t.Fatal("occurrence read failed")
		}
		return live
	}
	issue := step("github_issue.publication_failed", map[string]any{"forge_error_category": "rate_limited"})
	review := step("review.publication_failed", map[string]any{"review_work_order_id": "r1"})
	if issue == "" || review == "" || issue == review || len(q.jobs) != 2 || !strings.Contains(keys()[1], ":forge_failure:"+review+":") {
		t.Fatalf("emails = %d, want one for the issue failure and one for the later review failure", len(q.jobs))
	}
	if after := step("github_issue.publication_published", map[string]any{}); after != review || len(q.jobs) != 2 {
		t.Fatalf("the issue's answer changed the review occurrence or notified; emails = %d", len(q.jobs))
	}
	if after := step("review.publication_published", map[string]any{"review_work_order_id": "r1"}); after != "" || len(q.jobs) != 2 {
		t.Fatalf("the review's answer left a forge occurrence or notified; emails = %d", len(q.jobs))
	}
}

// The stall comparison (operator decision of 2026-12-08: "Read whether the
// task is stalled just before the write and again after it, and notify when
// the write turned the stall on"; approved plan, item 4: "Notify only when
// that write opens a new primary occurrence. Do not notify on a write that
// leaves it open, a secondary reason, or a time or claimant change alone";
// hook map, stalled: "Only a committed change counts"; identifier table,
// stalled: "Work order ID plus opening write event ID").
func TestWatchTasksStallComparison(t *testing.T) {
	stall := func(order, reason string) TaskState {
		state := live("stalled", "")
		state.OrderID, state.StallReason = order, reason
		return state
	}
	byClock := func(state TaskState) TaskState {
		state.StallByClock = true
		return state
	}
	human := func(id int64, kind, job string) core.Event {
		return core.Event{TaskID: "t1", ID: id, Kind: kind, JobID: job, ActorID: "user:usr_a", ActorRole: core.ActorHuman}
	}
	cases := []struct {
		label   string
		before  TaskState
		after   TaskState
		events  []core.Event
		wantKey string
	}{
		{"an assignment to a person who is not a live claimant", live("queued", ""), stall("o1", "unclaimable"), []core.Event{human(7, "task.assignee.set", "")}, "notif:ws:task:t1:stalled:stall-o1-event-7:op"},
		{"the release that brings dispatch failures to two", live("queued", ""), stall("o1", "dispatch_failing"), []core.Event{{TaskID: "t1", ID: 9, Kind: "work_order.child_failed", JobID: "o1"}}, "notif:ws:task:t1:stalled:stall-o1-event-9:op"},
		{"a write after which a refusal is derived at read time", live("queued", ""), stall("o1", "unclaimable"), []core.Event{{TaskID: "t1", ID: 11, Kind: "task.state_changed"}}, "notif:ws:task:t1:stalled:stall-o1-event-11:op"},
		{"the stalled order's own event names the opening", live("working", ""), stall("o1", "timed_out"), []core.Event{{TaskID: "t1", ID: 20, Kind: "task.state_changed"}, {TaskID: "t1", ID: 21, Kind: "work_order.timed_out", JobID: "o1"}}, "notif:ws:task:t1:stalled:stall-o1-event-21:op"},
		{"a stall of another order is a new stall", stall("o0", "timed_out"), stall("o1", "unclaimable"), []core.Event{{TaskID: "t1", ID: 13, Kind: "work_order.created", JobID: "o1"}}, "notif:ws:task:t1:stalled:stall-o1-event-13:op"},
		{"a later write on a task already stalled on the order notifies nobody", stall("o1", "unclaimable"), stall("o1", "unclaimable"), []core.Event{human(15, "task.assignee.set", "")}, ""},
		{"a changed stall reason on the same order leaves the stall open", stall("o1", "timed_out"), stall("o1", "unclaimable"), []core.Event{human(16, "task.assignee.set", "")}, ""},
		{"the timeout write of a stall the read before projected from the clock", byClock(stall("o1", "timed_out")), stall("o1", "timed_out"), []core.Event{{TaskID: "t1", ID: 18, Kind: "work_order.timed_out", JobID: "o1"}}, "notif:ws:task:t1:stalled:stall-o1-event-18:op"},
		{"the expiry write of a stall the read before projected from the clock", byClock(stall("o1", "retry_suppressed")), stall("o1", "retry_suppressed"), []core.Event{{TaskID: "t1", ID: 19, Kind: "work_order.expired", JobID: "o1"}}, "notif:ws:task:t1:stalled:stall-o1-event-19:op"},
		{"the recovery exhaustion of a timed-out order whose recovery came due", byClock(stall("o1", "timed_out")), stall("o1", "automatic_recovery_exhausted"), []core.Event{{TaskID: "t1", ID: 22, Kind: "work_order.recovery_exhausted", JobID: "o1"}}, "notif:ws:task:t1:stalled:stall-o1-event-22:op"},
		{"a clock event of another order does not count", byClock(stall("o1", "timed_out")), stall("o1", "timed_out"), []core.Event{{TaskID: "t1", ID: 23, Kind: "work_order.timed_out", JobID: "o2"}}, ""},
		{"a recovery exhaustion on a stall a release already stored notifies nobody again", stall("o1", "retry_suppressed"), stall("o1", "automatic_recovery_exhausted"), []core.Event{{TaskID: "t1", ID: 25, Kind: "work_order.recovery_exhausted", JobID: "o1"}}, ""},
		{"a clock event on a stored stall notifies nobody again", stall("o1", "timed_out"), stall("o1", "timed_out"), []core.Event{{TaskID: "t1", ID: 26, Kind: "work_order.expired", JobID: "o1"}}, ""},
		{"a timeout that schedules a recovery leaves no stall", live("working", ""), live("retrying", ""), []core.Event{{TaskID: "t1", ID: 24, Kind: "work_order.timed_out", JobID: "o1"}}, ""},
		{"a change of time or claimant with no committed event notifies nobody", live("queued", ""), stall("o1", "unclaimable"), nil, ""},
		{"an event of another task opens nothing here", live("queued", ""), stall("o1", "unclaimable"), []core.Event{{TaskID: "t2", ID: 17, Kind: "task.assignee.set"}}, ""},
	}
	for _, c := range cases {
		service, q, tasks := newWatchFixture(t)
		tasks.before["t1"], tasks.after["t1"] = c.before, c.after
		ctx, done := service.WatchTasks(t.Context(), "t1")
		write(ctx, c.events...)
		done(nil)
		jobs := q.ofKind("email_send")
		if c.wantKey == "" {
			if len(jobs) != 0 {
				t.Errorf("%s: emails = %d, want 0", c.label, len(jobs))
			}
			continue
		}
		if len(jobs) != 1 || jobs[0].key != c.wantKey {
			t.Errorf("%s: emails = %d, want one with the stall key", c.label, len(jobs))
		}
	}
}

// Under a held lock the before read is the one HoldUntilUnlocked took before
// the lock, and nothing reads until the release. A watch for a task the lock
// did not name has no before read and opens no stall (operator decision of
// 2026-12-08: "The first read is taken before the task lock, so nothing of
// the hook runs under the lock").
func TestWatchTasksStallBeforeReadPrecedesTheLock(t *testing.T) {
	stalled := live("stalled", "")
	stalled.OrderID = "o1"
	service, q, tasks := newWatchFixture(t)
	tasks.before["t1"], tasks.after["t1"] = live("queued", ""), stalled
	locked, release := service.HoldUntilUnlocked(t.Context(), "t1")
	if tasks.reads["t1"] != 1 {
		t.Fatalf("reads before the lock = %d, want 1", tasks.reads["t1"])
	}
	ctx, done := service.WatchTasks(locked, "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 5, Kind: "work_order.timed_out", JobID: "o1"})
	done(nil)
	if tasks.reads["t1"] != 1 || len(q.jobs) != 0 {
		t.Fatalf("the held watch read or routed under the lock")
	}
	release()
	if tasks.reads["t1"] != 2 || len(q.ofKind("email_send")) != 1 {
		t.Fatalf("after release reads = %d, emails = %d; want 2 and 1", tasks.reads["t1"], len(q.ofKind("email_send")))
	}

	service, q, tasks = newWatchFixture(t)
	tasks.after["t2"] = stalled
	locked, release = service.HoldUntilUnlocked(t.Context(), "t1")
	ctx, done = service.WatchTasks(locked, "t2")
	write(ctx, core.Event{TaskID: "t2", ID: 6, Kind: "work_order.timed_out", JobID: "o1"})
	done(nil)
	release()
	if len(q.jobs) != 0 {
		t.Fatalf("a held watch with no before read notified a stall")
	}
}

// A stored stall entry stands while the task is stalled now on the entry's
// work order, with no claim cut-off and no failure-run match (operator
// decision of 2026-12-08 05:40:56Z: "if it is stalled now on that work
// order").
func TestStalledStandsTable(t *testing.T) {
	run := ClaimFailureOccurrence(core.WorkOrderClaimFailure{WorkOrderID: "o-1", FirstFailedAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)})
	cases := []struct {
		label  string
		stored string
		live   string
		want   bool
	}{
		{"stalled now on the stored order", StallOccurrence("o-1", 9), liveStall("o-1"), true},
		{"a claim-failure entry of the order stalled now for another reason", run, liveStall("o-1"), true},
		{"another order's stall", StallOccurrence("o-1", 9), liveStall("o-2"), false},
		{"an identity of no stall form", "event-9", liveStall("o-1"), false},
		{"no live stall", StallOccurrence("o-1", 9), "event-3", false},
	}
	for _, c := range cases {
		if got := stalledStands(c.stored, c.live); got != c.want {
			t.Errorf("%s: stands = %v, want %v", c.label, got, c.want)
		}
	}
	if order := stalledOrderOf(StallOccurrence("261207-5732a4-implement-3", 41)); order != "261207-5732a4-implement-3" {
		t.Errorf("the order of a stall identity did not read back")
	}
}

// A stall from repeated failed claims has no event to read the assignee
// from, so the "assigned to me" filter uses the assignee read right after the
// failure is saved (operator decision of 2026-12-08 07:35:35Z: "Accept the
// gap, as your decision. For a stall from repeated failed claims only, the
// "assigned to me" filter uses the assignee read right after the failure is
// saved."). A reassignment that lands between the failure write and that
// read moves the notice to the new assignee for a person with subscribed,
// and a person with all is notified either way. The subscribed case is
// temporary until the routing task 261210-9663d9 lands: subscribed filters by
// the assignee until then.
func TestClaimFailureStallAssigneeIsReadAfterTheFailure(t *testing.T) {
	record := core.WorkOrderClaimFailure{WorkOrderID: "o1", FirstFailedAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	occurrence := ClaimFailureOccurrence(record)
	cases := []struct {
		label string
		scope string
		wantA bool
		wantB bool
	}{
		{"subscribed", ScopeSubscribed, false, true},
		{"all", ScopeAll, true, true},
	}
	for _, c := range cases {
		service, q, tasks := newWatchFixture(t)
		st := service.Store.(*fakeStore)
		st.member("ws", "usr_a", "a@example.test", core.WorkspaceRoleOperator)
		st.member("ws", "usr_b", "b@example.test", core.WorkspaceRoleOperator)
		st.prefs["op"] = savedPrefs(allModes(ModeOff), ScopeAll, nil)
		st.prefs["usr_a"] = savedPrefs(allModes(ModeImmediate), c.scope, nil)
		st.prefs["usr_b"] = savedPrefs(allModes(ModeImmediate), c.scope, nil)
		before := live("queued", "")
		before.Assignee = "usr_a"
		after := live("stalled", "")
		after.OrderID, after.StallReason = "o1", "claim_failing"
		// The reassignment from usr_a to usr_b landed after the failure was
		// saved and before the hook's read.
		after.Assignee = "usr_b"
		tasks.before["t1"], tasks.after["t1"] = before, after
		ctx, done := service.WatchTasks(t.Context(), "t1")
		NoteOpening(ctx, "t1", occurrence)
		done(nil)
		got := map[string]bool{}
		for _, job := range q.ofKind("email_send") {
			for _, user := range []string{"usr_a", "usr_b"} {
				if strings.HasSuffix(job.key, ":"+user) {
					got[user] = true
				}
			}
		}
		if got["usr_a"] != c.wantA || got["usr_b"] != c.wantB {
			t.Errorf("%s: emailed usr_a=%v usr_b=%v, want %v %v", c.label, got["usr_a"], got["usr_b"], c.wantA, c.wantB)
		}
	}
}

// markerCounter counts the activity marker reads of the task state reader
// and serves scripted markers.
type markerCounter struct {
	store.Store
	reads   int
	markers []store.ActivityMarker
	err     error
}

func (m *markerCounter) ListActivityMarkersForTasks(_ context.Context, _ []string) ([]store.ActivityMarker, error) {
	m.reads++
	if m.err != nil {
		return nil, m.err
	}
	return m.markers, nil
}

// The task state read prepares the Board column from the task and next
// action it already holds, and reads the latest stage only when the station
// is asked for (task body item 3; component-operator-notifications
// invariants 10, 11, and 15). The next-action read inside the state read
// reads the markers itself; the count here is the reads the station adds.
func TestStoreTaskStatesReadsTheLatestStageOnlyForAStation(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "ws")
	memory := store.NewMemory()
	for _, task := range []core.Task{
		{ID: "running", Workspace: "ws", Repo: "app", Title: "Running", State: core.TaskRunning, PolicyVersion: 1, CreatedAt: time.Now()},
		{ID: "queued", Workspace: "ws", Repo: "app", Title: "Queued", State: core.TaskQueued, NextStage: core.StageImplement, PolicyVersion: 1, CreatedAt: time.Now()},
	} {
		if err := memory.CreateTask(ctx, task); err != nil {
			t.Fatal("create task failed")
		}
	}
	counter := &markerCounter{Store: memory, markers: []store.ActivityMarker{{TaskID: "running", LatestStage: core.StageReview}}}
	read := StoreTaskStates(counter, nil)
	state, err := read(ctx, "running", time.Now())
	if err != nil {
		t.Fatal("task state read failed")
	}
	base := counter.reads
	if base != 1 {
		t.Fatalf("the task state read made %d marker reads, want only the next-action read's 1", base)
	}
	column, ok, err := state.Column(ctx)
	if err != nil || !ok || column != ColumnReview || counter.reads != base+1 {
		t.Fatalf("column = %q after %d added marker reads, want review after 1", column, counter.reads-base)
	}
	event := (&Router{}).taskEvent("running", state, "job_failure", CategoryFailures, "event-1", "")
	if station, err := event.station(ctx); err != nil || station != StationReview || counter.reads != base+2 {
		t.Fatalf("the task event station = %q, want Review from the captured state", station)
	}
	queued, err := read(ctx, "queued", time.Now())
	if err != nil {
		t.Fatal("task state read failed")
	}
	base = counter.reads
	if column, _, err := queued.Column(ctx); err != nil || column != ColumnImplement || counter.reads != base {
		t.Fatalf("a queued task with a next stage read the marker or got %q", column)
	}
	counter.err = errors.New("marker read failed")
	if _, ok, err := state.Column(ctx); err == nil || ok {
		t.Fatal("a failed marker read did not fail the column")
	}
}

// A hook passes the station of the state read that built its event to the
// immediate email. A hook run that notifies nobody, a recipient whose mode is
// off, and a digest recipient read no station. A failed station read sends
// the email without a belt and logs one line without the title (task body
// items 3 and 4; invariants 11 and 15).
func TestWatchTasksStationReads(t *testing.T) {
	cases := []struct {
		label       string
		mode        string
		events      []core.Event
		columnErr   error
		wantEmails  int
		wantReads   int
		wantStation bool
	}{
		{"a write that opens the occurrence reads the station once", ModeImmediate, []core.Event{{TaskID: "t1", ID: 41, Kind: "task.state_changed"}}, nil, 1, 1, true},
		{"a write that notifies nobody reads nothing", ModeImmediate, []core.Event{{TaskID: "t1", ID: 42, Kind: "pull_request.opened"}}, nil, 0, 0, false},
		{"a recipient whose mode is off reads nothing", ModeOff, []core.Event{{TaskID: "t1", ID: 41, Kind: "task.state_changed"}}, nil, 0, 0, false},
		{"a digest recipient reads the station at the flush", ModeDigest, []core.Event{{TaskID: "t1", ID: 41, Kind: "task.state_changed"}}, nil, 0, 0, false},
		{"a failed station read still sends the email", ModeImmediate, []core.Event{{TaskID: "t1", ID: 41, Kind: "task.state_changed"}}, errors.New("marker read failed"), 1, 1, false},
	}
	for _, c := range cases {
		service, q, tasks := newWatchFixture(t)
		service.Store.(*fakeStore).prefs["op"] = savedPrefs(allModes(c.mode), ScopeAll, nil)
		var logs []string
		service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		reads := 0
		state := live("plan_approval", "event-41")
		state.Title = "Secret task title"
		state.State = core.TaskAwaiting
		state.column = func(context.Context) (BoardColumn, error) {
			reads++
			return ColumnPlan, c.columnErr
		}
		tasks.after["t1"] = state
		ctx, done := service.WatchTasks(t.Context(), "t1")
		write(ctx, c.events...)
		done(nil)
		jobs := q.ofKind("email_send")
		if len(jobs) != c.wantEmails || reads != c.wantReads {
			t.Errorf("%s: emails = %d after %d station reads, want %d after %d", c.label, len(jobs), reads, c.wantEmails, c.wantReads)
			continue
		}
		if len(jobs) == 1 {
			html := jobs[0].args.(queue.EmailSendArgs).HTML
			if strings.Contains(html, currentLabel(CategoryApprovals, StationPlan)) != c.wantStation || strings.Contains(html, `class="cv-belt"`) != c.wantStation {
				t.Errorf("%s: the email belt does not match the station read", c.label)
			}
		}
		if c.columnErr != nil {
			if len(logs) != 1 || strings.Contains(logs[0], "Secret task title") || !strings.Contains(logs[0], "station") {
				t.Errorf("%s: log lines = %d, want one station line without the title", c.label, len(logs))
			}
		} else if len(logs) != 0 {
			t.Errorf("%s: unexpected log lines = %d", c.label, len(logs))
		}
	}
}
