package storetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ListPageFunc is workorder.Service.ListPage over st: the page items and the
// total. storetest cannot import workorder: workorder tests import storetest.
type ListPageFunc func(st store.Store) func(ctx context.Context, q store.LiveWorkOrderQuery, project func(context.Context, []core.WorkOrder) []core.WorkOrder) ([]core.WorkOrder, int, error)

// queueWindow is the seeded distance from queue entry to queue deadline. It
// differs from the 24 hour default, so a reset window shows.
const queueWindow = 3 * time.Hour

// queueBatch is the number of candidates workorder.Service.ListPage reads in
// one store call.
const queueBatch = 100

// queueCase is one row's fixture: a workspace of its own and a label for each
// order it seeded, so an expected queue reads as "B C A".
type queueCase struct {
	Fixture
	labels map[string]string
	base   time.Time
}

type queuePlace int

const (
	queueOwnWorkspace queuePlace = iota
	queueFixtureWorkspace
	queueFreshFixture
)

// runQueueReentry proves on every backend that the live queue reads sort by
// queue entry, then ID (DEC-247), that only a requeue after a claim moves an
// order back, and that a preempted, rerouted, unblocked, or never-claimed
// order keeps its place (DEC-207; component-task-lifecycle rule 5;
// component-work-orders steps 2, 8, and 9).
func runQueueReentry(t *testing.T, factory Factory) {
	shared := factory.fresh(t, nil)
	for i, row := range []struct {
		name string
		// place is where the row's orders live. A hook that seeds stored rows
		// writes only to a fixture's own workspace, so the first such row uses
		// the shared fixture's workspace and the second a fresh fixture. Every
		// other row gets a workspace of its own on the shared backend.
		place queuePlace
		run   func(*testing.T, *queueCase)
	}{
		{"Live", queueOwnWorkspace, queueLive},
		{"Release", queueOwnWorkspace, queueRelease},
		{"Projected", queueOwnWorkspace, queueProjected},
		{"Persisted", queueOwnWorkspace, queuePersisted},
		{"Answered", queueOwnWorkspace, queueAnswered},
		{"Stale", queueFixtureWorkspace, queueStale},
		{"Redispatch", queueFreshFixture, queueRedispatch},
		{"Reroute", queueOwnWorkspace, queueReroute},
		{"Merge", queueOwnWorkspace, queueMerge},
		{"Preempt", queueOwnWorkspace, queuePreempt},
		{"Recovered/TimedOut", queueOwnWorkspace, queueRecoveredTimeout},
		{"Recovered/SpentRetries", queueOwnWorkspace, queueRecoveredRetries},
		{"Pages", queueOwnWorkspace, queuePages},
		{"Candidates", queueOwnWorkspace, queueCandidates},
		{"Ties", queueOwnWorkspace, queueTies},
		{"Batches", queueOwnWorkspace, func(t *testing.T, q *queueCase) { queueBatches(t, q, factory.ListPage) }},
		{"History", queueOwnWorkspace, queueHistory},
	} {
		t.Run(row.name, func(t *testing.T) {
			x := shared
			switch row.place {
			case queueFreshFixture:
				x = factory.fresh(t, nil)
			case queueOwnWorkspace:
				cfg := *shared.Config
				cfg.Workspace = fmt.Sprintf("%s-queue-%d", shared.Workspace, i)
				x.Workspace, x.Config = cfg.Workspace, &cfg
				x.Context = store.WithWorkspace(shared.Context, cfg.Workspace)
				_, err := x.Backend.BootstrapWorkspaceConfig(x.Context, &config.Config{Workspace: cfg.Workspace, Repos: cfg.Repos, Routing: cfg.Routing})
				requireOK(t, err)
			}
			row.run(t, &queueCase{Fixture: x, labels: map[string]string{}, base: time.Now().UTC().Truncate(time.Second).Add(-time.Hour)})
		})
	}
}

// seedQueuedOrder stores one queued order of a new task with explicit creation
// and queue entry times.
func seedQueuedOrder(t *testing.T, x Fixture, stage core.Stage, created, entered time.Time) core.WorkOrder {
	t.Helper()
	return seedQueuedTaskOrder(t, x, newAggregateTask(t, x, stage), created, entered)
}

func seedQueuedTaskOrder(t *testing.T, x Fixture, task core.Task, created, entered time.Time) core.WorkOrder {
	t.Helper()
	id := task.ID + "-" + string(task.NextStage) + "-1"
	order := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: task.NextStage, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA,
		CreatedAt: created, QueueEnteredAt: entered, QueueDeadline: entered.Add(queueWindow)}
	stored, err := CreateStageWorkOrder(x.Context, x.Backend, core.Job{ID: id, TaskID: task.ID, Stage: task.NextStage, State: core.JobPending}, order)
	requireOK(t, err)
	if !stored {
		t.Fatalf("order %s was not created", id)
	}
	return order
}

