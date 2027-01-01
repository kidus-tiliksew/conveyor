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
	"reflect"
	"slices"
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
	kit := func(id int64, kind, head string) core.Event {
		return event(id, kind, "", store.VerificationKitChangeObservation{PullRequest: 7, BaseSHA: "b", HeadSHA: head, ChangeDigest: "d", Kits: []string{"checkout"}})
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
		{"a kit change found before the approval waits from the approval", "kit_change", OccurrenceScope{CheckHead: "h1"}, []core.Event{kit(1, store.VerificationKitChangeHeldEvent, "h1"), transition(2, core.TaskApproved, core.TaskReviewAccept), hold(3, "merge.check_hold", "h1")}, "event-2"},
		{"a kit change found after the approval waits from its record", "kit_change", OccurrenceScope{CheckHead: "h1"}, []core.Event{transition(1, core.TaskApproved, core.TaskReviewAccept), kit(2, store.VerificationKitChangeHeldEvent, "h1")}, "event-2"},
		{"a cleared kit change waits for nobody", "kit_change", OccurrenceScope{CheckHead: "h1"}, []core.Event{transition(1, core.TaskApproved, core.TaskReviewAccept), kit(2, store.VerificationKitChangeHeldEvent, "h1"), kit(3, store.VerificationKitChangeClearedEvent, "h1")}, ""},
		{"a kit change of another head waits for nobody", "kit_change", OccurrenceScope{CheckHead: "h2"}, []core.Event{kit(1, store.VerificationKitChangeHeldEvent, "h1"), transition(2, core.TaskApproved, core.TaskReviewAccept)}, ""},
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
	summary := func(id int64, kind, pr string, generation int, more map[string]any) core.Event {
		payload := map[string]any{"pr_key": pr, "generation": generation, "error_class": "forge"}
		for key, value := range more {
			payload[key] = value
		}
		return at(event(id, kind, "", payload))
	}
	stopped := func(id int64, pr string, generation int) core.Event {
		return summary(id, store.VerificationDeliveryFailedEvent, pr, generation, nil)
	}
	scheduled := func(id int64, pr string, generation int) core.Event {
		return summary(id, store.VerificationDeliveryFailedEvent, pr, generation, map[string]any{"next_attempt_at": base.Add(time.Hour)})
	}
	retried := func(id int64, pr string, generation int) core.Event {
		return summary(id, store.VerificationDeliveryRetryEvent, pr, generation, nil)
	}
	published := func(id int64, pr string, generation int) core.Event {
		return summary(id, store.VerificationDeliveryPublishedEvent, pr, generation, nil)
	}
	planned := func(id int64, pr string, generation int) core.Event {
		return summary(id, store.VerificationDeliveryPlannedEvent, pr, generation, nil)
	}
	const summarySurface = "Verification summary"
	sameTime := func(e core.Event) core.Event { e.At = base; return e }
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
		{"a stopped summary comes before a newer review failure", []core.Event{stopped(1, "pr-1", 1), reviewFailed(2, "r1")}, "event-1", summarySurface},
		{"a stopped summary comes before a newer merge failure and conflict", []core.Event{stopped(1, "pr-1", 1), mergeFailed(2, "h1"), exhausted(3)}, "event-1", summarySurface},
		{"a summary failure with a planned round is no stop", []core.Event{scheduled(1, "pr-1", 1)}, "", ""},
		{"the same failure without a planned round is a stop", []core.Event{scheduled(1, "pr-1", 1), stopped(2, "pr-1", 1)}, "event-2", summarySurface},
		{"a planned round ends the stop before it", []core.Event{stopped(1, "pr-1", 1), scheduled(2, "pr-1", 1)}, "", ""},
		{"a late retry of a replaced summary leaves the newer stop", []core.Event{stopped(1, "pr-1", 1), planned(2, "pr-1", 2), stopped(3, "pr-1", 2), retried(4, "pr-1", 1)}, "event-3", summarySurface},
		{"a late stop of a replaced summary opens nothing", []core.Event{planned(1, "pr-1", 2), stopped(2, "pr-1", 1)}, "", ""},
		{"a retry ends the stop", []core.Event{stopped(1, "pr-1", 1), retried(2, "pr-1", 1)}, "", ""},
		{"a stop after the retry is a new stop", []core.Event{stopped(1, "pr-1", 1), retried(2, "pr-1", 1), stopped(3, "pr-1", 1)}, "event-3", summarySurface},
		{"a published summary ends the stop and uncovers the older failure", []core.Event{issueFailed(1), stopped(2, "pr-1", 1), published(3, "pr-1", 1)}, "event-1", "GitHub issue publication"},
		{"a newer summary ends the stop, and its own stop is a new one", []core.Event{stopped(1, "pr-1", 1), planned(2, "pr-1", 2), stopped(3, "pr-1", 2)}, "event-3", summarySurface},
		{"a newer summary alone leaves no stop", []core.Event{stopped(1, "pr-1", 1), planned(2, "pr-1", 2)}, "", ""},
		{"two stopped pull requests: the newest one's", []core.Event{stopped(1, "pr-2", 1), stopped(2, "pr-1", 1)}, "event-2", summarySurface},
		{"a retry of one pull request leaves the other's stop", []core.Event{stopped(1, "pr-2", 1), stopped(2, "pr-1", 1), retried(3, "pr-1", 1)}, "event-1", summarySurface},
		{"two stops at one instant: the first key's", []core.Event{sameTime(stopped(1, "pr-2", 1)), sameTime(stopped(2, "pr-1", 1))}, "event-2", summarySurface},
		{"an event without a pull request ends nothing", []core.Event{stopped(1, "pr-1", 1), retried(2, "", 1)}, "event-1", summarySurface},
		{"an unreadable event ends nothing", []core.Event{stopped(1, "pr-1", 1), summary(2, store.VerificationDeliveryRetryEvent, "pr-1", 1, map[string]any{"generation": "one"})}, "event-1", summarySurface},
	}
	for _, c := range cases {
		if got := LiveOccurrence("forge_failure", OccurrenceScope{}, c.events); got != c.want {
			t.Errorf("%s: live = %q, want %q", c.label, got, c.want)
		}
		selected := store.LatestForgeFailure(c.events)
		if (selected == nil) != (c.surface == "") || (selected != nil && selected.Surface != c.surface) {
			t.Errorf("%s: the store fold selected another surface", c.label)
			continue
		}
		// A summary's stop is dated by the event that this fold names, so the
		// two folds chose the same pull request.
		if c.surface == summarySurface {
			opened := slices.IndexFunc(c.events, func(e core.Event) bool { return eventOccurrence(e.ID) == c.want })
			if opened < 0 || !selected.At.Equal(c.events[opened].At) || !strings.Contains(string(c.events[opened].Payload), `"`+selected.VerificationDelivery.PRKey+`"`) {
				t.Errorf("%s: the store fold selected another stop: %+v", c.label, selected.VerificationDelivery)
			}
		}
	}
}

