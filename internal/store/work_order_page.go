package store

import (
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type WorkOrderKey struct {
	CreatedAt time.Time
	ID        string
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

// LiveWorkOrderPredicate applies clock state before pagination. The candidate
// predicate is deliberately broader than claim admission for legacy stale rows.
func LiveWorkOrderPredicate(workspace string, q LiveWorkOrderQuery, postgres bool) (string, []any) {
	args := []any{}
	bind := func(value any) string {
		args = append(args, value)
		if postgres {
			return fmt.Sprintf("$%d", len(args))
		}
		return "?"
	}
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
		where += " AND (created_at > " + bind(q.After.CreatedAt) + " OR (created_at = " + bind(q.After.CreatedAt) + " AND id > " + bind(q.After.ID) + "))"
	}
	return where, args
}