// add seeds one labeled order.
func (q *queueCase) add(t *testing.T, label string, created, entered time.Time, stages ...core.Stage) core.WorkOrder {
	t.Helper()
	stage := core.StageImplement
	if len(stages) > 0 {
		stage = stages[0]
	}
	order := seedQueuedOrder(t, q.Fixture, stage, created, entered)
	q.labels[order.ID] = label
	return order
}

// line seeds the labeled orders one minute apart. Each enters the queue ten
// seconds after its creation, so an entry copied from created_at shows.
func (q *queueCase) line(t *testing.T, labels string, stages ...core.Stage) []core.WorkOrder {
	t.Helper()
	var orders []core.WorkOrder
	for i, label := range strings.Fields(labels) {
		created := q.base.Add(time.Duration(i) * time.Minute)
		orders = append(orders, q.add(t, label, created, created.Add(10*time.Second), stages...))
	}
	return orders
}

func (q *queueCase) names(orders []core.WorkOrder) string {
	names := make([]string, 0, len(orders))
	for _, order := range orders {
		name := q.labels[order.ID]
		if name == "" {
			name = order.ID
		}
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

// requireQueue requires the whole live queue, from the list and the page read.
func (q *queueCase) requireQueue(t *testing.T, step, want string) {
	t.Helper()
	live, err := q.Backend.ListLiveWorkOrders(q.Context)
	requireOK(t, err)
	if got := q.names(live); got != want {
		t.Fatalf("%s: live queue = %q, want %q", step, got, want)
	}
	q.requirePage(t, step, time.Now().UTC(), "", want)
}

// requirePage requires every order of one page read at now. The claimable
// state reads claim candidates, as workorder.Service.ListPage does.
func (q *queueCase) requirePage(t *testing.T, step string, now time.Time, state, want string) []core.WorkOrder {
	t.Helper()
	page, _, err := q.Backend.ListLiveWorkOrderPage(q.Context, store.LiveWorkOrderQuery{State: state, Candidates: state == "claimable", Now: now, Limit: 1000})
	requireOK(t, err)
	if got := q.names(page); got != want {
		t.Fatalf("%s: page state %q = %q, want %q", step, state, got, want)
	}
	return page
}

// requireEntry requires the stored queue entry and deadline, and the same pair
// from the projected read.
func (q *queueCase) requireEntry(t *testing.T, step string, order core.WorkOrder, entered, deadline time.Time) core.WorkOrder {
	t.Helper()
	stored := storedOrder(t, q.Fixture, order)
	if !stored.QueueEnteredAt.Equal(entered) || !stored.QueueDeadline.Equal(deadline) {
		t.Fatalf("%s: stored queue entry of %s = %s until %s, want %s until %s", step, q.labels[order.ID], stored.QueueEnteredAt, stored.QueueDeadline, entered, deadline)
	}
	projected, err := q.Backend.GetWorkOrder(q.Context, order.ID)
	requireOK(t, err)
	if !projected.QueueEnteredAt.Equal(entered) || !projected.QueueDeadline.Equal(deadline) {
		t.Fatalf("%s: projected queue entry of %s = %s until %s, want the stored %s until %s", step, q.labels[order.ID], projected.QueueEnteredAt, projected.QueueDeadline, entered, deadline)
	}
	return stored
}

func (q *queueCase) requireKept(t *testing.T, step string, order core.WorkOrder) core.WorkOrder {
	t.Helper()
	return q.requireEntry(t, step, order, order.QueueEnteredAt, order.QueueDeadline)
}

func (q *queueCase) requireEvent(t *testing.T, step string, order core.WorkOrder, kind string, want int) {
	t.Helper()
	events, err := q.Backend.ListEvents(q.Context, order.TaskID)
	requireOK(t, err)
	got := 0
	for _, event := range events {
		if event.Kind == kind && event.JobID == order.JobID {
			got++
		}
	}
	if got != want {
		t.Fatalf("%s: %s has %d %s events, want %d", step, q.labels[order.ID], got, kind, want)
	}
}

func (q *queueCase) claim(t *testing.T, order core.WorkOrder, claimant string, lease, execution time.Duration) core.WorkOrder {
	t.Helper()
	session := fmt.Sprintf("queue-%s-%d", order.ID, storedOrder(t, q.Fixture, order).AutomaticRetryCount)
	claimed, err := ClaimWorkOrder(q.Context, q.Backend, order.ID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: session, ClientToken: session, Lease: lease, ExecutionTimeout: execution})
	requireOK(t, err)
	if claimed.State != core.WorkOrderClaimed || claimed.AttemptID == "" {
		t.Fatalf("claim of %s = %+v, want an attempt", q.labels[order.ID], claimed)
	}
	return claimed
}

// recover drives the scheduling tick at at, which moves nothing, then the due
// tick. It returns the due time.
func (q *queueCase) recover(t *testing.T, order core.WorkOrder, at time.Time) time.Time {
	t.Helper()
	before := storedOrder(t, q.Fixture, order)
	tickTask(t, q.Fixture, order.TaskID, at)
	scheduled := storedOrder(t, q.Fixture, order)
	due := scheduled.NextAutomaticRecoveryAt
	if !due.After(at) || !scheduled.QueueEnteredAt.Equal(before.QueueEnteredAt) {
		t.Fatalf("scheduling tick of %s: due %s, entry %s, want a due time after %s and the entry %s", q.labels[order.ID], due, scheduled.QueueEnteredAt, at, before.QueueEnteredAt)
	}
	if acted := tickTask(t, q.Fixture, order.TaskID, due); acted != 1 {
		t.Fatalf("due tick of %s acted %d times, want 1", q.labels[order.ID], acted)
	}
	recovered := storedOrder(t, q.Fixture, order)
	if recovered.State != core.WorkOrderQueued || recovered.RetrySuppressed || recovered.LastAttemptOutcome != "" || recovered.AutomaticRecoveryCount != 1 {
		t.Fatalf("due tick stored %+v, want %s recovered once", recovered, q.labels[order.ID])
	}
	return due
}

// requireRecoveredEntry requires the stored entry of a recovered order to be
// the tick that recovered it.
func (q *queueCase) requireRecoveredEntry(t *testing.T, order core.WorkOrder, due time.Time) {
	t.Helper()
	if stored := storedOrder(t, q.Fixture, order); !stored.QueueEnteredAt.Equal(due) {
		t.Fatalf("recovered entry of %s = %s, want the due tick %s", q.labels[order.ID], stored.QueueEnteredAt, due)
	}
}

func queueLive(t *testing.T, q *queueCase) {
	entered := q.base.Add(10 * time.Minute)
	q.add(t, "A", q.base, entered.Add(2*time.Minute))
	q.add(t, "B", q.base.Add(time.Minute), entered)
	q.add(t, "C", q.base.Add(2*time.Minute), entered.Add(time.Minute))
	q.requireQueue(t, "entry order differs from creation order", "B C A")
}

func queueRelease(t *testing.T, q *queueCase) {
	a := q.line(t, "A B C")[0]
	q.requireQueue(t, "before the claim", "A B C")
	claimed := q.claim(t, a, "worker", time.Hour, time.Hour)
	q.requireQueue(t, "a live claim keeps its place", "A B C")
	before := time.Now().UTC().Truncate(time.Microsecond)
	_, err := ReleaseWorkerClaim(q.Context, q.Backend, a.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "fixture released", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	released := storedOrder(t, q.Fixture, a)
	if released.LastAttemptID != claimed.AttemptID || released.QueueEnteredAt.Before(before) {
		t.Fatalf("release stored attempt %q entry %s, want attempt %q and the release time", released.LastAttemptID, released.QueueEnteredAt, claimed.AttemptID)
	}
	due := q.recover(t, a, time.Now().UTC().Add(time.Minute).Truncate(time.Second))
	if !due.After(released.QueueEnteredAt) {
		t.Fatalf("due tick %s is not after the release %s", due, released.QueueEnteredAt)
	}
	q.requireRecoveredEntry(t, a, due)
	q.requireQueue(t, "after the recovery", "B C A")
}

func queueProjected(t *testing.T, q *queueCase) {
	line := q.line(t, "A B C D E")
	b, d, e := line[1], line[3], line[4]
	run := core.TaskRunClaimantID("queue-owner")
	// B's lease is over as soon as it is claimed. The claims of D and E end
	// one minute later, and only a page read at that instant sees them end.
	bLease := q.claim(t, b, run, time.Nanosecond, time.Hour).LeaseExpiresAt.Truncate(time.Microsecond)
	dLease := q.claim(t, d, "worker", time.Minute, time.Hour).LeaseExpiresAt.Truncate(time.Microsecond)
	eClaim := q.claim(t, e, run, time.Minute, time.Minute)
	eDeadline := eClaim.ExecutionDeadline
	if !eDeadline.Equal(eClaim.LeaseExpiresAt) {
		t.Fatalf("lease ends at %s and execution at %s, want one instant", eClaim.LeaseExpiresAt, eDeadline)
	}
	q.requirePage(t, "one microsecond before the lease ends", bLease.Add(-time.Microsecond), "", "A B C D E")
	page := q.requirePage(t, "at the lease expiry", bLease, "", "A C D E B")
	expired := page[4]
	if expired.State != core.WorkOrderQueued || !expired.Claimable || !expired.QueueEnteredAt.Equal(bLease) || !expired.QueueDeadline.Equal(bLease.Add(queueWindow)) {
		t.Fatalf("expired run claim = %+v, want it claimable with the entry %s", expired, bLease)
	}
	q.requireQueue(t, "before any recovery runs", "A C D E B")
	q.requirePage(t, "claim candidates at the lease expiry", bLease, "claimable", "A C B")
	if stored := storedOrder(t, q.Fixture, b); stored.State != core.WorkOrderClaimed || !stored.QueueEnteredAt.Equal(b.QueueEnteredAt) {
		t.Fatalf("a read stored %s with entry %s, want the claimed row untouched", stored.State, stored.QueueEnteredAt)
	}

	// The execution timeout goes first, so E is timed out in its place. D's
	// claimant is not a task run, so D rejoins the queue and is not claimable.
	later := dLease
	if eDeadline.After(later) {
		later = eDeadline
	}
	page = q.requirePage(t, "after every claim ended", later, "", "A C E B D")
	if timedOut := page[2]; timedOut.State != core.WorkOrderTimedOut || !timedOut.QueueEnteredAt.Equal(e.QueueEnteredAt) {
		t.Fatalf("order with a passed execution deadline = %s entered %s, want timed out in place", timedOut.State, timedOut.QueueEnteredAt)
	}
	if worker := page[4]; worker.State != core.WorkOrderQueued || worker.Claimable || !worker.RetrySuppressed || !worker.QueueEnteredAt.Equal(dLease) {
		t.Fatalf("expired worker claim = %+v, want it queued, suppressed, and entered at %s", worker, dLease)
	}
	q.requirePage(t, "claim candidates after every claim ended", later, "claimable", "A C B")
}

func queuePersisted(t *testing.T, q *queueCase) {
	b := q.line(t, "A B C")[1]
	claimed := q.claim(t, b, core.TaskRunClaimantID("queue-owner"), time.Nanosecond, time.Hour)
	lease := claimed.LeaseExpiresAt.Truncate(time.Microsecond)
	projected, err := q.Backend.GetWorkOrder(q.Context, b.ID)
	requireOK(t, err)
	if !projected.QueueEnteredAt.Equal(lease) || !projected.QueueDeadline.Equal(lease.Add(queueWindow)) {
		t.Fatalf("projected entry = %s until %s, want the lease expiry %s", projected.QueueEnteredAt, projected.QueueDeadline, lease)
	}
	q.requireQueue(t, "before the expiry is stored", "A C B")
	if acted := tickTask(t, q.Fixture, b.TaskID, lease.Add(10*time.Second)); acted != 1 {
		t.Fatalf("expiry tick acted %d times, want 1", acted)
	}
	q.requireEvent(t, "expiry tick", b, "work_order.expired", 1)
	stored := q.requireEntry(t, "stored expiry", b, lease, lease.Add(queueWindow))
	if stored.State != core.WorkOrderQueued || stored.LastAttemptID != claimed.AttemptID || stored.LastAttemptOutcome != core.WorkOrderOutcomeExpired || stored.RetrySuppressed {
		t.Fatalf("expiry stored %+v, want attempt %s expired and claimable", stored, claimed.AttemptID)
	}
	q.requireQueue(t, "after the expiry is stored", "A C B")
}

func queueAnswered(t *testing.T, q *queueCase) {
	st, ctx := q.Backend, q.Context
	c := q.line(t, "A B C")[2]
	design, initial, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "queue-authority-" + core.NewTaskID(), Title: "Queue authority", Category: "Component design"}, core.SystemDesignVersion{Content: designContent("initial"), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, initial.Version)
	requireOK(t, err)
	claimed := q.claim(t, c, "worker", time.Hour, time.Hour)
	_, err = ReleaseWorkerClaim(ctx, st, c.ID, claimed.ClaimantID, core.WorkOrderRelease{
		SessionID: claimed.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Revise the cited design.", Class: core.WorkOrderCheckpointClassAuthorityConflict,
			Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: design.ID, CitedVersion: initial.Version}}},
	})
	requireOK(t, err)
	stopped := storedOrder(t, q.Fixture, c)
	// W starts to wait between the stop and the answer.
	q.add(t, "W", q.base, stopped.QueueEnteredAt.Add(time.Second))
	answer := stopped.QueueEnteredAt.Add(time.Minute)
	if acted := tickTask(t, q.Fixture, c.TaskID, answer.Add(-time.Second)); acted != 0 {
		t.Fatalf("a tick before the answer acted %d times", acted)
	}
	q.requireQueue(t, "while the stop waits for its answer", "A B C W")

	revision, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: designContent("revised"), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, revision.Version)
	requireOK(t, err)
	if acted := tickTask(t, q.Fixture, c.TaskID, answer); acted != 1 {
		t.Fatalf("the answer tick acted %d times, want 1", acted)
	}
	q.requireEvent(t, "answer tick", c, "work_order.recovered", 1)
	recovered := storedOrder(t, q.Fixture, c)
	if recovered.Checkpoint != nil || recovered.LastAttemptOutcome != "" || recovered.State != core.WorkOrderQueued {
		t.Fatalf("answer tick stored %+v, want the stop cleared", recovered)
	}
	q.requireQueue(t, "after the answer", "A B W C")
	if !recovered.QueueEnteredAt.Equal(answer) {
		t.Fatalf("answered entry = %s, want the answer tick %s", recovered.QueueEnteredAt, answer)
	}
}