func TestWatchTasksCategoryMapping(t *testing.T) {
	approvals := []string{"plan_approval", "plan_revision", "merge_approval", "merge_execution", "agent_question", "verification_disposition", "finding_dispute"}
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

func TestWatchTasksActorAndSubscription(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	after := live("plan_approval", "event-5")
	tasks.after["t1"] = after
	ctx, done := service.WatchTasks(t.Context(), "t1")
	write(ctx, core.Event{TaskID: "t1", ID: 5, Kind: "x", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	if len(q.jobs) != 0 {
		t.Fatalf("the person who made the opening write was notified")
	}
	service, q, tasks = newWatchFixture(t)
	// "op" follows only subscribed tasks and subscribed to this one.
	service.Store.(*fakeStore).prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
	service.Store.(*fakeStore).subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
	after.Occurrence = "event-6"
	tasks.after["t1"] = after
	ctx, done = service.WatchTasks(t.Context(), "t1")
	// The opening event's actor is the actor, not the write's last event.
	write(ctx, core.Event{TaskID: "t1", ID: 6, Kind: "x", ActorID: "system:clock", ActorRole: core.ActorSystem},
		core.Event{TaskID: "t1", ID: 7, Kind: "y", ActorID: "user:op", ActorRole: core.ActorHuman})
	done(nil)
	if len(q.jobs) != 1 {
		t.Fatalf("a person subscribed to the task was not notified of the task's own reason")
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
	// "other" keeps the unsaved subscribed scope and subscribed to the
	// dependent, so the dependent is in scope for "other".
	service.Store.(*fakeStore).subscribe("ws", "dep", "other", store.TaskSubscriptionSubscribed)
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

// A stall from repeated failed claims has no event to route from, so its
// task scope uses the task's subscriptions as routing reads them, after the
// failure is saved (component-operator-notifications invariant 6;
// req-operator-notifications AC-3.2). Under subscribed only the person who
// subscribed is notified; under all a person with no row is notified too.
func TestClaimFailureStallRoutesByTheSubscriptionsAtRouting(t *testing.T) {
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
		after := live("stalled", "")
		after.OrderID, after.StallReason = "o1", "claim_failing"
		// usr_b subscribed after the failure was saved and before the
		// hook's read; usr_a holds no row.
		st.subscribe("ws", "t1", "usr_b", store.TaskSubscriptionSubscribed)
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

// Forum routing and automatic Forum subscriptions (req-operator-notifications
// AC-3.1, AC-3.2, AC-3.3, AC-6.1, AC-6.2; component-operator-notifications
// v5 invariants 5, 7, 8, 11, 18, and 19, Verification: Forum; DEC-171(4),
// (6)).

// forumPerson is a post by the person author, with the resolved mentions.
func forumPerson(kind, author string, mentioned ...string) ForumPost {
	post := ForumPost{Kind: kind, WorkspaceID: "ws", ThreadID: "fth-1", ThreadTitle: "Release plan",
		Actor:  core.Actor{ID: store.UserActorID(author), Role: core.ActorUser},
		Author: store.ForumAuthor{ActorType: store.ForumActorUser, UserID: author, DisplayName: "Author " + author}, MentionedUserIDs: mentioned}
	if kind == store.ForumPostComment {
		post.CommentID = "fcm-1"
	}
	return post
}

// forumCompanion is a post by a Companion connection that owner operates.
func forumCompanion(kind, owner string, mentioned ...string) ForumPost {
	post := forumPerson(kind, owner, mentioned...)
	post.Actor = core.CompanionActor("cmp-1", owner, "scout")
	post.Author = store.ForumAuthor{ActorType: store.ForumActorCompanion, CompanionID: "cmp-1", CompanionName: "Night shift", OwnerUserID: owner, AgentHandle: "scout"}
	return post
}

// forumDeliveries counts the immediate emails and digest entries for user.
func forumDeliveries(st *fakeStore, q *fakeQueue, user string) int {
	count := 0
	for _, job := range q.ofKind("email_send") {
		if job.args.(queue.EmailSendArgs).RecipientUserID == user {
			count++
		}
	}
	for _, entry := range st.entries {
		if entry.UserID == user {
			count++
		}
	}
	return count
}

// TestAfterForumPostMatrix walks the plan's recipient table for both post
// kinds, all three forum modes, and both task scopes: who is notified, how
// often, and which subscription row the post leaves.
func TestAfterForumPostMatrix(t *testing.T) {
	type row struct {
		label string
		// setup prepares the recipient "r" and returns the post.
		setup func(st *fakeStore, kind string) ForumPost
		// thread and comment are the deliveries to r for each kind under
		// a mode that delivers.
		thread, comment int
		// state is r's row after the post: subscribed, unsubscribed, or
		// empty for no row.
		state string
	}
	member := func(st *fakeStore) { st.member("ws", "r", "r@example.test", core.WorkspaceRoleViewer) }
	rows := []row{
		{"subscriber only", func(st *fakeStore, kind string) ForumPost {
			member(st)
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionSubscribed)
			return forumPerson(kind, "a")
		}, 0, 1, store.ForumSubscriptionSubscribed},
		{"direct mention with no row", func(st *fakeStore, kind string) ForumPost {
			member(st)
			return forumPerson(kind, "a", "r")
		}, 1, 1, store.ForumSubscriptionSubscribed},
		{"subscribed and mentioned twice", func(st *fakeStore, kind string) ForumPost {
			member(st)
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionSubscribed)
			return forumPerson(kind, "a", "r", "r")
		}, 1, 1, store.ForumSubscriptionSubscribed},
		{"author who mentions themself", func(st *fakeStore, kind string) ForumPost {
			member(st)
			return forumPerson(kind, "r", "r")
		}, 0, 0, store.ForumSubscriptionSubscribed},
		{"author with a stored opt-out", func(st *fakeStore, kind string) ForumPost {
			member(st)
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionUnsubscribed)
			return forumPerson(kind, "r", "r")
		}, 0, 0, store.ForumSubscriptionUnsubscribed},
		{"unsubscribed and mentioned", func(st *fakeStore, kind string) ForumPost {
			member(st)
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionUnsubscribed)
			return forumPerson(kind, "a", "r")
		}, 1, 1, store.ForumSubscriptionUnsubscribed},
		{"unsubscribed without a mention", func(st *fakeStore, kind string) ForumPost {
			member(st)
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionUnsubscribed)
			return forumPerson(kind, "a")
		}, 0, 0, store.ForumSubscriptionUnsubscribed},
		{"deactivated account mentioned", func(st *fakeStore, kind string) ForumPost {
			member(st)
			st.inactive["r"] = true
			return forumPerson(kind, "a", "r")
		}, 0, 0, store.ForumSubscriptionSubscribed},
		{"removed member mentioned", func(_ *fakeStore, kind string) ForumPost {
			return forumPerson(kind, "a", "r")
		}, 0, 0, store.ForumSubscriptionSubscribed},
		{"removed member still subscribed", func(st *fakeStore, kind string) ForumPost {
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionSubscribed)
			return forumPerson(kind, "a")
		}, 0, 0, store.ForumSubscriptionSubscribed},
		{"member without view_workspace mentioned", func(st *fakeStore, kind string) ForumPost {
			st.member("ws", "r", "r@example.test", core.WorkspaceRole("retired"))
			return forumPerson(kind, "a", "r")
		}, 0, 0, store.ForumSubscriptionSubscribed},
		{"other reader", func(st *fakeStore, kind string) ForumPost {
			member(st)
			return forumPerson(kind, "a", "someone-else")
		}, 0, 0, ""},
		{"Companion owner only as owner", func(st *fakeStore, kind string) ForumPost {
			st.member("ws", "r", "r@example.test", core.WorkspaceRoleOperator)
			return forumCompanion(kind, "r")
		}, 0, 0, ""},
		{"Companion owner who subscribed", func(st *fakeStore, kind string) ForumPost {
			st.member("ws", "r", "r@example.test", core.WorkspaceRoleOperator)
			st.forumSubscribe("ws", "fth-1", "r", store.ForumSubscriptionSubscribed)
			return forumCompanion(kind, "r")
		}, 0, 1, store.ForumSubscriptionSubscribed},
		{"Companion owner who is mentioned", func(st *fakeStore, kind string) ForumPost {
			st.member("ws", "r", "r@example.test", core.WorkspaceRoleOperator)
			return forumCompanion(kind, "r", "r")
		}, 1, 1, store.ForumSubscriptionSubscribed},
	}
	for _, r := range rows {
		for _, kind := range []string{store.ForumPostThread, store.ForumPostComment} {
			for _, mode := range []string{ModeImmediate, ModeDigest, ModeOff} {
				for _, scope := range []string{ScopeAll, ScopeSubscribed} {
					label := fmt.Sprintf("%s, %s, %s, scope %s", r.label, kind, mode, scope)
					st, q := newFakeStore(), &fakeQueue{}
					post := r.setup(st, kind)
					st.prefs["r"] = savedPrefs(map[string]string{"approvals": ModeOff, "failures": ModeOff, "proposals": ModeOff, "feedback": ModeOff, "completions": ModeOff, "forum": mode}, scope, nil)
					service, _ := newTestService(st, q)
					service.AfterForumPost(t.Context(), post)
					want := r.thread
					if kind == store.ForumPostComment {
						want = r.comment
					}
					if mode == ModeOff {
						want = 0
					}
					if got := forumDeliveries(st, q, "r"); got != want {
						t.Errorf("%s: deliveries = %d, want %d", label, got, want)
					}
					if mode == ModeImmediate && len(st.entries) != 0 || mode == ModeDigest && len(q.ofKind("email_send")) != 0 {
						t.Errorf("%s: the mode used the other delivery", label)
					}
					if got := st.forumSubscription("ws", "fth-1", "r"); got != r.state {
						t.Errorf("%s: row = %q, want %q", label, got, r.state)
					}
					// Forum routing reads no task subscription and writes no
					// row for a Companion connection or its handle.
					if st.subListCalls != 0 {
						t.Errorf("%s: task subscription reads = %d, want 0", label, st.subListCalls)
					}
					for _, user := range st.forumEnsureCalls {
						if user == "" || strings.HasPrefix(user, "companion") || user == "cmp-1" || user == "scout" {
							t.Errorf("%s: an automatic subscription named a connection or a handle", label)
						}
					}
				}
			}
		}
	}
}

