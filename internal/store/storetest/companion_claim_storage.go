package storetest

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// requirePersonClaimJSON is the frozen comparison of a work order claimed by
// a person: its JSON holds none of the three claim attribution keys, so it
// serializes exactly as before they existed (component-companions).
func requirePersonClaimJSON(t *testing.T, what string, order core.WorkOrder) {
	t.Helper()
	raw, err := json.Marshal(order)
	requireOK(t, err)
	var keys map[string]json.RawMessage
	requireOK(t, json.Unmarshal(raw, &keys))
	present := slices.DeleteFunc([]string{"companion_id", "owner_user_id", "agent_handle"}, func(key string) bool {
		_, ok := keys[key]
		return !ok
	})
	if len(present) != 0 {
		t.Fatalf("%s: a work order claimed by a person serializes %v", what, present)
	}
}

// companionOrderReads reads order through every work-order read path the
// claim attribution must survive: the order read, the workspace list, the
// task batch list, and the task list.
func companionOrderReads(t *testing.T, f companionFixture, order core.WorkOrder) map[string]core.WorkOrder {
	t.Helper()
	st := f.Backend
	reads := map[string]core.WorkOrder{}
	got, err := st.GetWorkOrder(f.Context, order.ID)
	requireOK(t, err)
	reads["GetWorkOrder"] = got
	find := func(name string, orders []core.WorkOrder, err error) {
		t.Helper()
		requireOK(t, err)
		for _, candidate := range orders {
			if candidate.ID == order.ID {
				reads[name] = candidate
				return
			}
		}
		t.Fatalf("%s does not list %s", name, order.ID)
	}
	listed, err := st.ListWorkOrders(f.Context)
	find("ListWorkOrders", listed, err)
	batch, err := st.ListWorkOrdersForTasks(f.Context, []string{order.TaskID})
	find("ListWorkOrdersForTasks", batch, err)
	task, err := st.ListTaskWorkOrders(f.Context, order.TaskID)
	find("ListTaskWorkOrders", task, err)
	return reads
}

func requireClaimAttribution(t *testing.T, what string, reads map[string]core.WorkOrder, companionID, owner, handle string) {
	t.Helper()
	for path, order := range reads {
		if order.CompanionID != companionID || order.OwnerUserID != owner || order.AgentHandle != handle {
			t.Fatalf("%s via %s: attribution = %q %q %q, want %q %q %q", what, path, order.CompanionID, order.OwnerUserID, order.AgentHandle, companionID, owner, handle)
		}
	}
}

// runCompanionClaimAttributionRoundTrip proves the three work_orders claim
// attribution values: only a Companion claim sets them, they persist through
// every read path, a claim by a person stores and reads them empty and
// serializes none of their keys, and a later claim by a person clears them.
// These are storage cases; the claim rules belong to the routes task.
func runCompanionClaimAttributionRoundTrip(t *testing.T, f companionFixture) {
	st, ctx := f.Backend, f.Context
	connection := f.create(t, "Claimer", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	// The locked claim check admits only a handle the connection registers
	// (component-companions invariant 5).
	_, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, connection.ID, []store.CompanionAgentInput{companionAgent("reviewer")})
	requireOK(t, err)
	order := newAggregateOrder(t, f.Fixture)
	// A row no claim ever touched reads empty attribution.
	requireClaimAttribution(t, "an unclaimed order", companionOrderReads(t, f, order), "", "", "")
	requirePersonClaimJSON(t, "an unclaimed order", order)

	release := func(t *testing.T, claimed core.WorkOrder, request string) {
		t.Helper()
		_, err := ReleaseWorkerClaim(ctx, st, claimed.ID, "worker", core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
		recovered, err := RecoverWorkOrder(ctx, st, claimed.ID, request, time.Hour)
		requireOK(t, err)
		if recovered.State != core.WorkOrderQueued {
			t.Fatalf("recovery left state %s", recovered.State)
		}
	}
	personClaim := func(session string) core.WorkOrderClaim {
		// OwnerUserID names the person for the existing assignee check; it
		// must not be stored.
		return core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour, OwnerUserID: f.operator}
	}

	// A claim by a person stores nothing new.
	person, err := ClaimWorkOrder(ctx, st, order.ID, personClaim("person-1"))
	requireOK(t, err)
	requirePersonClaimJSON(t, "the claim result", person)
	reads := companionOrderReads(t, f, order)
	requireClaimAttribution(t, "a person's claim", reads, "", "", "")
	for path, read := range reads {
		requirePersonClaimJSON(t, path, read)
	}
	release(t, person, "recover-person-1")

	// A Companion claim persists all three values through every read.
	companionClaim := core.WorkOrderClaim{ClaimantID: "worker", SessionID: "companion-1", ClientToken: "companion-1-token", Lease: time.Minute, ExecutionTimeout: time.Hour, OwnerUserID: f.operator, CompanionID: connection.ID, AgentHandle: "reviewer"}
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim)
	requireOK(t, err)
	if claimed.CompanionID != connection.ID || claimed.OwnerUserID != f.operator || claimed.AgentHandle != "reviewer" {
		t.Fatalf("the Companion claim result = %q %q %q", claimed.CompanionID, claimed.OwnerUserID, claimed.AgentHandle)
	}
	requireClaimAttribution(t, "a Companion claim", companionOrderReads(t, f, order), connection.ID, f.operator, "reviewer")
	raw, err := json.Marshal(claimed)
	requireOK(t, err)
	var keys map[string]json.RawMessage
	requireOK(t, json.Unmarshal(raw, &keys))
	if string(keys["companion_id"]) != `"`+connection.ID+`"` || string(keys["owner_user_id"]) != `"`+f.operator+`"` || string(keys["agent_handle"]) != `"reviewer"` {
		t.Fatalf("a Companion claim serializes %s %s %s", keys["companion_id"], keys["owner_user_id"], keys["agent_handle"])
	}
	// A renewal keeps the attribution.
	renewed, err := RenewWorkerClaim(ctx, st, order.ID, "worker", "companion-1", 2*time.Minute)
	requireOK(t, err)
	if renewed.CompanionID != connection.ID || renewed.AgentHandle != "reviewer" {
		t.Fatalf("a renewal changed the attribution: %q %q", renewed.CompanionID, renewed.AgentHandle)
	}
	release(t, claimed, "recover-companion-1")
	// The released order keeps the last claim's attribution until the next
	// accepted claim.
	requireClaimAttribution(t, "a released Companion claim", companionOrderReads(t, f, order), connection.ID, f.operator, "reviewer")

	// A Companion claim without a handle stores none and overwrites the
	// earlier handle.
	companionClaim.SessionID, companionClaim.ClientToken, companionClaim.AgentHandle = "companion-2", "companion-2-token", ""
	claimed, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim)
	requireOK(t, err)
	requireClaimAttribution(t, "a Companion claim without a handle", companionOrderReads(t, f, order), connection.ID, f.operator, "")
	release(t, claimed, "recover-companion-2")

	// The next claim by a person clears all three.
	again, err := ClaimWorkOrder(ctx, st, order.ID, personClaim("person-2"))
	requireOK(t, err)
	requirePersonClaimJSON(t, "a person's reclaim", again)
	reads = companionOrderReads(t, f, order)
	requireClaimAttribution(t, "a person's reclaim", reads, "", "", "")
	for path, read := range reads {
		requirePersonClaimJSON(t, "a person's reclaim via "+path, read)
	}
}
