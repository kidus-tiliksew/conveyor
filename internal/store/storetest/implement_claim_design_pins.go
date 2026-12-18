package storetest

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// claimPinDesignAdd is one task.context_design_added payload: exactly a design
// ID and an integer version.
type claimPinDesignAdd struct {
	ID      string
	Version int
}

// runImplementClaimDesignPins proves that an implement claim advances each
// attached design to its current confirmed version inside the claim, and that
// no other claim, renewal, refresh, or read moves a pin (DEC-185(2);
// feature-stops-clear-themselves change 2; component-work-orders).
func runImplementClaimDesignPins(t *testing.T, x Fixture) {
	t.Run("ClaimTakesConfirmedVersion", func(t *testing.T) { runImplementClaimTakesConfirmedVersion(t, x) })
	t.Run("OtherStagesKeepPins", func(t *testing.T) { runOtherStageClaimsKeepDesignPins(t, x) })
}

// claimPinDesign creates a design with a unique ID whose first version is
// confirmed. It governs a repository no fixture task uses, so it reaches a
// task only through attachment.
func claimPinDesign(t *testing.T, x Fixture, name string) string {
	t.Helper()
	id := "claim-pin-" + name + "-" + strings.ToLower(fixtureTaskID())
	document, version, err := x.Backend.CreateSystemDesign(x.Context, core.SystemDesign{ID: id, Title: "Claim pin " + name, Category: "Component design"},
		core.SystemDesignVersion{Content: claimPinDesignContent(name, 1), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = x.Backend.ConfirmSystemDesignVersion(x.Context, document.ID, version.Version, 0)
	requireOK(t, err)
	return id
}

func claimPinDesignContent(name string, version int) string {
	return fmt.Sprintf("# Claim pin %s v%d\n\n```conveyor:governs\n- repo: claim-pin-elsewhere\n  paths:\n    - claim-pin/%s/**\n```\n", name, version, name)
}

// claimPinPropose proposes the next version of a design and leaves it
// pending.
func claimPinPropose(t *testing.T, x Fixture, id string, version int) {
	t.Helper()
	proposed, err := x.Backend.ProposeSystemDesignVersion(x.Context, core.SystemDesignVersion{DocumentID: id, Content: claimPinDesignContent(id, version), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	if proposed.Version != version {
		t.Fatalf("proposal of %s = v%d, want v%d", id, proposed.Version, version)
	}
}

// claimPinConfirm confirms a proposed version over the expected current one.
func claimPinConfirm(t *testing.T, x Fixture, id string, version int) {
	t.Helper()
	design, _, err := x.Backend.ConfirmSystemDesignVersion(x.Context, id, version, version-1)
	requireOK(t, err)
	if design.CurrentVersion != version {
		t.Fatalf("confirmed %s current = v%d, want v%d", id, design.CurrentVersion, version)
	}
}

// claimPinEvents reads the task's whole event history.
func claimPinEvents(t *testing.T, x Fixture, taskID string) []core.Event {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	return events
}

// claimPinAdds decodes every task.context_design_added event of events and
// fails on a payload that holds anything but an ID and an integer version.
func claimPinAdds(t *testing.T, events []core.Event) []claimPinDesignAdd {
	t.Helper()
	adds := make([]claimPinDesignAdd, 0)
	for _, event := range events {
		if event.Kind != store.TaskContextDesignAdded {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(event.Payload, &fields); err != nil {
			t.Fatalf("design add payload %s: %v", event.Payload, err)
		}
		var add claimPinDesignAdd
		if len(fields) != 2 || json.Unmarshal(fields["id"], &add.ID) != nil || json.Unmarshal(fields["version"], &add.Version) != nil {
			t.Fatalf("design add payload = %s, want exactly {\"id\":<design>,\"version\":<integer>}", event.Payload)
		}
		adds = append(adds, add)
	}
	return adds
}

// claimPinDelta returns the events of after that baseline does not hold.
func claimPinDelta(baseline, after []core.Event) []core.Event {
	seen := make(map[int64]bool, len(baseline))
	for _, event := range baseline {
		seen[event.ID] = true
	}
	delta := make([]core.Event, 0)
	for _, event := range after {
		if !seen[event.ID] {
			delta = append(delta, event)
		}
	}
	return delta
}

// claimPinActive folds the task's active design attachments.
func claimPinActive(t *testing.T, x Fixture, taskID string) map[string]int {
	t.Helper()
	_, designs := store.ActiveTaskContextReferences(claimPinEvents(t, x, taskID))
	return designs
}

func requireClaimPinActive(t *testing.T, x Fixture, label, taskID string, want map[string]int) {
	t.Helper()
	if got := claimPinActive(t, x, taskID); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: active design pins = %v, want %v", label, got, want)
	}
}

func requireClaimPinAddCount(t *testing.T, x Fixture, label, taskID string, want int) {
	t.Helper()
	if got := len(claimPinAdds(t, claimPinEvents(t, x, taskID))); got != want {
		t.Fatalf("%s: design add events = %d, want %d", label, got, want)
	}
}

func runImplementClaimTakesConfirmedVersion(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	advancedA := claimPinDesign(t, x, "a-advanced")
	advancedB := claimPinDesign(t, x, "b-advanced")
	pendingOnly := claimPinDesign(t, x, "pending-only")
	detached := claimPinDesign(t, x, "detached")
	equal := claimPinDesign(t, x, "equal")
	ahead := claimPinDesign(t, x, "ahead")

	task := newAggregateTask(t, x)
	_, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{advancedA, advancedB, pendingOnly, detached, equal, ahead}}})
	requireOK(t, err)
	_, err = st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Remove: store.TaskContextInput{DesignIDs: []string{detached}}})
	requireOK(t, err)
	// A pin ahead of confirmed authority: v2 of this design exists only as a
	// proposal, and the task holds it.
	claimPinPropose(t, x, ahead, 2)
	requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": ahead, "version": 2})}))

	// The implement order enters the queue while every attachment is current.
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
		QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
	created, err := CreateStageWorkOrder(ctx, st, job, order)
	requireOK(t, err)
	if !created {
		t.Fatal("implement order was not created")
	}
	queued := map[string]int{advancedA: 1, advancedB: 1, pendingOnly: 1, equal: 1, ahead: 2}
	requireClaimPinActive(t, x, "after queue entry", task.ID, queued)

	// Between queue entry and claim: two designs gain a confirmed v2 and then
	// a pending v3, one design gains only a pending v2, and the detached
	// design gains a confirmed v2.
	for _, id := range []string{advancedA, advancedB} {
		claimPinPropose(t, x, id, 2)
		claimPinConfirm(t, x, id, 2)
		claimPinPropose(t, x, id, 3)
	}
	claimPinPropose(t, x, pendingOnly, 2)
	claimPinPropose(t, x, detached, 2)
	claimPinConfirm(t, x, detached, 2)

	baseline := claimPinEvents(t, x, task.ID)
	claim := core.WorkOrderClaim{ClaimantID: "run:claim-pins", SessionID: "claim-pins-" + task.ID, ClientToken: "claim-pins-token-" + task.ID, Lease: time.Hour, ExecutionTimeout: time.Hour}
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	if claimed.State != core.WorkOrderClaimed {
		t.Fatalf("claim state = %s", claimed.State)
	}
	after := claimPinEvents(t, x, task.ID)
	delta := claimPinDelta(baseline, after)
	adds := claimPinAdds(t, delta)
	sort.Slice(adds, func(i, j int) bool { return adds[i].ID < adds[j].ID })
	if want := []claimPinDesignAdd{{advancedA, 2}, {advancedB, 2}}; !reflect.DeepEqual(adds, want) {
		t.Fatalf("claim design adds = %+v, want %+v", adds, want)
	}
	claimedEvents := 0
	for _, event := range delta {
		if event.Kind == "work_order.claimed" {
			claimedEvents++
		}
	}
	if len(delta) != 3 || claimedEvents != 1 {
		kinds := make([]string, 0, len(delta))
		for _, event := range delta {
			kinds = append(kinds, event.Kind)
		}
		t.Fatalf("claim events = %v, want two design adds and one work_order.claimed", kinds)
	}
	advanced := map[string]int{advancedA: 2, advancedB: 2, pendingOnly: 1, equal: 1, ahead: 2}
	requireClaimPinActive(t, x, "after claim", task.ID, advanced)
	governance, err := store.GovernanceForTask(ctx, st, task.ID, task.Repo)
	requireOK(t, err)
	delivered := map[string]int{}
	for _, design := range governance.Designs {
		if strings.HasPrefix(design.ID, "claim-pin-") {
			delivered[design.ID] = design.Version
		}
	}
	if !reflect.DeepEqual(delivered, advanced) {
		t.Fatalf("governance after claim = %v, want %v", delivered, advanced)
	}
	addCount := len(claimPinAdds(t, after))

	// End the claim, requeue the order through recovery, and claim it again
	// with no confirmation in between: nothing moves.
	_, err = ReleaseWorkerClaim(ctx, st, order.ID, claim.ClaimantID, core.WorkOrderRelease{SessionID: claim.SessionID, Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	_, err = RecoverWorkOrder(ctx, st, order.ID, "claim-pins-recover-"+task.ID, time.Hour)
	requireOK(t, err)
	second := claim
	second.SessionID, second.ClientToken = "claim-pins-second-"+task.ID, "claim-pins-second-token-"+task.ID
	_, err = ClaimWorkOrder(ctx, st, order.ID, second)
	requireOK(t, err)
	requireClaimPinAddCount(t, x, "after release, recovery, and a second claim", task.ID, addCount)
	requireClaimPinActive(t, x, "after a second claim", task.ID, advanced)

	// A confirmation under a live claim moves no pin: a refused competing
	// claim, a renewal, an order-clock refresh, and reads leave it alone.
	claimPinConfirm(t, x, advancedA, 3)
	competing := claim
	competing.SessionID, competing.ClientToken = "claim-pins-competing-"+task.ID, "claim-pins-competing-token-"+task.ID
	if _, err = ClaimWorkOrder(ctx, st, order.ID, competing); err == nil {
		t.Fatal("a competing claim of a live implement claim was accepted")
	}
	_, err = RenewWorkerClaim(ctx, st, order.ID, second.ClaimantID, second.SessionID, time.Hour)
	requireOK(t, err)
	tickTask(t, x, task.ID, time.Now().UTC())
	_, err = st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	_, err = st.ListTaskWorkOrders(ctx, order.TaskID)
	requireOK(t, err)
	_, err = st.ListTaskDesignContextEvents(ctx, order.TaskID)
	requireOK(t, err)
	_, err = store.GovernanceForTask(ctx, st, task.ID, task.Repo)
	requireOK(t, err)
	requireClaimPinAddCount(t, x, "under a live claim", task.ID, addCount)
	requireClaimPinActive(t, x, "under a live claim", task.ID, advanced)
}

// runOtherStageClaimsKeepDesignPins claims spec, verify, review, and risk
// orders whose task holds a stale attachment and requires that no attachment
// moves. A review seat keeps its first governance snapshot on a reclaim, and
// a verify reclaim with no verification record still re-pins its snapshot
// (store.VerifyClaimRepinsAuthority).
func runOtherStageClaimsKeepDesignPins(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	stageOrder := func(t *testing.T, stage core.Stage) core.WorkOrder {
		t.Helper()
		switch stage {
		case core.StageReview:
			task := newAggregateTask(t, x, core.StageReview)
			jobs, orders := reviewRound(task.ID, 1)
			requireOK(t, CreateReviewRound(ctx, st, task.ID, jobs, orders))
			order, err := st.GetWorkOrder(ctx, orders[0].ID)
			requireOK(t, err)
			return order
		case core.StageRisk:
			return companionRiskOrder(t, x, newCompanionRiskTask(t, x))
		}
		return newAggregateOrder(t, x, stage)
	}
	snapshot := func(id string, version int) *core.GovernanceSnapshot {
		return &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{ID: id, Version: version}}}
	}
	pinnedVersion := func(t *testing.T, orderID, designID string) int {
		t.Helper()
		pin, err := st.GetWorkOrderGovernancePin(ctx, orderID)
		requireOK(t, err)
		if pin == nil {
			t.Fatalf("order %s holds no governance snapshot", orderID)
		}
		for _, design := range pin.Designs {
			if design.ID == designID {
				return design.Version
			}
		}
		t.Fatalf("order %s snapshot holds no %s: %+v", orderID, designID, pin.Designs)
		return 0
	}
	for _, stage := range []core.Stage{core.StageSpec, core.StageVerify, core.StageReview, core.StageRisk} {
		t.Run(string(stage), func(t *testing.T) {
			order := stageOrder(t, stage)
			design := claimPinDesign(t, x, "stage-"+string(stage))
			_, err := st.UpdateTaskContext(ctx, order.TaskID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
			requireOK(t, err)
			claimPinPropose(t, x, design, 2)
			claimPinConfirm(t, x, design, 2)
			baseline := claimPinAdds(t, claimPinEvents(t, x, order.TaskID))
			claim := core.WorkOrderClaim{ClaimantID: "run:claim-pins-" + string(stage), SessionID: "claim-pins-" + order.ID, ClientToken: "claim-pins-token-" + order.ID, Lease: time.Hour, ExecutionTimeout: time.Hour}
			reclaims := stage == core.StageReview || stage == core.StageVerify
			if reclaims {
				// The service pins the governance it resolved before the
				// claim; the attachment still names v1.
				claim.Governance = snapshot(design, 1)
				claim.Lease = time.Nanosecond
			}
			_, err = ClaimWorkOrder(ctx, st, order.ID, claim)
			requireOK(t, err)
			if got := claimPinAdds(t, claimPinEvents(t, x, order.TaskID)); !reflect.DeepEqual(got, baseline) {
				t.Fatalf("%s claim design adds = %+v, want unchanged %+v", stage, got, baseline)
			}
			requireClaimPinActive(t, x, string(stage)+" claim", order.TaskID, map[string]int{design: 1})
			if !reclaims {
				return
			}
			if got := pinnedVersion(t, order.ID, design); got != 1 {
				t.Fatalf("%s first snapshot pins v%d, want v1", stage, got)
			}
			// The lease ends, the order clock returns the order to the queue,
			// and a fresh session claims it with live authority at v2.
			tickTask(t, x, order.TaskID, time.Now().UTC().Add(time.Second))
			reclaim := claim
			reclaim.SessionID, reclaim.ClientToken, reclaim.Lease = "claim-pins-reclaim-"+order.ID, "claim-pins-reclaim-token-"+order.ID, time.Hour
			reclaim.Governance = snapshot(design, 2)
			_, err = ClaimWorkOrder(ctx, st, order.ID, reclaim)
			requireOK(t, err)
			if got := claimPinAdds(t, claimPinEvents(t, x, order.TaskID)); !reflect.DeepEqual(got, baseline) {
				t.Fatalf("%s reclaim design adds = %+v, want unchanged %+v", stage, got, baseline)
			}
			requireClaimPinActive(t, x, string(stage)+" reclaim", order.TaskID, map[string]int{design: 1})
			want := 1
			if stage == core.StageVerify {
				want = 2
			}
			if got := pinnedVersion(t, order.ID, design); got != want {
				t.Fatalf("%s reclaim snapshot pins v%d, want v%d", stage, got, want)
			}
		})
	}
}