// TestAfterForumPostUnsavedDefaults proves the forum default: a viewer who
// never saved gets a digest entry, and a saved set from before the forum
// category also reads digest (invariant 4; DEC-171(2)).
func TestAfterForumPostUnsavedDefaults(t *testing.T) {
	for _, c := range []struct {
		label string
		prefs store.NotificationPreferences
	}{
		{"never saved", store.NotificationPreferences{}},
		{"saved before the forum category", savedPrefs(map[string]string{"approvals": ModeImmediate, "failures": ModeOff, "proposals": ModeOff, "feedback": ModeOff, "completions": ModeOff}, ScopeSubscribed, nil)},
	} {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "v", "v@example.test", core.WorkspaceRoleViewer)
		st.prefs["v"] = c.prefs
		service, _ := newTestService(st, q)
		service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "v"))
		if len(st.entries) != 1 || len(q.ofKind("email_send")) != 0 || st.entries[0].Category != CategoryForum {
			t.Errorf("%s: digest entries = %d, emails = %d", c.label, len(st.entries), len(q.ofKind("email_send")))
		}
	}
}

// TestAfterForumPostMailDisabled proves that the automatic subscriptions
// still record with mail disabled, and that routing then reads nothing and
// queues nothing (invariants 11 and 18; AC-2.4).
func TestAfterForumPostMailDisabled(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "r", "r@example.test", core.WorkspaceRoleViewer)
	st.forumSubscribe("ws", "fth-1", "sub", store.ForumSubscriptionSubscribed)
	service, _ := newTestService(st, q)
	service.MailEnabled = false
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "r"))
	if st.forumSubscription("ws", "fth-1", "a") != store.ForumSubscriptionSubscribed || st.forumSubscription("ws", "fth-1", "r") != store.ForumSubscriptionSubscribed {
		t.Fatal("mail disabled: the author or the mentioned person has no subscription")
	}
	if st.count() != 0 || st.forumListCalls != 0 || len(q.jobs) != 0 || len(st.entries) != 0 {
		t.Fatalf("mail disabled: store reads = %d, subscriber reads = %d, jobs = %d", st.count(), st.forumListCalls, len(q.jobs))
	}
	// A router with no store at all still records the subscriptions.
	only := newFakeStore()
	(&Router{ForumSubscriptions: only, Logf: func(string, ...any) {}}).AfterForumPost(t.Context(), forumPerson(store.ForumPostThread, "a", "r"))
	if only.forumSubscription("ws", "fth-1", "a") != store.ForumSubscriptionSubscribed || only.forumSubscription("ws", "fth-1", "r") != store.ForumSubscriptionSubscribed {
		t.Fatal("no mail service: the automatic subscriptions are missing")
	}
}

