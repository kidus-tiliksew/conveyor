package store

import (
	"context"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// WorkOrderUsage is the usage a session reports on its order. The totals
// replace the stored ones. A nil or empty optional field was not reported and
// changes nothing (req-usage-telemetry AC-2.1, AC-2.4).
type WorkOrderUsage struct {
	TokensIn         int64
	TokensOut        int64
	CacheReadTokens  *int64
	CacheWriteTokens *int64
	CostUSD          *float64
	ResolvedModel    string
	RateLimit        *core.RateLimitStatus
	ObservedAt       time.Time
}

// WorkOrderReport is one progress or usage report. It names only the fields
// that the session reported, never a whole record, so ReportWorkOrderCommand
// can apply it to the rows as they are under the lock. A report that was
// admitted on an earlier read therefore never puts back an older lease, cost,
// count, or model (req-usage-telemetry REQ-1, AC-2.4; DEC-98).
type WorkOrderReport struct {
	WorkOrderID string
	Progress    *string
	Usage       *WorkOrderUsage
	// Event is the report's own audit event. The store sets its task and job
	// from the order, and commits it with the rows (component-persistence
	// invariant 5).
	Event core.Event
}

// Refusal judges the report against the order read under the lock. A state
// that the order update refuses with its own error passes here. Completion
// leaves only usage reportable (req-usage-telemetry AC-2.4;
// component-mcp-protocol invariant 8).
func (r WorkOrderReport) Refusal(ctx context.Context, current core.WorkOrder) error {
	switch current.State {
	case core.WorkOrderTimedOut, core.WorkOrderStale, core.WorkOrderCancelled:
		return nil
	}
	if binding, bound := ClaimBindingFromContext(ctx); bound {
		if err := ClaimBindingRefusal(ctx, binding, current); err != nil {
			return err
		}
	}
	if current.State == core.WorkOrderQueued || (current.State == core.WorkOrderCompleted && r.Progress != nil) {
		return Refusef("work order %s is not claimed", current.ID)
	}
	return nil
}

// ApplyOrder returns current with the reported fields set.
func (r WorkOrderReport) ApplyOrder(current core.WorkOrder) core.WorkOrder {
	if r.Progress != nil {
		current.Progress = *r.Progress
	}
	u := r.Usage
	if u == nil {
		return current
	}
	current.TokensIn, current.TokensOut = u.TokensIn, u.TokensOut
	if u.CacheReadTokens != nil {
		current.CacheReadTokens = *u.CacheReadTokens
	}
	if u.CacheWriteTokens != nil {
		current.CacheWriteTokens = *u.CacheWriteTokens
	}
	if u.CostUSD != nil {
		current.CostUSD, current.CostReported = *u.CostUSD, true
	}
	if u.ResolvedModel != "" {
		current.ResolvedModel = u.ResolvedModel
	}
	if u.RateLimit != nil {
		status := *u.RateLimit
		current.RateLimit, current.RateLimitObservedAt = &status, u.ObservedAt
	}
	// Persist availability separately so an explicit zero remains
	// distinguishable from a session that never reported usage.
	current.UsageReported, current.SelfReported = true, true
	return current
}

// ApplyJob returns the order's job with the reported usage set.
func (r WorkOrderReport) ApplyJob(current core.Job) core.Job {
	u := r.Usage
	if u == nil {
		return current
	}
	current.TokensIn, current.TokensOut = u.TokensIn, u.TokensOut
	if u.CacheReadTokens != nil {
		current.CacheReadTokens = *u.CacheReadTokens
	}
	if u.CacheWriteTokens != nil {
		current.CacheWriteTokens = *u.CacheWriteTokens
	}
	if u.CostUSD != nil {
		cost := *u.CostUSD
		current.CostUSD = &cost
	}
	return current
}

// OrderEvent is the report's event on order.
func (r WorkOrderReport) OrderEvent(order core.WorkOrder) core.Event {
	event := r.Event
	event.TaskID, event.JobID = order.TaskID, order.JobID
	return event
}

// KeepReportedFields returns next with the progress and usage of current when
// command is a lifecycle command. Such a command carries the order as its
// caller read it, and a report can commit after that read. current must be the
// row read under its lock; SingleStore's update also names no reported column
// (req-usage-telemetry REQ-1, AC-2.4).
func KeepReportedFields(command core.WorkOrderCommand, next, current core.WorkOrder) core.WorkOrder {
	if command == taskops.WorkOrderMetadataCommand {
		return next
	}
	next.Progress = current.Progress
	next.TokensIn, next.TokensOut = current.TokensIn, current.TokensOut
	next.CacheReadTokens, next.CacheWriteTokens = current.CacheReadTokens, current.CacheWriteTokens
	next.CostUSD, next.CostReported, next.ResolvedModel = current.CostUSD, current.CostReported, current.ResolvedModel
	next.UsageReported, next.SelfReported = current.UsageReported, current.SelfReported
	next.RateLimit, next.RateLimitObservedAt = current.RateLimit, current.RateLimitObservedAt
	return next
}

// ReportWorkOrderCommand applies report to the stored order and job. It waits
// for the task's side-effect lock, as both SQL stores' task-operation lock
// makes it wait, so a report never lands between the reads and the writes of a
// plan or implementation submission, which run under that lock
// (component-persistence invariants 3 and 6).
func (m *memory) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report WorkOrderReport) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	return m.claimUnderTaskLock(ctx, report.WorkOrderID, func(locked context.Context) (core.WorkOrder, error) {
		return m.reportWorkOrder(locked, lease, report)
	})
}

func (m *memory) reportWorkOrder(ctx context.Context, lease taskops.TaskLease, report WorkOrderReport) (core.WorkOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	current, ok := m.workOrders[report.WorkOrderID]
	if !ok {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", report.WorkOrderID, ErrNotFound)
	}
	if err := report.Refusal(ctx, current); err != nil {
		return core.WorkOrder{}, err
	}
	// The job is checked before the first write, because a volatile write
	// does not roll back.
	job, index, found := m.findJobLocked(current.JobID)
	if !found || job.TaskID != current.TaskID {
		return core.WorkOrder{}, fmt.Errorf("job %s: %w", current.JobID, ErrNotFound)
	}
	if err := m.updateWorkOrderCommandLocked(ctx, lease, report.ApplyOrder(current)); err != nil {
		return core.WorkOrder{}, err
	}
	updated := m.workOrders[report.WorkOrderID]
	if report.Usage != nil {
		job = report.ApplyJob(job)
		m.jobs[job.TaskID][index] = job
		m.appendEventLocked(ctx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job)})
	}
	m.appendEventLocked(ctx, report.OrderEvent(updated))
	return updated, nil
}
