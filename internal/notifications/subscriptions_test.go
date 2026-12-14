package notifications

// Automatic task subscriptions and the routing barrier
// (req-operator-notifications AC-5.2, AC-5.3, AC-5.4;
// component-operator-notifications invariants 11, 14, and 17; DEC-163(4),
// (5)). Failure messages print fixed labels and counts.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func personCtx(ctx context.Context, userID string) context.Context {
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(userID), Role: core.ActorHuman})
}

func TestSubscriptionsRecordOnlyPeopleAndKeepOptOuts(t *testing.T) {
	st := newFakeStore()
	service, _ := newTestService(st, &fakeQueue{})
	// Mail is off: the recorder does not depend on it (invariant 11).
	service.MailEnabled = false
	subs := service.Subscriptions()
	ctx := personCtx(t.Context(), "creator")

	st.subscribe("ws", "t1", "assignee", store.TaskSubscriptionUnsubscribed)
	st.subscribe("ws", "t1", "optout", store.TaskSubscriptionUnsubscribed)
	subs.Created(ctx, "ws", "t1", "assignee")
	subs.Participant(personCtx(t.Context(), "optout"), "ws", "t1")
	subs.Participant(store.WithActor(t.Context(), store.SystemActor("triage")), "ws", "t1")
	subs.Participant(t.Context(), "ws", "t1")
	cases := []struct{ user, want string }{
		{"creator", store.TaskSubscriptionSubscribed},
		// The assignment replaces an unsubscribed row (AC-5.3).
		{"assignee", store.TaskSubscriptionSubscribed},
		// Participation keeps an unsubscribed row (AC-5.4).
		{"optout", store.TaskSubscriptionUnsubscribed},
	}
	for _, c := range cases {
		if got := st.subscription("ws", "t1", c.user); got != c.want {
			t.Errorf("%s: state = %q, want %q", c.user, got, c.want)
		}
	}
	// A system actor and a context with no actor recorded nothing.
	if len(st.subscriptions) != 3 {
		t.Fatalf("rows = %d, want 3: a non-person actor was subscribed", len(st.subscriptions))
	}
	// A cleared assignment, an empty assignee, records nothing.
	subs.Assigned(ctx, "ws", "t1", "")
	if len(st.subscriptions) != 3 {
		t.Fatalf("an empty assignee recorded a row")
	}
}

func TestSubscriptionsFailureIsLoggedAndAdvisory(t *testing.T) {
	st := newFakeStore()
	st.ensureErr = errors.New("write failed for op@example.test")
	service, logs := newTestService(st, &fakeQueue{})
	if service.Subscriptions().Ensure(personCtx(t.Context(), "op"), "ws", "t1", "op", false) {
		t.Fatalf("a failed write reported success")
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "task subscription not recorded") {
		t.Fatalf("the failed subscription write was not logged once")
	}
	// A zero recorder and a nil router record nothing and do not fail.
	var nilRouter *Router
	if nilRouter.Subscriptions().Ensure(t.Context(), "ws", "t1", "op", true) || (Subscriptions{}).Ensure(t.Context(), "ws", "t1", "op", true) {
		t.Fatalf("a recorder with no store reported a write")
	}
}

// Under the barrier, a direct Notify, a task watch's after-write work, and
// the release of a held side-effect lock all wait until the barrier is
// released, so a subscription recorded in between is read by routing
// (invariant 17). A failed write queues nothing.
func TestHoldRoutingDefersEveryRoutingStep(t *testing.T) {
	service, q, tasks := newWatchFixture(t)
	st := service.Store.(*fakeStore)
	st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
	tasks.after["t1"] = live("plan_approval", "event-5")
	tasks.after["t2"] = live("merge_approval", "event-8")

	ctx, release := service.HoldRouting(t.Context())
	// A watched write that commits.
	watched, done := service.WatchTasks(ctx, "t1")
	write(watched, core.Event{TaskID: "t1", ID: 5, Kind: "x"})
	done(nil)
	// A watched write under a held lock, which releases before the barrier.
	held, unlock := service.HoldUntilUnlocked(ctx, "t2")
	lockedWatch, lockedDone := service.WatchTasks(held, "t2")
	write(lockedWatch, core.Event{TaskID: "t2", ID: 8, Kind: "x"})
	lockedDone(nil)
	unlock()
	// A failed write queues nothing.
	failed, failedDone := service.WatchTasks(ctx, "t3")
	write(failed, core.Event{TaskID: "t3", ID: 9, Kind: "x"})
	failedDone(errors.New("rolled back"))
	// A direct Notify.
	service.Notify(ctx, categoryEvent("ws", CategoryCompletions))
	if len(q.jobs) != 0 || st.subListCalls != 0 {
		t.Fatalf("routing ran before the barrier was released (%d jobs, %d subscription reads)", len(q.jobs), st.subListCalls)
	}
	// The handler records the subscriptions, then releases the barrier.
	subs := service.Subscriptions()
	subs.Participant(personCtx(ctx, "op"), "ws", "t1")
	subs.Participant(personCtx(ctx, "op"), "ws", "t2")
	release()
	release()
	// The two watched occurrences and the direct completion on t1.
	if got := len(q.ofKind("email_send")); got != 3 {
		t.Fatalf("emails after release = %d, want 3 on the two subscribed tasks", got)
	}
	// Each subscription write precedes the first subscription read.
	firstList := slices.IndexFunc(st.ops, func(op string) bool { return strings.HasPrefix(op, "list ") })
	lastEnsure := -1
	for i, op := range st.ops {
		if strings.HasPrefix(op, "ensure ") {
			lastEnsure = i
		}
	}
	if firstList < 0 || lastEnsure < 0 || lastEnsure > firstList {
		t.Fatalf("subscription writes and reads ran out of order: %v", st.ops)
	}
	// After the release, routing runs at once.
	tasks.after["t4"] = live("plan_approval", "event-11")
	st.subscribe("ws", "t4", "op", store.TaskSubscriptionSubscribed)
	after, afterDone := service.WatchTasks(ctx, "t4")
	write(after, core.Event{TaskID: "t4", ID: 11, Kind: "x"})
	afterDone(nil)
	if got := len(q.ofKind("email_send")); got != 4 {
		t.Fatalf("a write after the release did not route at once")
	}
}