// TestAfterForumPostOrder proves that the automatic subscriptions are
// written before routing reads the thread's subscribers, author first, and
// each person once.
func TestAfterForumPostOrder(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "r", "r@example.test", core.WorkspaceRoleViewer)
	service, _ := newTestService(st, q)
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "r", "a", "r"))
	want := []string{"forum ensure ws/fth-1/a", "forum ensure ws/fth-1/r", "forum list ws/fth-1"}
	if strings.Join(st.ops, "|") != strings.Join(want, "|") {
		t.Fatalf("operations = %v, want %v", st.ops, want)
	}
	// A new thread notifies only its mentions, so it reads no subscribers.
	st2, q2 := newFakeStore(), &fakeQueue{}
	st2.member("ws", "r", "r@example.test", core.WorkspaceRoleViewer)
	service2, _ := newTestService(st2, q2)
	service2.AfterForumPost(t.Context(), forumPerson(store.ForumPostThread, "a", "r"))
	if st2.forumListCalls != 0 {
		t.Fatalf("a new thread read the subscribers %d times", st2.forumListCalls)
	}
}

// TestAfterForumPostFailures injects a failure at each step after the
// commit. A failed automatic subscription leaves the others and routing in
// place. A failed subscriber read routes the mentions only, never a wider
// audience. A failed recipient read routes nobody. A failed queue logs. A
// malformed post writes and routes nothing. None of them panics or reaches
// the caller (invariants 11 and 18; DEC-171(4)).
func TestAfterForumPostFailures(t *testing.T) {
	setup := func() (*fakeStore, *fakeQueue, *Router, *[]string) {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "m", "m@example.test", core.WorkspaceRoleViewer)
		st.member("ws", "sub", "sub@example.test", core.WorkspaceRoleViewer)
		st.forumSubscribe("ws", "fth-1", "sub", store.ForumSubscriptionSubscribed)
		service, logs := newTestService(st, q)
		return st, q, service, logs
	}

	st, q, service, logs := setup()
	st.forumEnsureErr["a"] = errors.New("write failed for secret-token-value")
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "m"))
	if st.forumSubscription("ws", "fth-1", "m") != store.ForumSubscriptionSubscribed || forumDeliveries(st, q, "m") != 1 || forumDeliveries(st, q, "sub") != 1 {
		t.Fatal("a failed author subscription stopped the other subscription or the routing")
	}
	if len(*logs) == 0 {
		t.Fatal("a failed automatic subscription was not logged")
	}

	st, q, service, _ = setup()
	st.forumListErr = errors.New("read failed")
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "m"))
	if forumDeliveries(st, q, "m") != 1 || forumDeliveries(st, q, "sub") != 0 {
		t.Fatalf("a failed subscriber read: mention deliveries = %d, subscriber deliveries = %d", forumDeliveries(st, q, "m"), forumDeliveries(st, q, "sub"))
	}

	st, q, service, _ = setup()
	st.forumListErr = errors.New("read failed")
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a"))
	if len(q.jobs) != 0 || len(st.entries) != 0 || st.calls != 1 {
		t.Fatalf("a failed subscriber read with no mention: jobs = %d, store reads = %d", len(q.jobs), st.calls)
	}

	st, q, service, logs = setup()
	q.err = errors.New("queue down")
	st.prefs["m"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "m"))
	if len(q.jobs) != 0 || len(*logs) == 0 {
		t.Fatal("a failed enqueue was not logged, or queued a job")
	}

	st, q, service, _ = setup()
	st.insertErr = errors.New("insert failed")
	service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "m"))
	if len(q.jobs) != 0 || len(st.entries) != 0 {
		t.Fatal("a failed digest insert scheduled a flush")
	}

	for _, bad := range []ForumPost{
		{Kind: store.ForumPostComment, WorkspaceID: "ws", ThreadID: "fth-1"},
		{Kind: store.ForumPostThread, WorkspaceID: "ws", ThreadID: "fth-1", CommentID: "fcm-1"},
		{Kind: "reply", WorkspaceID: "ws", ThreadID: "fth-1", CommentID: "fcm-1"},
		{Kind: store.ForumPostThread, ThreadID: "fth-1"},
		{Kind: store.ForumPostThread, WorkspaceID: "ws"},
	} {
		bad.Actor = core.Actor{ID: store.UserActorID("a"), Role: core.ActorUser}
		bad.MentionedUserIDs = []string{"m"}
		st, q, service, _ = setup()
		service.AfterForumPost(t.Context(), bad)
		if len(st.forumEnsureCalls) != 0 || st.calls != 0 || len(q.jobs) != 0 {
			t.Fatalf("a malformed post (kind %q) wrote or routed something", bad.Kind)
		}
	}

	var nilRouter *Router
	nilRouter.AfterForumPost(t.Context(), forumPerson(store.ForumPostThread, "a", "m"))
}

