package storetest

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runManualAssignmentPosition holds every backend to a person's own clear of a
// task assignment. The clear records that person as its actor, names no
// automatic cause, and moves no order in the live queue
// (req-task-lifecycle-and-queue REQ-1 and REQ-2; component-task-lifecycle
// rules 4 and 5; DEC-247). The Companion fixture supplies real memberships, so
// the person who assigns differs from the person who clears.
func runManualAssignmentPosition(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	c := newCascadeFixture(t, factory)
	st := c.Backend

	// The neighbour's two orders enter the queue on both sides of the target.
	// Creation order is the reverse of entry order, and each entry holds
	// microseconds, so a read that sorts by creation or rounds the entry shows.
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	created := func(i int) time.Time { return base.Add(-time.Duration(i+1) * time.Minute) }
	entered := func(i int) time.Time {
		return base.Add(time.Duration(i)*time.Minute + time.Duration(123457+i)*time.Microsecond)
	}
	neighbour := newAggregateTask(t, c.Fixture)
	besides := func(i int, stage core.Stage) core.WorkOrder {
		t.Helper()
		id := neighbour.ID + "-" + string(stage) + "-1"
		requireOK(t, st.CreateJob(c.Context, core.Job{ID: id, TaskID: neighbour.ID, Stage: stage, State: core.JobPending}))
		order := core.WorkOrder{ID: id, TaskID: neighbour.ID, JobID: id, Stage: stage, State: core.WorkOrderQueued, CreatedAt: created(i), QueueEnteredAt: entered(i), QueueDeadline: entered(i).Add(queueWindow)}
		requireOK(t, CreateWorkOrder(c.Context, st, order))
		return order
	}
	first := besides(0, core.StageSpec)
	target := seedQueuedOrder(t, c.Fixture, core.StageImplement, created(1), entered(1))
	last := besides(2, core.StageImplement)

	assignee := c.member(t, c.Workspace, "manual-assignee", core.WorkspaceRoleContributor)
	c.assign(t, target.TaskID, assignee, "")
	assigned := c.events(t, target.TaskID)
	set := assigned[len(assigned)-1]
	if set.Kind != "task.assignee.set" || set.ActorID != store.UserActorID(c.operator) || c.assigneeID(t, target.TaskID) != assignee {
		t.Fatalf("assignment recorded %s by %s with assignee %q, want task.assignee.set by %s with %s", set.Kind, set.ActorID, c.assigneeID(t, target.TaskID), store.UserActorID(c.operator), assignee)
	}

	before := e03TargetPlaces(t, c.Fixture)
	requireE03TargetPlaces(t, "before the clear", before, []e03TargetPlace{{first.ID, entered(0)}, {target.ID, entered(1)}, {last.ID, entered(2)}})

	_, err := c.plane.SetAssignee(c.actorCtx, target.TaskID, "", "")
	requireOK(t, err)
	if task := c.task(t, target.TaskID); task.Assignee != nil {
		t.Fatalf("the clear left the assignee %+v", task.Assignee)
	}
	clears := c.clearsOf(t, target.TaskID)
	if len(clears) != 1 || len(c.events(t, target.TaskID)) != len(assigned)+1 {
		t.Fatalf("the clear wrote %v, want exactly one %s", eventKinds(c.events(t, target.TaskID)[len(assigned):]), store.TaskAssigneeClearedEvent)
	}
	clear := clears[0]
	if clear.ActorID != store.UserActorID(c.actor) || clear.ActorRole != core.ActorUser {
		t.Fatalf("clear actor = %s/%s, want %s/%s", clear.ActorID, clear.ActorRole, store.UserActorID(c.actor), core.ActorUser)
	}
	requireOK(t, e03TargetClearPayload(clear.Payload))
	// The same check finds a cause, so its silence above is a result.
	for _, cause := range []any{"manual", nil} {
		var payload map[string]any
		requireOK(t, json.Unmarshal(clear.Payload, &payload))
		payload["cause"] = cause
		if err := e03TargetClearPayload(core.JSONPayload(payload)); !errors.Is(err, errE03TargetCause) {
			t.Fatalf("payload with cause %v: err=%v, want %v", cause, err, errE03TargetCause)
		}
	}
	requireE03TargetPlaces(t, "after the clear", e03TargetPlaces(t, c.Fixture), before)

	// A release after a claim does move the target, and the same reads show it.
	claimed, err := ClaimWorkOrder(c.Context, st, target.ID, c.memberClaim(c.operator))
	requireOK(t, err)
	_, err = ReleaseWorkerClaim(c.Context, st, target.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "fixture released", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	moved := e03TargetPlaces(t, c.Fixture)
	if len(moved) != 3 || moved[0].id != first.ID || moved[1].id != last.ID || moved[2].id != target.ID || !moved[2].entered.After(entered(2)) {
		t.Fatalf("queue after a release = %+v, want %s last with an entry after %s", moved, target.ID, entered(2))
	}
}

// e03TargetPlace is one order's place in the live queue: its ID and its
// unrounded queue entry.
type e03TargetPlace struct {
	id      string
	entered time.Time
}

// e03TargetPlaces reads the live queue in its returned order and requires the
// stored row of each order to hold the same queue entry.
func e03TargetPlaces(t *testing.T, x Fixture) []e03TargetPlace {
	t.Helper()
	live, err := x.Backend.ListLiveWorkOrders(x.Context)
	requireOK(t, err)
	places := make([]e03TargetPlace, 0, len(live))
	for _, order := range live {
		if stored := storedOrder(t, x, order); !stored.QueueEnteredAt.Equal(order.QueueEnteredAt) {
			t.Fatalf("live entry of %s = %s, stored %s", order.ID, order.QueueEnteredAt, stored.QueueEnteredAt)
		}
		places = append(places, e03TargetPlace{order.ID, order.QueueEnteredAt})
	}
	return places
}

func requireE03TargetPlaces(t *testing.T, step string, got, want []e03TargetPlace) {
	t.Helper()
	same := len(got) == len(want)
	for i := 0; same && i < len(got); i++ {
		same = got[i].id == want[i].id && got[i].entered.Equal(want[i].entered)
	}
	if !same {
		t.Fatalf("%s: live queue = %+v, want %+v", step, got, want)
	}
}

var errE03TargetCause = errors.New("the clear payload holds a cause")

// e03TargetClearPayload decodes a whole clear payload. A person's clear names
// an empty assignee and holds no cause key, not even a null one.
func e03TargetClearPayload(raw json.RawMessage) error {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	if _, ok := payload["cause"]; ok {
		return errE03TargetCause
	}
	if assignee, ok := payload["assignee_user_id"]; !ok || assignee != "" {
		return errors.New("the clear payload names no empty assignee_user_id: " + string(raw))
	}
	return nil
}