func queueStale(t *testing.T, q *queueCase) {
	b := q.line(t, "A B C")[1]
	seedStoredStale(t, q.Fixture, b, false, time.Time{})
	if acted := tickTask(t, q.Fixture, b.TaskID, time.Now().UTC()); acted != 1 {
		t.Fatalf("normalizing tick acted %d times, want 1", acted)
	}
	q.requireEvent(t, "normalizing tick", b, "work_order.redispatched", 1)
	stored := q.requireKept(t, "normalized order", b)
	if stored.State != core.WorkOrderQueued || !stored.ClaimableAt(time.Now().UTC()) {
		t.Fatalf("normalized order = %+v, want it queued and claimable", stored)
	}
	if stored.AutomaticRecoveryCount != 0 || stored.RedispatchCount != 0 || !stored.AutomaticRecoveryWindowStartedAt.IsZero() || !stored.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("normalization took a recovery: count=%d redispatches=%d window=%s next=%s", stored.AutomaticRecoveryCount, stored.RedispatchCount, stored.AutomaticRecoveryWindowStartedAt, stored.NextAutomaticRecoveryAt)
	}
	q.requireQueue(t, "after normalization", "A B C")
}

func queueRedispatch(t *testing.T, q *queueCase) {
	b := q.line(t, "A B C")[1]
	refuse := func(step string, state core.WorkOrderState, audits int) {
		t.Helper()
		before := storedOrder(t, q.Fixture, b)
		if before.State != state {
			t.Fatalf("%s: stored state %s, want %s", step, before.State, state)
		}
		_, err := RedispatchWorkOrder(q.Context, q.Backend, b.ID, 7*time.Hour)
		if err == nil || core.RefusalCodeOf(err) != core.OrderNotStaleCode {
			t.Fatalf("%s: redispatch error = %v (code %q), want code %q", step, err, core.RefusalCodeOf(err), core.OrderNotStaleCode)
		}
		after := q.requireEntry(t, step, b, before.QueueEnteredAt, before.QueueDeadline)
		if after.State != state || after.RedispatchCount != before.RedispatchCount || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("%s: the refused redispatch changed the row from %+v to %+v", step, before, after)
		}
		q.requireEvent(t, step, b, "work_order.redispatched", audits)
		q.requireQueue(t, step, "A B C")
	}
	seedStoredStale(t, q.Fixture, b, false, time.Time{})
	refuse("before normalization", core.WorkOrderStale, 0)
	if acted := tickTask(t, q.Fixture, b.TaskID, time.Now().UTC()); acted != 1 {
		t.Fatalf("normalizing tick acted %d times, want 1", acted)
	}
	refuse("after normalization", core.WorkOrderQueued, 1)
}