// TestAfterForumPostReplayAndKeys proves the stable keys of both post kinds,
// one digest entry for a replay, one active email job for a replay, and the
// immediate email job key of invariant 8.
func TestAfterForumPostReplayAndKeys(t *testing.T) {
	if got := ForumPostKey(ForumCommentCreatedKind, "fcm:1/x"); got != "forum.comment_created:fcm%3A1%2Fx" {
		t.Fatalf("comment key = %q", got)
	}
	if got := ForumPostKey(ForumThreadCreatedKind, "fth-1"); got != "forum.thread_created:fth-1" {
		t.Fatalf("thread key = %q", got)
	}
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "d", "d@example.test", core.WorkspaceRoleViewer)
	st.member("ws", "i", "i@example.test", core.WorkspaceRoleViewer)
	st.prefs["i"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service, _ := newTestService(st, q)
	post := forumPerson(store.ForumPostComment, "a", "d", "i")
	for range 2 {
		service.AfterForumPost(t.Context(), post)
	}
	if len(st.entries) != 1 || st.entries[0].SourceEventKey != "ws:forum.comment_created:fcm-1" || st.entries[0].SubjectType != SubjectForumThread || st.entries[0].SubjectID != "fth-1" {
		t.Fatalf("digest entries after a replay = %d", len(st.entries))
	}
	emails := q.ofKind("email_send")
	if len(emails) != 1 || emails[0].key != "notif:ws:forum.comment_created:fcm-1:i" {
		t.Fatalf("email jobs after a replay = %d", len(emails))
	}
	if digests := q.ofKind("notification_digest"); len(digests) != 1 {
		t.Fatalf("digest jobs after a replay = %d, want 1", len(digests))
	}
	// Another comment on the same thread has its own key.
	other := post
	other.CommentID = "fcm-2"
	service.AfterForumPost(t.Context(), other)
	if len(st.entries) != 2 || len(q.ofKind("email_send")) != 2 {
		t.Fatalf("a second comment: entries = %d, emails = %d", len(st.entries), len(q.ofKind("email_send")))
	}
}

