package store

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// WorkOrderKey is one order's place in the live queue: the time it entered the
// queue, then its ID (DEC-247).
type WorkOrderKey struct {
	QueueEnteredAt time.Time
	ID             string
}

// QueueKey returns the live queue key of a projected order. ProjectWorkOrderAt
// has already moved an expired claim to its lease expiry. The time is cut to
// the microsecond that both databases store, so every backend and the cursor
// compare the same value.
func QueueKey(order core.WorkOrder) WorkOrderKey {
	return WorkOrderKey{QueueEnteredAt: queueInstant(order.QueueEnteredAt), ID: order.ID}
}

// Compare orders keys oldest queue entry first, then by ID.
func (k WorkOrderKey) Compare(other WorkOrderKey) int {
	if c := k.QueueEnteredAt.Compare(other.QueueEnteredAt); c != 0 {
		return c
	}
	return strings.Compare(k.ID, other.ID)
}

func sortLiveQueue(orders []core.WorkOrder) {
	slices.SortFunc(orders, func(a, b core.WorkOrder) int { return QueueKey(a).Compare(QueueKey(b)) })
}

func queueInstant(at time.Time) time.Time { return at.UTC().Truncate(time.Microsecond) }

// clockElapsed reports whether a stored deadline has passed at now, compared at
// the precision the databases store. A zero deadline never passes.
func clockElapsed(deadline, now time.Time) bool {
	return !deadline.IsZero() && !queueInstant(deadline).After(queueInstant(now))
}

// reenterQueueAtLeaseExpiry gives an order whose claim expired the queue entry
// of a requeued order: the lease expiry, behind every order that waited by
// then (DEC-247). The queue deadline keeps its distance from the entry. Call it
// before the claim's fields are cleared. The projection and the stored expiry
// both use it, so they agree.
func reenterQueueAtLeaseExpiry(order *core.WorkOrder) {
	if order.LeaseExpiresAt.IsZero() {
		return
	}
	window := order.QueueDeadline.Sub(order.QueueEnteredAt)
	if window <= 0 {
		window = config.DefaultWorkOrderQueueTimeout
	}
	order.QueueEnteredAt = queueInstant(order.LeaseExpiresAt)
	order.QueueDeadline = order.QueueEnteredAt.Add(window)
}

// QueueEntryAtLeaseExpiry returns the queue entry and deadline that the stored
// expiry of a claim writes.
func QueueEntryAtLeaseExpiry(order core.WorkOrder) (entered, deadline time.Time) {
	reenterQueueAtLeaseExpiry(&order)
	return order.QueueEnteredAt, order.QueueDeadline
}

type LiveWorkOrderQuery struct {
	Stage      core.Stage
	State      string
	Now        time.Time
	Limit      int
	Offset     int
	Candidates bool
	After      *WorkOrderKey
}

// sqlBinder appends one argument and returns its placeholder. PostgreSQL
// numbers placeholders and SingleStore repeats "?", so every fragment binds in
// the order its placeholders appear in the statement.
func sqlBinder(args *[]any, postgres bool) func(any) string {
	return func(value any) string {
		*args = append(*args, value)
		if postgres {
			return fmt.Sprintf("$%d", len(*args))
		}
		return "?"
	}
}

// liveQueueEntrySQL is the queue entry ProjectWorkOrderAt gives a stored row at
// now: the lease expiry of an expired claim whose execution deadline has not
// passed, and queue_entered_at for every other row.
func liveQueueEntrySQL(bind func(any) string, now time.Time) string {
	return "CASE WHEN state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= " + bind(now) +
		" AND (execution_deadline IS NULL OR execution_deadline > " + bind(now) + ") THEN lease_expires_at ELSE queue_entered_at END"
}

// LiveWorkOrderSort returns the ORDER BY terms of the live queue reads and args
// with the terms' arguments appended.
func LiveWorkOrderSort(args []any, now time.Time, postgres bool) (string, []any) {
	entry := liveQueueEntrySQL(sqlBinder(&args, postgres), queueInstant(now))
	return entry + ",id", args
}

// LiveWorkOrderPredicate applies clock state before pagination. The candidate
// predicate is deliberately broader than claim admission for legacy stale rows.
func LiveWorkOrderPredicate(workspace string, q LiveWorkOrderQuery, postgres bool) (string, []any) {
	args := []any{}
	bind := sqlBinder(&args, postgres)
	q.Now = queueInstant(q.Now)
	where := "workspace_id=" + bind(workspace) + " AND state IN ('queued','claimed','stale','timed_out')"
	if q.Stage != "" {
		where += " AND stage=" + bind(q.Stage)
	}
	if q.State != "" {
		state := q.State
		if state == "claimable" {
			state = "queued"
		}
		projected := "CASE WHEN state IN ('queued','stale','claimed') AND execution_deadline IS NOT NULL AND execution_deadline <= " + bind(q.Now) + " THEN 'timed_out' WHEN state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= " + bind(q.Now) + " THEN 'queued' WHEN state='stale' THEN 'queued' ELSE state END"
		where += " AND (" + projected + ")=" + bind(state)
	}
	if q.Candidates {
		where += " AND (state='stale' OR (state='queued' AND NOT retry_suppressed AND queue_blocked_at IS NULL AND (next_retry_at IS NULL OR next_retry_at <= " + bind(q.Now) + ")) OR (state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= " + bind(q.Now) + " AND claimant_id LIKE 'run:%' AND LENGTH(claimant_id)>4))"
	}
	if q.After != nil {
		entered := queueInstant(q.After.QueueEnteredAt)
		where += " AND (" + liveQueueEntrySQL(bind, q.Now) + " > " + bind(entered)
		where += " OR (" + liveQueueEntrySQL(bind, q.Now) + " = " + bind(entered) + " AND id > " + bind(q.After.ID) + "))"
	}
	return where, args
}