func queueReroute(t *testing.T, q *queueCase) {
	b := q.line(t, "A B C", core.StageVerify)[1]
	result, err := ChangeTaskPolicyUnderSideEffectLock(q.Context, q.Backend, store.SetupChangeRequest{TaskID: b.TaskID, RequestID: core.NewTaskID(), Reason: "shorten verification",
		Policy: &store.TaskPolicyChange{StageTimeouts: map[string]string{"verify": "45m"}}})
	requireOK(t, err)
	if !slices.Equal(result.UpdatedWorkOrders, []string{b.ID}) || result.Task.NextStage != core.StageVerify {
		t.Fatalf("policy change updated %v at stage %s, want only %s at the same stage", result.UpdatedWorkOrders, result.Task.NextStage, b.ID)
	}
	stored := storedOrder(t, q.Fixture, b)
	if stored.ExecutionTimeoutText != "45m" || stored.RedispatchCount != 1 {
		t.Fatalf("rerouted order timeout=%q redispatches=%d, want 45m and 1", stored.ExecutionTimeoutText, stored.RedispatchCount)
	}
	q.requireQueue(t, "after the reroute", "A B C")
	q.requireKept(t, "rerouted order", b)
}

func queueMerge(t *testing.T, q *queueCase) {
	b := q.line(t, "A B C")[1]
	dependency := newAggregateTask(t, q.Fixture)
	_, err := q.Backend.AddTaskDependency(q.Context, store.DependencyAdditionRequest{TaskID: b.TaskID, DependsOnTaskID: dependency.ID, Reason: "queue dependency", RequestID: core.NewTaskID()})
	requireOK(t, err)
	blocked := storedOrder(t, q.Fixture, b)
	if blocked.QueueBlockedAt.IsZero() {
		t.Fatal("the dependency did not block the order")
	}
	_, err = taskops.New(q.Backend).Perform(q.Context, dependency.ID, taskops.Command{Kind: core.TaskMergeRecover})
	requireOK(t, err)
	stored := storedOrder(t, q.Fixture, b)
	if stored.State != core.WorkOrderQueued || !stored.QueueBlockedAt.IsZero() || !stored.QueueDeadline.After(b.QueueDeadline) {
		t.Fatalf("unblocked order = %+v, want it queued, unblocked, with its deadline moved by the blocked time", stored)
	}
	if !stored.QueueEnteredAt.Equal(b.QueueEnteredAt) {
		t.Fatalf("unblocked entry = %s, want the kept %s", stored.QueueEnteredAt, b.QueueEnteredAt)
	}
	q.requireQueue(t, "after the dependency merged", "A B C")
}