// TestAfterForumPostEmail proves both formats of an immediate Forum email:
// the thread title and the author, no post body, the thread link under the
// public URL with escaped segments and a kept prefix, no link when the URL
// is unset, the Settings footer, no station, and a one-line subject
// (invariants 12, 15, and 19).
func TestAfterForumPostEmail(t *testing.T) {
	for _, c := range []struct {
		label, publicURL, link string
		post                   ForumPost
		subject, author        string
	}{
		{"reply", "https://conveyor.example.test/", "https://conveyor.example.test/w/ws/forum/fth-1", forumPerson(store.ForumPostComment, "a", "i"),
			"New reply from Author a: Release plan (Name of ws)", "Author a"},
		{"new thread by a Companion", "https://conveyor.example.test/base/", "https://conveyor.example.test/base/w/ws/forum/fth-1", forumCompanion(store.ForumPostThread, "owner", "i"),
			"Night shift (@scout) mentioned you in a new thread: Release plan (Name of ws)", "Night shift (@scout)"},
		{"no public URL", "", "", forumPerson(store.ForumPostComment, "a", "i"), "New reply from Author a: Release plan (Name of ws)", "Author a"},
	} {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "i", "i@example.test", core.WorkspaceRoleViewer)
		st.prefs["i"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
		service, _ := newTestService(st, q)
		service.PublicURL = c.publicURL
		post := c.post
		post.ThreadTitle = "Release plan"
		service.AfterForumPost(t.Context(), post)
		emails := q.ofKind("email_send")
		if len(emails) != 1 {
			t.Fatalf("%s: emails = %d", c.label, len(emails))
		}
		email := emails[0].args.(queue.EmailSendArgs)
		if email.Subject != c.subject || strings.ContainsAny(email.Subject, "\r\n") {
			t.Errorf("%s: subject = %q", c.label, email.Subject)
		}
		for _, part := range []string{email.Text, email.HTML} {
			if !strings.Contains(part, "Release plan") || !strings.Contains(part, c.author) || !strings.Contains(part, "Name of ws") {
				t.Errorf("%s: a part lacks the title, the author, or the workspace", c.label)
			}
			if strings.Contains(part, "body of") {
				t.Errorf("%s: a part holds post text", c.label)
			}
			if c.link != "" && !strings.Contains(part, c.link) {
				t.Errorf("%s: a part lacks the thread link", c.label)
			}
			if c.link == "" && strings.Contains(part, "/forum/") {
				t.Errorf("%s: a part has a thread link with no public URL", c.label)
			}
		}
		if c.link != "" && !strings.Contains(email.Text, strings.TrimSuffix(c.publicURL, "/")+"/w/ws/settings") {
			t.Errorf("%s: the text part lacks the Settings link", c.label)
		}
		if strings.Contains(email.HTML, `class="cv-panel"`) || strings.Contains(email.HTML, ">"+StationMerge+"</td>") {
			t.Errorf("%s: the email shows a station", c.label)
		}
		if !slices.Equal(email.RecipientWorkspaceIDs, []string{"ws"}) || email.RecipientUserID != "i" {
			t.Errorf("%s: the send check does not name the person and workspace", c.label)
		}
	}

	// User text is escaped in HTML and folded to one line everywhere, and
	// an ID cannot add a path segment.
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "i", "i@example.test", core.WorkspaceRoleViewer)
	st.prefs["i"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service, _ := newTestService(st, q)
	post := forumPerson(store.ForumPostComment, "a", "i")
	post.ThreadID = "fth/../x?y#z"
	post.ThreadTitle = "<script>alert(1)</script>\r\nBcc: x@example.test"
	post.Author.DisplayName = "<b>Mallory</b>"
	service.AfterForumPost(t.Context(), post)
	email := q.ofKind("email_send")[0].args.(queue.EmailSendArgs)
	if strings.Contains(email.HTML, "<script>") || strings.Contains(email.HTML, "<b>Mallory") || strings.ContainsAny(email.Subject, "\r\n") {
		t.Fatal("user text is not escaped or folded")
	}
	if !strings.Contains(email.Text, "/w/ws/forum/fth%2F..%2Fx%3Fy%23z") {
		t.Fatal("the thread ID is not escaped in the link")
	}
}

