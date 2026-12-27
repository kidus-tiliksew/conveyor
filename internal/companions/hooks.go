package companions

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Emission points of the command plane (internal/taskops). The plane passes
// one to the installed Companion watch at the commit points the approved
// plan lists, and at no other command.
const (
	// PointGate is every command that can close a person's gate:
	// Plane.Perform, Plane.Cancel, Plane.MergeAtGateWithApproval,
	// Plane.RequestChanges, and ExecutePlanApproval. A committed move that
	// closes an open gate records gate.resolved.
	PointGate = "gate"
	// PointClock is Plane.TickOrderClock: an order that the committed clock
	// write made claimable records work_order.claimable.
	PointClock = "clock"
	// PointAssignment is Plane.SetAssignee: a committed assignment to a
	// connection records work_order.claimable once for each queued order
	// of the task that the connection may then claim (component-companions
	// invariant 10).
	PointAssignment = "assignment"
)

// AssignmentSetEvent is the event every backend commits with a changed
// assignment to a member or a connection.
const AssignmentSetEvent = "task.assignee.set"

// assignmentEventWindow bounds the newest-first read of a task's assignment
// events that finds the one this write committed.
const assignmentEventWindow = 20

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
	if !h.enabled() || taskID == "" || (point != PointGate && point != PointClock && point != PointAssignment) {
		return ctx, noop
	}
	if point == PointAssignment {
		// The assignment decides nothing from a pre-read: the committed set
		// event names the connection, and the task read after the commit
		// names what it may claim then.
		watched, collector := store.WithOccurrenceCollector(ctx)
		return watched, func(writeErr error) {
			if writeErr != nil {
				return
			}
			read, cancel := AdvisoryContext(ctx)
			defer cancel()
			for _, event := range collector.Events() {
				if event.TaskID == taskID && event.Kind == AssignmentSetEvent {
					h.afterAssignment(read, taskID, event)
				}
			}
		}
	}
	beforeCtx, cancelBefore := AdvisoryContext(ctx)
	defer cancelBefore()
	before, err := h.Store.GetTask(beforeCtx, taskID)
	if err != nil {
		if point == PointClock {
			return ctx, noop
		}
		// The gate decision needs no pre-read; the record then names no
		// stage, and afterGate reads the workspace after the write.
		before = core.Task{ID: taskID}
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
	}
	// The gate point decides nothing from this read: a gate can open
	// between it and the command's lock. The committed transition decides
	// (afterGate); this read only names the gate's stage when it saw the
	// gate open.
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

// TaskStateChangedEvent is the lifecycle event every backend commits with a
// task state move. Its payload names the state the command read under its
// own lock ("from") and the state it wrote ("to").
const TaskStateChangedEvent = "task.state_changed"

// gateTransitionWindow bounds the newest-first read of a task's state-change
// events that finds the ones this write committed.
const gateTransitionWindow = 50

type taskTransition struct {
	From core.TaskState `json:"from"`
	To   core.TaskState `json:"to"`
}

// afterGate records gate.resolved when this write committed a state change
// out of awaiting_human. The decision comes from the committed transition:
// its "from" state is the state the command read inside its own lock, so a
// gate that opened after the watch's pre-read and before the command's lock
// is still seen as closed by the command (component-companions invariant 7;
// approved plan, emission row for Plane.Cancel). The event ID names that
// committed lifecycle event, so a repeated callback records nothing twice.
func (h *Hooks) afterGate(ctx context.Context, before core.Task, committed []store.CommittedTaskEvent) {
	var changes []store.CommittedTaskEvent
	for _, event := range committed {
		if event.Kind == TaskStateChangedEvent {
			changes = append(changes, event)
		}
	}
	if len(changes) == 0 {
		// A write that moved no state closes no gate.
		return
	}
	transitions, err := h.committedTransitions(ctx, before.ID, changes)
	if err != nil {
		h.Emitter.logf("companion gate event not recorded: task=%s error_class=%s", before.ID, errorClass(err))
		return
	}
	for _, change := range changes {
		transition, ok := transitions[change.ID]
		// A move out of awaiting_human closes the gate. A move that stays in
		// it, such as the bounce limit's awaiting_human to awaiting_human,
		// leaves the gate open and records nothing (approved plan: "no event
		// for a move that leaves the gate open").
		if !ok || transition.From != core.TaskAwaiting || transition.To == core.TaskAwaiting {
			continue
		}
		workspace := before.Workspace
		if workspace == "" {
			task, err := h.Store.GetTask(ctx, before.ID)
			if err != nil {
				h.Emitter.logf("companion gate event not recorded: task=%s error_class=%s", before.ID, errorClass(err))
				return
			}
			workspace = task.Workspace
		}
		payload := store.CompanionEventPayload{TaskID: before.ID, ActorType: string(change.Role)}
		// The stage is named only when the pre-read saw this gate open;
		// otherwise it is left out rather than guessed.
		if before.State == core.TaskAwaiting && core.ValidWorkOrderStage(before.NextStage) {
			payload.Stage = string(before.NextStage)
		}
		h.Emitter.Emit(ctx, workspace, store.CompanionEventInput{EventID: GateResolvedEventID(before.ID, change.ID), EventType: store.CompanionEventGateResolved, Payload: payload})
		return
	}
}