func queuePreempt(t *testing.T, q *queueCase) {
	a := q.line(t, "A B C")[0]
	claimed := q.claim(t, a, "worker", time.Hour, time.Hour)
	result, err := taskops.ExecuteWorkOrder(q.Context, q.Backend, a.TaskID, core.WorkOrderCmdPreempt, func(lease taskops.TaskLease) (store.WorkOrderPreemptResult, error) {
		return q.Backend.PreemptWorkOrderCommand(q.Context, lease, store.WorkOrderPreemptRequest{WorkOrderID: a.ID, RequestID: core.NewTaskID(), Reason: "queue preempt"})
	})
	requireOK(t, err)
	if result.RevokedAttemptID != claimed.AttemptID || result.WorkOrder.State != core.WorkOrderQueued || result.WorkOrder.LastAttemptOutcome != core.WorkOrderOutcomePreempted {
		t.Fatalf("preemption = %+v, want attempt %s revoked and the order queued", result, claimed.AttemptID)
	}
	q.requireEvent(t, "preemption", a, "work_order.preempted", 1)
	q.requireQueue(t, "after the preemption", "A B C")
	q.requireKept(t, "preempted order", a)
}

func queueRecoveredTimeout(t *testing.T, q *queueCase) {
	a := q.line(t, "A B C")[0]
	claimed := q.claim(t, a, "worker", time.Hour, time.Nanosecond)
	at := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	if acted := tickTask(t, q.Fixture, a.TaskID, at); acted != 1 {
		t.Fatalf("timeout tick acted %d times, want 1", acted)
	}
	q.requireEvent(t, "timeout tick", a, "work_order.timed_out", 1)
	if stored := q.requireKept(t, "timed-out order", a); stored.State != core.WorkOrderTimedOut || stored.LastAttemptID != claimed.AttemptID {
		t.Fatalf("timeout stored %+v, want attempt %s timed out", stored, claimed.AttemptID)
	}
	q.requireQueue(t, "a timed-out order waits for its recovery in place", "A B C")
	due := q.recover(t, a, at.Add(time.Second))
	q.requireEvent(t, "due tick", a, "work_order.recovered", 1)
	q.requireQueue(t, "after the recovery", "B C A")
	q.requireRecoveredEntry(t, a, due)
}