// TestAfterForumPostAccessLossBeforeSend proves the check before each send:
// a person who lost membership, lost view_workspace, or was deactivated
// after the post gets no immediate email and no digest entry at flush
// (invariant 7; AC-3.3).
func TestAfterForumPostAccessLossBeforeSend(t *testing.T) {
	for _, loss := range []struct {
		label string
		apply func(st *fakeStore)
	}{
		{"removed from the workspace", func(st *fakeStore) { delete(st.members, "ws/r") }},
		{"lost view_workspace", func(st *fakeStore) { st.members["ws/r"] = core.WorkspaceRole("retired") }},
		{"deactivated", func(st *fakeStore) { st.inactive["r"] = true }},
	} {
		for _, mode := range []string{ModeImmediate, ModeDigest} {
			st, q := newFakeStore(), &fakeQueue{}
			st.member("ws", "r", "r@example.test", core.WorkspaceRoleViewer)
			st.prefs["r"] = savedPrefs(allModes(mode), ScopeAll, nil)
			service, _ := newTestService(st, q)
			service.AfterForumPost(t.Context(), forumPerson(store.ForumPostComment, "a", "r"))
			if forumDeliveries(st, q, "r") != 1 {
				t.Fatalf("%s, %s: no delivery before the loss", loss.label, mode)
			}
			loss.apply(st)
			if mode == ModeImmediate {
				email := q.ofKind("email_send")[0].args.(queue.EmailSendArgs)
				allowed, err := service.CheckRecipient(t.Context(), email.RecipientUserID, email.RecipientWorkspaceIDs)
				if err != nil || allowed {
					t.Errorf("%s: the send check allowed=%t", loss.label, allowed)
				}
				continue
			}
			due := st.entries[0].DeliverAfter
			service.Now = func() time.Time { return due }
			args := queue.NotificationDigestArgs{WorkspaceID: "ws", UserID: "r", WindowKey: "w", DeliverAfter: due}
			if err := service.FlushDigest(t.Context(), "ws", args); err != nil {
				t.Fatalf("%s: flush returned an error", loss.label)
			}
			if len(q.ofKind("email_send")) != 0 {
				t.Errorf("%s: the digest sent the forum entry", loss.label)
			}
		}
	}
}

// summaryStopFixture is one task on a real store, read by the router as in
// production. write appends one task event under a watch, or without one, and
// ends every active job first, so a repeated notice would show as a new job.
type summaryStopFixture struct {
	t       *testing.T
	ctx     context.Context
	st      store.Store
	service *Router
	q       *fakeQueue
	task    string
}