// committedTransitions reads the payloads of the state-change events this
// write committed. It reads the task's newest state-change events and, when
// a later write pushed one of them out of that window, every event of the
// task. A read, scan, or decode error is returned and nothing is recorded.
func (h *Hooks) committedTransitions(ctx context.Context, taskID string, changes []store.CommittedTaskEvent) (map[int64]taskTransition, error) {
	want := make(map[int64]bool, len(changes))
	for _, change := range changes {
		want[change.ID] = true
	}
	window, err := h.Store.ReadTaskEventWindow(ctx, store.TaskEventWindowQuery{TaskID: taskID, Kind: TaskStateChangedEvent, Descending: true, Limit: gateTransitionWindow, MaxBytes: store.TaskEventWindowMaxBytes})
	if err != nil {
		return nil, err
	}
	events := window.Events
	found := 0
	for _, event := range events {
		if want[event.ID] {
			found++
		}
	}
	if found < len(want) {
		if events, err = h.Store.ListEvents(ctx, taskID); err != nil {
			return nil, err
		}
	}
	transitions := make(map[int64]taskTransition, len(want))
	for _, event := range events {
		if !want[event.ID] || event.Kind != TaskStateChangedEvent {
			continue
		}
		var transition taskTransition
		if err := json.Unmarshal(event.Payload, &transition); err != nil {
			return nil, err
		}
		transitions[event.ID] = transition
	}
	return transitions, nil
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

// afterAssignment records work_order.claimable for each queued order of the
// task that the assigned connection may claim after this write committed:
// the order is claimable under the queue and retry rules and admitted by the
// claim's recovery, plan-revision, dependency, and conflict refusals, its
// stage is in the connection's allowed_stages, and the
// connection is available. The committed set event must name a connection,
// and the task must still be assigned to it, so a member assignment, a clear,
// a rolled-back try, and a later reassignment record nothing here. Each
// event ID names the order and the assignment event, so a repeated callback
// records nothing twice and a later assignment is a new occurrence
// (component-companions invariants 7, 8, and 10). A read error is logged by
// class and records nothing; the assignment itself is never touched.
func (h *Hooks) afterAssignment(ctx context.Context, taskID string, committed store.CommittedTaskEvent) {
	companionID, err := h.committedAssignmentTarget(ctx, taskID, committed)
	if err != nil {
		h.Emitter.logf("companion claimable not recorded: task=%s error_class=%s", taskID, errorClass(err))
		return
	}
	if companionID == "" {
		return
	}
	task, err := h.Store.GetTask(ctx, taskID)
	if err != nil {
		h.Emitter.logf("companion claimable not recorded: task=%s error_class=%s", taskID, errorClass(err))
		return
	}
	assignee := task.Assignee
	if !assignee.IsCompanion() || assignee.CompanionID != companionID || assignee.CompanionUnavailable != "" {
		return
	}
	orders, err := h.Store.ListTaskWorkOrders(ctx, taskID)
	if err != nil {
		h.Emitter.logf("companion claimable not recorded: workspace=%s task=%s error_class=%s", task.Workspace, taskID, errorClass(err))
		return
	}
	// A pending plan-revision decision is read from the task's events, which
	// only a task at a gate needs.
	var events []core.Event
	if task.State == core.TaskAwaiting {
		if events, err = h.Store.ListEvents(ctx, taskID); err != nil {
			h.Emitter.logf("companion claimable not recorded: workspace=%s task=%s error_class=%s", task.Workspace, taskID, errorClass(err))
			return
		}
	}
	now := h.now()
	source := "assignment-" + strconv.FormatInt(committed.ID, 10)
	for _, order := range orders {
		if !Claimable(order, now) || !store.CompanionStageAllows(assignee.CompanionStages, order.Stage) ||
			!assignmentClaimAdmits(task, order, orders, events) {
			continue
		}
		h.emitClaimable(ctx, task.Workspace, order, source)
	}
}

// assignmentClaimAdmits applies to a queued order the refusals the claim
// itself applies from the task and its orders: a same-stage successor or a
// later stage that supersedes it, a pending plan-revision decision, an
// unmerged dependency of an implement or verify order, and a conflicting
// claimed order (component-work-orders, Claim admission). The task order
// read projects clocks only, so these come from the stored task, its
// orders, and its events, never from projected order fields.
func assignmentClaimAdmits(task core.Task, order core.WorkOrder, orders []core.WorkOrder, events []core.Event) bool {
	if store.WorkOrderRecoveryRefusal(task, order, orders) != nil || store.WorkOrderPlanRevisionRefusal(task, events, order.ID) != nil {
		return false
	}
	if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && len(task.BlockingTaskIDs) > 0 {
		return false
	}
	for _, other := range orders {
		if core.ConflictingExecutorClaims(order, other) {
			return false
		}
	}
	return true
}

// committedAssignmentTarget reads the payload of the set event this write
// committed and returns the connection it names, or "" for a member.
func (h *Hooks) committedAssignmentTarget(ctx context.Context, taskID string, committed store.CommittedTaskEvent) (string, error) {
	window, err := h.Store.ReadTaskEventWindow(ctx, store.TaskEventWindowQuery{TaskID: taskID, Kind: AssignmentSetEvent, Descending: true, Limit: assignmentEventWindow, MaxBytes: store.TaskEventWindowMaxBytes})
	if err != nil {
		return "", err
	}
	events := window.Events
	found := false
	for _, event := range events {
		found = found || event.ID == committed.ID
	}
	if !found {
		if events, err = h.Store.ListEvents(ctx, taskID); err != nil {
			return "", err
		}
	}
	for _, event := range events {
		if event.ID != committed.ID || event.Kind != AssignmentSetEvent {
			continue
		}
		var payload struct {
			CompanionID string `json:"assignee_companion_id"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return "", err
		}
		return payload.CompanionID, nil
	}
	// A rolled-back try appended an event no committed read holds.
	return "", nil
}
