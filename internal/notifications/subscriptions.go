package notifications

import (
	"context"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Subscriptions records the automatic task subscriptions of committed task
// writes (req-operator-notifications AC-5.2, AC-5.3, AC-5.4;
// component-operator-notifications invariants 11 and 17; DEC-163(4), (5)).
//
//   - The person who creates a task is subscribed to it, unless that person
//     holds an explicit unsubscribed row.
//   - The person a task is assigned to is subscribed to it, and the
//     assignment replaces an unsubscribed row.
//   - A person who takes an operator participation act on a task is
//     subscribed to it, unless that person holds an unsubscribed row.
//
// It does not depend on outbound mail: a process with mail disabled still
// records each subscription (invariant 11). Every write is advisory. A
// failed write is logged and never fails, retries, or rolls back the write
// that caused it. Only a person is subscribed: a system, worker, agent,
// provider, or link actor records nothing (invariant 14).
//
// A zero Subscriptions, or one with no store, records nothing.
type Subscriptions struct {
	Store store.NotificationStore
	Now   func() time.Time
	Logf  func(format string, args ...any)
}

// Subscriptions returns the automatic subscription recorder that shares the
// router's store, clock, and log. It does not check MailEnabled. A nil
// router returns the zero recorder.
func (s *Router) Subscriptions() Subscriptions {
	if s == nil {
		return Subscriptions{}
	}
	return Subscriptions{Store: s.Store, Now: s.Now, Logf: s.Logf}
}

func (s Subscriptions) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s Subscriptions) logf(format string, args ...any) {
	(&Router{Logf: s.Logf}).logf(format, args...)
}

// Ensure records userID's subscription to the task: subscribed when the
// person holds no row, and with override also when the person holds an
// unsubscribed row. It reports whether the write succeeded. A failure is
// logged with a redacted error and goes no further.
func (s Subscriptions) Ensure(ctx context.Context, workspaceID, taskID, userID string, override bool) (ok bool) {
	if s.Store == nil || workspaceID == "" || taskID == "" || userID == "" {
		return false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logf("task subscription not recorded: the write stopped on an internal fault. workspace=%s task=%s", workspaceID, taskID)
			ok = false
		}
	}()
	// The triggering write is committed: the subscription keeps the
	// caller's values but not its cancellation.
	ctx = store.WithWorkspace(context.WithoutCancel(ctx), workspaceID)
	if err := s.Store.EnsureTaskSubscription(ctx, workspaceID, taskID, userID, override, s.now()); err != nil {
		s.logf("task subscription not recorded: the write failed. workspace=%s task=%s error=%q", workspaceID, taskID, logText(err))
		return false
	}
	return true
}

// Participant subscribes the person who made the change in ctx to the task
// and leaves an unsubscribed row as it is (AC-5.4). A non-person actor
// records nothing.
func (s Subscriptions) Participant(ctx context.Context, workspaceID, taskID string) {
	s.Ensure(ctx, workspaceID, taskID, ActorUserID(ctx), false)
}

// Created subscribes the person who created the task, leaving an
// unsubscribed row as it is (AC-5.2), and then the task's initial assignee,
// replacing an unsubscribed row (AC-5.3). A task a system actor created
// records no creator subscription.
func (s Subscriptions) Created(ctx context.Context, workspaceID, taskID, assigneeUserID string) {
	s.Participant(ctx, workspaceID, taskID)
	s.Assigned(ctx, workspaceID, taskID, assigneeUserID)
}

// Assigned subscribes the task's committed assignee and replaces an
// unsubscribed row (AC-5.3). An empty assignee, a cleared assignment,
// records nothing and removes no earlier subscription.
func (s Subscriptions) Assigned(ctx context.Context, workspaceID, taskID, assigneeUserID string) {
	s.Ensure(ctx, workspaceID, taskID, assigneeUserID, true)
}

// AssignmentHook returns the command plane's assignment hook
// (taskops.WithAssignmentHook) that subscribes a committed task's assignee.
// The plane calls it after the assignment commits and before the write's
// notification watch ends, so the subscription is recorded before routing
// reads the task's subscriptions.
func (s Subscriptions) AssignmentHook() taskops.AssignmentHook {
	return func(ctx context.Context, task core.Task) {
		if task.Assignee == nil {
			return
		}
		workspaceID := task.Workspace
		if workspaceID == "" {
			workspaceID, _ = store.WorkspaceFromContext(ctx)
		}
		s.Assigned(ctx, workspaceID, task.ID, task.Assignee.UserID)
	}
}

// withAssignmentSubscriptions gives ctx the assignment hook of the router's
// store, unless ctx already holds one. The command plane's watch calls it
// before the mail check, so an assignment records its subscription with
// mail disabled too (invariant 11).
func (s *Router) withAssignmentSubscriptions(ctx context.Context) context.Context {
	if s == nil || s.Store == nil || taskops.HasAssignmentHook(ctx) {
		return ctx
	}
	return taskops.WithAssignmentHook(ctx, s.Subscriptions().AssignmentHook())
}

// The routing barrier makes notification routing wait until the automatic
// subscriptions of a write are recorded (component-operator-notifications
// invariants 11 and 17: "the automatic subscription commits before
// notification routing evaluates any occurrence opened by the same write").
// A handler that commits a task write and then records a subscription takes
// the barrier first. Every routing step that the write's nested callbacks
// start under it waits: a task watch's after-write reads, the routing of a
// held side-effect lock's release, and each direct Notify. Each waiting step
// runs when the handler releases the barrier, in the order it was queued,
// outside every database transaction and task side-effect lock. A watch on a
// failed write queues nothing, and a queued step of a committed write runs
// even when a later step of the handler fails.

type barrierKey struct{}

type routingBarrier struct {
	mu       sync.Mutex
	work     []func()
	released bool
}

// HoldRouting returns a context whose routing waits and the function that
// releases it. The release runs every waiting step and is safe to call more
// than once. With routing disabled, or inside a barrier not yet released,
// it returns ctx unchanged and a release that does nothing.
func (s *Router) HoldRouting(ctx context.Context) (context.Context, func()) {
	if !s.enabled() {
		return ctx, func() {}
	}
	if outer, ok := ctx.Value(barrierKey{}).(*routingBarrier); ok && !outer.isReleased() {
		return ctx, func() {}
	}
	barrier := &routingBarrier{}
	return context.WithValue(ctx, barrierKey{}, barrier), barrier.release
}

func (b *routingBarrier) isReleased() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.released
}

func (b *routingBarrier) release() {
	b.mu.Lock()
	work := b.work
	b.work, b.released = nil, true
	b.mu.Unlock()
	for _, run := range work {
		run()
	}
}

// deferRouting queues work for the release of the barrier in ctx and
// reports true, or reports false when ctx holds no barrier or its barrier
// was released.
func deferRouting(ctx context.Context, work func()) bool {
	barrier, ok := ctx.Value(barrierKey{}).(*routingBarrier)
	if !ok {
		return false
	}
	barrier.mu.Lock()
	defer barrier.mu.Unlock()
	if barrier.released {
		return false
	}
	barrier.work = append(barrier.work, work)
	return true
}

// runRouting runs work with ctx now, or at the release of the barrier in
// ctx. A queued step keeps ctx's values but not its cancellation, because
// the write it routes is committed.
func runRouting(ctx context.Context, work func(context.Context)) {
	detached := context.WithoutCancel(ctx)
	if deferRouting(ctx, func() { work(detached) }) {
		return
	}
	work(ctx)
}
