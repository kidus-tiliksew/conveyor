package companions

import (
	"context"
	"strconv"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Emission points of the command plane (internal/taskops). The plane passes
// one to the installed Companion watch at the commit points the approved
// plan lists, and at no other command.
const (
	// PointGate is Plane.Perform, Plane.Cancel, and
	// Plane.MergeAtGateWithApproval: a committed move that closes an open
	// gate records gate.resolved.
	PointGate = "gate"
	// PointClock is Plane.TickOrderClock: an order that the committed clock
	// write made claimable records work_order.claimable.
	PointClock = "clock"
)

// Sources of an explicit claimable emission.
const (
	// SourceCreated names a newly created stage or review-seat order.
	SourceCreated = "created"
)

// Hooks records work_order.claimable and gate.resolved after their writes
// commit (req-companion-connections AC-4.1; component-companions invariants
// 7 and 8). Each event ID holds its source occurrence, so a nested or
// repeated callback records nothing twice, and a failed or rolled-back write
// records nothing. A nil Hooks does nothing.
type Hooks struct {
	Emitter *Emitter
	Store   store.Store
	Now     func() time.Time
}

func (h *Hooks) enabled() bool { return h != nil && h.Emitter != nil && h.Store != nil }

func (h *Hooks) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// Claimable reports whether an order is claimable now under the queue and
// dependency rules the stored order records: queued, past any retry
// backoff, not suppressed, and not blocked by an unmerged dependency.
func Claimable(order core.WorkOrder, now time.Time) bool {
	return order.State == core.WorkOrderQueued && order.ClaimableAt(now) && order.QueueBlockedAt.IsZero()
}

// ClaimableEventID is the event ID of one claimable occurrence of an order.
func ClaimableEventID(orderID, source string) string {
	return store.CompanionEventWorkOrderClaimable + ":" + orderID + ":" + source
}

// GateResolvedEventID is the event ID of the gate occurrence that the
// committed lifecycle event closed.
func GateResolvedEventID(taskID string, sourceEventID int64) string {
	return store.CompanionEventGateResolved + ":" + taskID + ":" + strconv.FormatInt(sourceEventID, 10)
}

// OrdersCommitted is the explicit post-commit callback of
// Dispatcher.createWorkOrder, Dispatcher.createReviewRound, and
// Service.ReleaseClaim. It reads each named order after the write and
// records work_order.claimable for each one that is claimable. source names
// the occurrence: SourceCreated, or the attempt ID a release ended.
func (h *Hooks) OrdersCommitted(ctx context.Context, taskID string, orderIDs []string, source string) {
	if !h.enabled() || source == "" {
		return
	}
	ctx, cancel := AdvisoryContext(ctx)
	defer cancel()
	task, err := h.Store.GetTask(ctx, taskID)
	if err != nil {
		h.Emitter.logf("companion claimable not recorded: task=%s error_class=%s", taskID, errorClass(err))
		return
	}
	now := h.now()
	for _, id := range orderIDs {
		order, err := h.Store.GetWorkOrder(ctx, id)
		if err != nil {
			h.Emitter.logf("companion claimable not recorded: workspace=%s work_order=%s error_class=%s", task.Workspace, id, errorClass(err))
			continue
		}
		if !Claimable(order, now) {
			continue
		}
		h.emitClaimable(ctx, task.Workspace, order, source)
	}
}

func (h *Hooks) emitClaimable(ctx context.Context, workspaceID string, order core.WorkOrder, source string) {
	h.Emitter.Emit(ctx, workspaceID, store.CompanionEventInput{
		EventID:   ClaimableEventID(order.ID, source),
		EventType: store.CompanionEventWorkOrderClaimable,
		Payload:   store.CompanionEventPayload{TaskID: order.TaskID, WorkOrderID: order.ID, Stage: string(order.Stage), ActorType: string(core.ActorSystem)},
	})
}

// Watch is the command-plane seam (taskops.InstallCompanionWatch). Before the
// write it reads what the point compares: the task's state for PointGate,
// the task's claimable orders for PointClock. After a successful write it
// records gate.resolved when the task left awaiting_human, and
// work_order.claimable for each order that became claimable and whose job
// the write committed an event for. Each event's ID names the committed
// source event, read from the write's own collector.
func (h *Hooks) Watch(ctx context.Context, point, taskID string) (context.Context, func(error)) {
	noop := func(error) {}
	if !h.enabled() || taskID == "" || (point != PointGate && point != PointClock) {
		return ctx, noop
	}
	beforeCtx, cancelBefore := AdvisoryContext(ctx)
	defer cancelBefore()
	before, err := h.Store.GetTask(beforeCtx, taskID)
	if err != nil {
		return ctx, noop
	}
	claimableBefore := map[string]bool{}
	if point == PointClock {
		// The stored states, not the clock projection: a lapsed lease that
		// a read already projects as queued becomes claimable only when the
		// clock write persists it.
		orders, err := h.Store.ListTaskWorkOrdersStored(beforeCtx, taskID)
		if err != nil {
			return ctx, noop
		}
		now := h.now()
		for _, order := range orders {
			claimableBefore[order.ID] = Claimable(order, now)
		}
	} else if before.State != core.TaskAwaiting {
		// No gate is open, so this write closes none.
		return ctx, noop
	}
	watched, collector := store.WithOccurrenceCollector(ctx)
	return watched, func(writeErr error) {
		if writeErr != nil {
			return
		}
		read, cancel := AdvisoryContext(ctx)
		defer cancel()
		var committed []store.CommittedTaskEvent
		for _, event := range collector.Events() {
			if event.TaskID == taskID {
				committed = append(committed, event)
			}
		}
		if len(committed) == 0 {
			return
		}
		switch point {
		case PointGate:
			h.afterGate(read, before, committed)
		case PointClock:
			h.afterClock(read, before, committed, claimableBefore)
		}
	}
}

func (h *Hooks) afterGate(ctx context.Context, before core.Task, committed []store.CommittedTaskEvent) {
	after, err := h.Store.GetTask(ctx, before.ID)
	if err != nil {
		h.Emitter.logf("companion gate event not recorded: workspace=%s task=%s error_class=%s", before.Workspace, before.ID, errorClass(err))
		return
	}
	if after.State == core.TaskAwaiting && after.NextStage == before.NextStage {
		return
	}
	source := committed[len(committed)-1]
	payload := store.CompanionEventPayload{TaskID: before.ID, ActorType: string(source.Role)}
	if core.ValidWorkOrderStage(before.NextStage) {
		payload.Stage = string(before.NextStage)
	}
	h.Emitter.Emit(ctx, before.Workspace, store.CompanionEventInput{EventID: GateResolvedEventID(before.ID, source.ID), EventType: store.CompanionEventGateResolved, Payload: payload})
}

func (h *Hooks) afterClock(ctx context.Context, task core.Task, committed []store.CommittedTaskEvent, claimableBefore map[string]bool) {
	orders, err := h.Store.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		h.Emitter.logf("companion claimable not recorded: workspace=%s task=%s error_class=%s", task.Workspace, task.ID, errorClass(err))
		return
	}
	now := h.now()
	for _, order := range orders {
		if claimableBefore[order.ID] || !Claimable(order, now) {
			continue
		}
		var source int64
		for _, event := range committed {
			if event.JobID == order.JobID && event.ID > source {
				source = event.ID
			}
		}
		if source == 0 {
			continue
		}
		h.emitClaimable(ctx, task.Workspace, order, strconv.FormatInt(source, 10))
	}
}