func queueRecoveredRetries(t *testing.T, q *queueCase) {
	a := q.line(t, "A B C")[0]
	for i, detail := range []string{"first failure", "second failure"} {
		claimed := q.claim(t, a, "worker", time.Hour, time.Hour)
		_, err := ReleaseWorkerClaim(q.Context, q.Backend, a.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "child failed", Outcome: core.WorkOrderOutcomeChildFailure,
			FailureDetail: detail, InitialRetryDelay: time.Nanosecond, MaximumRetryDelay: time.Nanosecond, AutomaticRetryLimit: 1})
		requireOK(t, err)
		if stored := storedOrder(t, q.Fixture, a); stored.LastAttemptID != claimed.AttemptID || stored.RetrySuppressed != (i == 1) {
			t.Fatalf("failure %d stored attempt %q suppressed=%v, want attempt %q and suppression after the second", i+1, stored.LastAttemptID, stored.RetrySuppressed, claimed.AttemptID)
		}
	}
	if stored := storedOrder(t, q.Fixture, a); stored.RetrySuppressionReason != core.AttemptRetriesExhaustedReason {
		t.Fatalf("suppression reason = %q, want %q", stored.RetrySuppressionReason, core.AttemptRetriesExhaustedReason)
	}
	due := q.recover(t, a, time.Now().UTC().Add(time.Minute).Truncate(time.Second))
	q.requireQueue(t, "after the recovery", "B C A")
	q.requireRecoveredEntry(t, a, due)
}