// With mail disabled the barrier is not taken and routing reads nothing,
// while the command plane's watch still gives an assignment its hook, so the
// assignee's subscription is recorded (invariant 11; AC-5.3).
func TestDisabledRoutingStillRecordsAssignments(t *testing.T) {
	st := newFakeStore()
	service, _ := newTestService(st, &fakeQueue{})
	service.MailEnabled = false
	ctx, release := service.HoldRouting(t.Context())
	release()
	if ctx != t.Context() {
		t.Fatalf("a disabled router took the routing barrier")
	}
	watched, done := service.WatchTasks(t.Context(), "t1")
	if !taskops.HasAssignmentHook(watched) {
		t.Fatalf("the watch gave the write no assignment hook")
	}
	plane := taskops.New(&assigningBackend{assignee: "bob"})
	taskops.InstallWatch(service.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
	if _, err := plane.SetAssignee(store.WithWorkspace(t.Context(), "ws"), "t1", "bob"); err != nil {
		t.Fatalf("assignment failed")
	}
	done(nil)
	if st.subscription("ws", "t1", "bob") != store.TaskSubscriptionSubscribed || st.count() != 0 {
		t.Fatalf("the assignment was not subscribed, or disabled routing read the store")
	}
}

// An assignment to a Companion connection subscribes no one: the
// subscription rule names a user, and neither the connection nor its owner
// is the assignee (req-operator-notifications AC-5.3). A member assignment
// that follows still subscribes the member.
func TestConnectionAssignmentSubscribesNoOne(t *testing.T) {
	st := newFakeStore()
	service, _ := newTestService(st, &fakeQueue{})
	service.MailEnabled = false
	taskops.InstallWatch(service.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
	ctx := store.WithWorkspace(t.Context(), "ws")
	connection := &assigningBackend{companion: "cmp_1"}
	if _, err := taskops.New(connection).SetAssignee(ctx, "t1", "", "cmp_1"); err != nil {
		t.Fatalf("assignment failed: %v", err)
	}
	for _, user := range []string{"", "cmp_1", "usr_owner"} {
		if got := st.subscription("ws", "t1", user); got != "" {
			t.Fatalf("a connection assignment subscribed %q: %q", user, got)
		}
	}
	if _, err := taskops.New(&assigningBackend{assignee: "bob"}).SetAssignee(ctx, "t1", "bob"); err != nil {
		t.Fatalf("assignment failed: %v", err)
	}
	if st.subscription("ws", "t1", "bob") != store.TaskSubscriptionSubscribed {
		t.Fatalf("a member assignment after a connection did not subscribe the member")
	}
}

// assigningBackend answers SetTaskAssigneeCommand with the task assigned to
// the member assignee, or to the connection companion when it is set.
type assigningBackend struct {
	taskops.Backend
	assignee  string
	companion string
}

func (b *assigningBackend) SetTaskAssigneeCommand(_ context.Context, _ taskops.TaskLease, id, _, _ string) (core.Task, error) {
	if b.companion != "" {
		return core.Task{ID: id, Workspace: "ws", Assignee: &core.TaskAssignee{CompanionID: b.companion, Name: "bot"}}, nil
	}
	return core.Task{ID: id, Workspace: "ws", Assignee: &core.TaskAssignee{UserID: b.assignee}}, nil
}
