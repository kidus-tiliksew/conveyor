package store

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// planActAtomicStep names a point inside a plan act at which a test can make
// the act fail.
type planActAtomicStep string

const (
	// planActAtomicOrderCancelled follows the cancellation of one order.
	planActAtomicOrderCancelled planActAtomicStep = "order_cancelled"
	// planActAtomicPlanMoved follows the plan-state move of the lifecycle
	// command and comes before the plan's risk order.
	planActAtomicPlanMoved planActAtomicStep = "plan_moved"
)

// planActAtomicHook is a test's callback. staged is the copy that the act
// writes to, and orderID is the order just cancelled, if any.
type planActAtomicHook func(staged *memory, step planActAtomicStep, orderID string) error

type planActAtomicHookKey struct{}

// planActAtomicStepLocked runs the callback that a test put in the context. No
// production code sets one, so a real act never fails here.
func (m *memory) planActAtomicStepLocked(ctx context.Context, step planActAtomicStep, orderID string) error {
	hook, ok := ctx.Value(planActAtomicHookKey{}).(planActAtomicHook)
	if !ok {
		return nil
	}
	return hook(m, step, orderID)
}

// stagePlanActLocked returns a copy of every collection that a plan act
// writes, so an act that fails part way leaves the store as it was. The
// returned context hides the caller's occurrence collector, so the caller
// never sees an event of an act that failed. The caller holds the store mutex
// and installs a successful copy with publishPlanActLocked.
func (m *memory) stagePlanActLocked(ctx context.Context) (*memory, context.Context) {
	staged := m.stageTaskCreationLocked()
	// The replay record belongs to the act, and creating a task writes none.
	staged.setupChanges = maps.Clone(m.setupChanges)
	return staged, context.WithValue(ctx, occurrenceCollectorKey{}, (*OccurrenceCollector)(nil))
}

// publishPlanActLocked installs the collections that a plan act writes and no
// other, because the copy leaves the rest of the store empty. Only then does
// it report the new events to ctx's collector and publish their notices. The
// caller holds the store mutex.
func (m *memory) publishPlanActLocked(ctx context.Context, staged *memory) {
	var appended []core.Event
	for taskID, events := range staged.events {
		appended = append(appended, events[len(m.events[taskID]):]...)
	}
	slices.SortFunc(appended, func(a, b core.Event) int { return cmp.Compare(a.ID, b.ID) })
	m.tasks, m.specs, m.workOrders, m.jobs, m.riskOrders = staged.tasks, staged.specs, staged.workOrders, staged.jobs, staged.riskOrders
	m.events, m.nextEventID, m.lineage, m.taskActivity = staged.events, staged.nextEventID, staged.lineage, staged.taskActivity
	m.setupChanges = staged.setupChanges
	m.staleContext = staged.staleContext
	// An attached ready plan records its approval intervention.
	m.interventions, m.nextReviewID = staged.interventions, staged.nextReviewID
	for _, event := range appended {
		NoteCommittedTaskEvent(ctx, event)
	}
	m.publishStaged(staged)
}