// divergent seeds five orders whose creation order A B C D E is the reverse of
// their queue order, except that B and C entered at the same time.
func (q *queueCase) divergent(t *testing.T) (want string) {
	t.Helper()
	entered := q.base.Add(10 * time.Minute)
	q.add(t, "A", q.base, entered.Add(4*time.Minute))
	b := q.add(t, "B", q.base.Add(1*time.Minute), entered.Add(2*time.Minute))
	c := q.add(t, "C", q.base.Add(2*time.Minute), entered.Add(2*time.Minute))
	q.add(t, "D", q.base.Add(3*time.Minute), entered.Add(1*time.Minute))
	q.add(t, "E", q.base.Add(4*time.Minute), entered)
	if b.ID < c.ID {
		return "E D B C A"
	}
	return "E D C B A"
}

func queuePages(t *testing.T, q *queueCase) {
	want := q.divergent(t)
	reads := NewWorkOrderReadRecorder(q.Backend)
	now := time.Now().UTC()
	var got []core.WorkOrder
	for offset := 0; ; offset++ {
		if offset > 5 {
			t.Fatalf("pages did not end: %q", q.names(got))
		}
		page, total, err := reads.ListLiveWorkOrderPage(q.Context, store.LiveWorkOrderQuery{State: "queued", Now: now, Limit: 1, Offset: offset})
		requireOK(t, err)
		if total != 5 || len(page) > 1 {
			t.Fatalf("page at offset %d has %d orders of %d, want at most 1 of 5", offset, len(page), total)
		}
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
	}
	if names := q.names(got); names != want {
		t.Fatalf("one-order pages = %q, want %q", names, want)
	}
}

func queueCandidates(t *testing.T, q *queueCase) {
	want := q.divergent(t)
	// X is the oldest order. Its expired run claim puts it at the back, and
	// only its projected entry says so. Y is a live claim, so no candidate.
	first := q.base.Add(-time.Hour)
	x, y := q.add(t, "X", first, first), q.add(t, "Y", first, first.Add(time.Second))
	run := core.TaskRunClaimantID("queue-owner")
	lease := q.claim(t, x, run, time.Nanosecond, time.Hour).LeaseExpiresAt
	q.claim(t, y, run, time.Hour, time.Hour)
	want += " X"
	got := q.requireCandidateWalk(t, want)
	if last := got[len(got)-1]; !last.QueueEnteredAt.Equal(lease.Truncate(time.Microsecond)) {
		t.Fatalf("last cursor = %s, want the lease expiry %s", last.QueueEnteredAt, lease)
	}
}

// requireCandidateWalk reads the claim candidates one order at a time until a
// page is empty. Each cursor is the entry and ID of the returned order,
// unchanged. The calls are bounded, so a cursor that repeats an order fails.
func (q *queueCase) requireCandidateWalk(t *testing.T, want string) []core.WorkOrder {
	t.Helper()
	reads := NewWorkOrderReadRecorder(q.Backend)
	now := time.Now().UTC().Truncate(time.Microsecond)
	var got []core.WorkOrder
	var after *store.WorkOrderKey
	for calls, limit := 0, len(strings.Fields(want)); ; calls++ {
		if calls > limit {
			t.Fatalf("one-candidate pages did not end: %q, want %q", q.names(got), want)
		}
		page, _, err := reads.ListLiveWorkOrderPage(q.Context, store.LiveWorkOrderQuery{State: "claimable", Candidates: true, Now: now, Limit: 1, After: after})
		requireOK(t, err)
		if len(page) == 0 {
			break
		}
		if len(page) != 1 || !page[0].Claimable {
			t.Fatalf("candidate page = %+v, want one claimable order", page)
		}
		got = append(got, page[0])
		after = &store.WorkOrderKey{QueueEnteredAt: page[0].QueueEnteredAt, ID: page[0].ID}
	}
	if names := q.names(got); names != want {
		t.Fatalf("one-candidate pages = %q, want %q", names, want)
	}
	return got
}

// queueTies stores entries that differ by less than the microsecond the
// databases keep, against ID order and against creation order.
func queueTies(t *testing.T, q *queueCase) {
	tasks := []core.Task{newAggregateTask(t, q.Fixture), newAggregateTask(t, q.Fixture), newAggregateTask(t, q.Fixture)}
	slices.SortFunc(tasks, func(a, b core.Task) int { return strings.Compare(a.ID, b.ID) })
	entered := q.base.Add(123456 * time.Microsecond)
	for i, label := range []string{"1", "2", "3"} {
		back := time.Duration(len(tasks) - i)
		order := seedQueuedTaskOrder(t, q.Fixture, tasks[i], q.base.Add(-back*time.Minute), entered.Add(back*100*time.Nanosecond))
		q.labels[order.ID] = label
	}
	q.add(t, "last", q.base.Add(-time.Hour), entered.Add(time.Microsecond))
	q.requireQueue(t, "equal microseconds", "1 2 3 last")
	// The memory store returns entries with their nanoseconds, so a cursor
	// from order 1 is later than the entries of 2 and 3 until it is cut.
	q.requireCandidateWalk(t, "1 2 3 last")
}