func newSummaryStopFixture(t *testing.T) *summaryStopFixture {
	t.Helper()
	service, q, _ := newWatchFixture(t)
	f := &summaryStopFixture{t: t, ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "ws"), st: store.NewMemory(), service: service, q: q, task: "summary"}
	if err := f.st.CreateTask(f.ctx, core.Task{ID: f.task, Workspace: "ws", Repo: "app", Title: "Summary title", State: core.TaskRunning, PolicyVersion: 1, CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	service.Tasks = StoreTaskStates(f.st, nil)
	return f
}

func (f *summaryStopFixture) write(watched bool, kind string, payload map[string]any) core.Event {
	f.t.Helper()
	f.q.complete()
	ctx, done := f.ctx, func(error) {}
	if watched {
		ctx, done = f.service.WatchTasks(f.ctx, f.task)
	}
	err := f.st.AppendEvent(ctx, core.Event{TaskID: f.task, Kind: kind, Payload: core.JSONPayload(payload)})
	done(err)
	if err != nil {
		f.t.Fatal(err)
	}
	events := f.events()
	if last := events[len(events)-1]; last.Kind == kind {
		return last
	}
	f.t.Fatalf("the store kept no %s event", kind)
	return core.Event{}
}

func (f *summaryStopFixture) events() []core.Event {
	f.t.Helper()
	events, err := f.st.ListEvents(f.ctx, f.task)
	if err != nil {
		f.t.Fatal(err)
	}
	return events
}

func (f *summaryStopFixture) emails() []string {
	out := []string{}
	for _, job := range f.q.ofKind("email_send") {
		out = append(out, job.key)
	}
	return out
}

// requireEmails requires exactly one email for each of the stops, in order.
func (f *summaryStopFixture) requireEmails(label string, stops ...core.Event) {
	f.t.Helper()
	want := []string{}
	for _, stop := range stops {
		want = append(want, fmt.Sprintf("notif:ws:task:%s:forge_failure:event-%d:op", f.task, stop.ID))
	}
	if got := f.emails(); !slices.Equal(got, want) {
		f.t.Fatalf("%s: emails %v, want %v", label, got, want)
	}
}

func summaryPayload(more map[string]any) map[string]any {
	payload := map[string]any{"pr_key": "org/repo#42", "generation": 1, "error_class": "forge"}
	for key, value := range more {
		payload[key] = value
	}
	return payload
}

// One stopped summary sends one notice, and only the write that stopped it
// sends it. A failure with a planned round, a write beside an open stop and the
// retry send none, and a later stop is a new one. A stop that was there before
// anything watched the task, as after an upgrade, sends none either.
func TestStopNoticeIdentity(t *testing.T) {
	f := newSummaryStopFixture(t)
	f.write(true, store.VerificationDeliveryFailedEvent, summaryPayload(map[string]any{"next_attempt_at": testNow.Add(time.Hour)}))
	f.requireEmails("a failure with a planned round")
	f.write(true, store.VerificationDeliveryRetryEvent, summaryPayload(nil))
	first := f.write(true, store.VerificationDeliveryFailedEvent, summaryPayload(nil))
	f.requireEmails("the stop", first)
	f.write(true, "task.note", map[string]any{"text": "unrelated"})
	f.requireEmails("an unrelated write beside the stop", first)

	// Reading the open stop again changes nothing and sends nothing.
	before := f.events()
	for range 2 {
		state, err := f.service.Tasks(f.ctx, f.task, testNow)
		if err != nil || state.Reason != "forge_failure" || state.Occurrence != eventOccurrence(first.ID) {
			t.Fatalf("read of the open stop: reason=%s occurrence=%s err=%v", state.Reason, state.Occurrence, err)
		}
	}
	if after := f.events(); !reflect.DeepEqual(after, before) {
		t.Fatalf("a read changed the events from %+v to %+v", before, after)
	}
	f.requireEmails("two reads of the stop", first)

	f.write(true, store.VerificationDeliveryRetryEvent, summaryPayload(nil))
	f.requireEmails("the retry", first)
	second := f.write(true, store.VerificationDeliveryFailedEvent, summaryPayload(nil))
	if second.ID == first.ID {
		t.Fatal("the second stop has the first one's event")
	}
	f.requireEmails("a later stop", first, second)

	upgraded := newSummaryStopFixture(t)
	old := upgraded.write(false, store.VerificationDeliveryFailedEvent, summaryPayload(nil))
	upgraded.write(true, "task.note", map[string]any{"text": "unrelated"})
	state, err := upgraded.service.Tasks(upgraded.ctx, upgraded.task, testNow)
	if err != nil || state.Occurrence != eventOccurrence(old.ID) {
		t.Fatalf("the earlier stop is not the live one: occurrence=%s err=%v", state.Occurrence, err)
	}
	upgraded.requireEmails("a stop from before the upgrade")
	upgraded.write(true, store.VerificationDeliveryRetryEvent, summaryPayload(nil))
	upgraded.requireEmails("the retry of a stop from before the upgrade", upgraded.write(true, store.VerificationDeliveryFailedEvent, summaryPayload(nil)))
}

// A stopped summary is a failure, so each person hears of it as their failures
// setting says. Everyone's approvals setting says the opposite here, so a stop
// routed as an approval would reach the wrong people.
func TestStopNoticeSettings(t *testing.T) {
	f := newSummaryStopFixture(t)
	st := f.service.Store.(*fakeStore)
	person := func(id, failures, approvals string) {
		st.member("ws", id, id+"@example.test", core.WorkspaceRoleOperator)
		modes := allModes(ModeOff)
		modes[CategoryFailures], modes[CategoryApprovals] = failures, approvals
		st.prefs[id] = savedPrefs(modes, ScopeAll, nil)
	}
	modes := allModes(ModeOff)
	modes[CategoryFailures] = ModeImmediate
	st.prefs["op"] = savedPrefs(modes, ScopeAll, nil)
	person("digest", ModeDigest, ModeOff)
	person("off", ModeOff, ModeImmediate)
	person("excluded", ModeImmediate, ModeDigest)
	st.subscribe("ws", f.task, "excluded", store.TaskSubscriptionUnsubscribed)

	stop := f.write(true, store.VerificationDeliveryFailedEvent, summaryPayload(nil))
	f.requireEmails("the immediate reader alone", stop)
	key := fmt.Sprintf("task:%s:forge_failure:event-%d", f.task, stop.ID)
	if len(st.entries) != 1 || st.entries[0].UserID != "digest" || st.entries[0].Category != CategoryFailures || !strings.Contains(st.entries[0].SourceEventKey, key) {
		t.Fatalf("digest entries %+v, want one failure of the digest reader for %s", st.entries, key)
	}
	if jobs := f.q.ofKind("notification_digest"); len(jobs) != 1 || !strings.Contains(jobs[0].key, "digest") {
		t.Fatalf("digest jobs %+v, want the digest reader's", jobs)
	}

	// The person who left the task hears of the next stop after coming back.
	st.subscribe("ws", f.task, "excluded", store.TaskSubscriptionSubscribed)
	f.write(true, store.VerificationDeliveryRetryEvent, summaryPayload(nil))
	again := f.write(true, store.VerificationDeliveryFailedEvent, summaryPayload(nil))
	emails := f.emails()
	if want := fmt.Sprintf("notif:ws:task:%s:forge_failure:event-%d:excluded", f.task, again.ID); len(emails) != 3 || !slices.Contains(emails, want) {
		t.Fatalf("emails after coming back %v, want %s and the immediate reader's", emails, want)
	}
	if len(st.entries) != 2 {
		t.Fatalf("digest entries after the second stop: %+v", st.entries)
	}
}