// queueBatchStore records each candidate query and checks the second one
// before it reaches the backend.
type queueBatchStore struct {
	*WorkOrderReadRecorder
	queries []store.LiveWorkOrderQuery
	second  store.WorkOrderKey
}

func (s *queueBatchStore) ListLiveWorkOrderPage(ctx context.Context, query store.LiveWorkOrderQuery) ([]core.WorkOrder, int, error) {
	s.queries = append(s.queries, query)
	switch n := len(s.queries); {
	case n == 1 && query.After != nil:
		return nil, 0, fmt.Errorf("first batch starts after %+v, want the queue head", *query.After)
	case n == 2 && (query.After == nil || !query.After.QueueEnteredAt.Equal(s.second.QueueEnteredAt) || query.After.ID != s.second.ID):
		return nil, 0, fmt.Errorf("second batch key = %+v, want the queue entry and ID of candidate %d %+v", query.After, queueBatch, s.second)
	case n > 3:
		return nil, 0, fmt.Errorf("batch %d after %+v, want three batches", n, query.After)
	}
	return s.WorkOrderReadRecorder.ListLiveWorkOrderPage(ctx, query)
}

// queueBatches reads more candidates than one service batch holds. The orders
// were created in the reverse of their queue order, and the candidates on both
// sides of the batch boundary entered the queue at the same time.
func queueBatches(t *testing.T, q *queueCase, listPage ListPageFunc) {
	if listPage == nil {
		t.Fatal("conformance factory must provide ListPage for the batch boundary case")
	}
	want := make([]core.WorkOrder, queueBatch+5)
	for i := range want {
		entered := q.base.Add(time.Duration(i) * time.Second)
		if i == queueBatch {
			entered = want[i-1].QueueEnteredAt
		}
		want[i] = seedQueuedOrder(t, q.Fixture, core.StageImplement, q.base.Add(-time.Duration(i)*time.Second), entered)
	}
	want = liveQueueOrder(want)
	last := want[queueBatch-1]
	if next := want[queueBatch]; !next.QueueEnteredAt.Equal(last.QueueEnteredAt) || last.CreatedAt.Equal(next.CreatedAt) {
		t.Fatalf("the batch boundary does not split a tie: %+v and %+v", last, next)
	}
	st := &queueBatchStore{WorkOrderReadRecorder: NewWorkOrderReadRecorder(q.Backend), second: store.WorkOrderKey{QueueEnteredAt: last.QueueEnteredAt, ID: last.ID}}
	// The caller's view hides the last candidate of the first batch. The next
	// batch must still start after it.
	items, total, err := listPage(st)(q.Context, store.LiveWorkOrderQuery{State: "claimable", Limit: 2 * queueBatch}, func(_ context.Context, orders []core.WorkOrder) []core.WorkOrder {
		return slices.DeleteFunc(orders, func(order core.WorkOrder) bool { return order.ID == last.ID })
	})
	requireOK(t, err)
	wantIDs := slices.DeleteFunc(orderIDs(want), func(id string) bool { return id == last.ID })
	if got := orderIDs(items); !slices.Equal(got, wantIDs) {
		t.Fatalf("claimable page = %v, want %v", got, wantIDs)
	}
	if total != len(wantIDs) || len(st.queries) != 3 {
		t.Fatalf("claimable total=%d in %d batches, want %d in 3", total, len(st.queries), len(wantIDs))
	}
	for i, query := range st.queries {
		if !query.Now.Equal(st.queries[0].Now) || !query.Candidates || query.Limit != queueBatch {
			t.Fatalf("batch %d query = %+v, want %d candidates at one clock reading", i+1, query, queueBatch)
		}
	}
}

func queueHistory(t *testing.T, q *queueCase) {
	entered := q.base.Add(10 * time.Minute)
	a := q.add(t, "A", q.base, entered.Add(2*time.Minute))
	b := q.add(t, "B", q.base.Add(time.Minute), entered)
	c := q.add(t, "C", q.base.Add(2*time.Minute), entered.Add(time.Minute))
	q.requireQueue(t, "live reads", "B C A")
	all, err := q.Backend.ListWorkOrders(q.Context)
	requireOK(t, err)
	// The memory read returns the orders of every workspace.
	all = ordersOfTasks(all, a.TaskID, b.TaskID, c.TaskID)
	if got := q.names(all); got != "A B C" {
		t.Fatalf("ListWorkOrders = %q, want creation order %q", got, "A B C")
	}
	batch, err := q.Backend.ListWorkOrdersForTasks(q.Context, []string{c.TaskID, a.TaskID, b.TaskID})
	requireOK(t, err)
	if got := q.names(batch); got != "A B C" {
		t.Fatalf("ListWorkOrdersForTasks = %q, want creation order %q", got, "A B C")
	}
}
