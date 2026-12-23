package nextaction_test

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestReservationStallActorAndFacts proves who must act, and on which fact,
// when an order is reserved to a Companion connection that cannot claim. The
// facts come from the function that every backend's task read uses, so the
// test covers the path from the connection's record to the projected stall
// (component-next-action steps 2 and 3 and rule 2;
// req-task-lifecycle-and-queue REQ-6).
func TestReservationStallActorAndFacts(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	revokedAt := now.Add(-time.Hour)
	claimWork := []core.Capability{core.CapabilityForumParticipate, core.CapabilityClaimWork}
	for _, tc := range []struct {
		name          string
		revokedAt     *time.Time
		capabilities  []core.Capability
		ownerEligible bool
		// reason is written out here, so a changed fact cannot change the
		// expectation with it.
		reason string
	}{
		{"Owner", nil, claimWork, false, "the assigned companion connection's owner is not an active operator of the workspace"},
		{"Revoked", &revokedAt, claimWork, true, "the assigned companion connection is revoked"},
		{"NoClaim", nil, []core.Capability{core.CapabilityForumParticipate}, true, "the assigned companion connection does not hold claim_work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection := store.CompanionConnection{ID: "cmp_1", WorkspaceID: "demo", Name: "bot", OwnerUserID: "usr_owner", AllowedStages: []string{"implement"}}
			assignee := &core.TaskAssignee{CompanionID: connection.ID}
			project := func(revokedAt *time.Time, capabilities []core.Capability, ownerEligible bool) nextaction.NextAction {
				connection.RevokedAt, connection.Capabilities = revokedAt, capabilities
				store.CompanionAssigneeFacts(assignee, connection, true, ownerEligible)
				return nextaction.Project(nextaction.Input{
					Task: core.Task{ID: "t", State: core.TaskRunning, NextStage: core.StageImplement, Assignee: assignee}, Assignee: assignee, Now: now,
					Orders: []core.WorkOrder{{ID: "o", TaskID: "t", State: core.WorkOrderQueued, Stage: core.StageImplement, Assignee: assignee}},
				})
			}

			got := project(tc.revokedAt, tc.capabilities, tc.ownerEligible)
			if got.Kind != nextaction.KindStalled || got.Details.StallReason != nextaction.StallUnclaimable {
				t.Fatalf("kind=%s stall=%s, want %s and %s", got.Kind, got.Details.StallReason, nextaction.KindStalled, nextaction.StallUnclaimable)
			}
			if got.Actor != nextaction.ActorOperator {
				t.Fatalf("actor=%s, want %s", got.Actor, nextaction.ActorOperator)
			}
			if assignee.CompanionUnavailable != tc.reason {
				t.Fatalf("companion unavailable = %q, want %q", assignee.CompanionUnavailable, tc.reason)
			}

			got = project(nil, claimWork, true)
			if assignee.CompanionUnavailable != "" {
				t.Fatalf("restored connection is unavailable: %q", assignee.CompanionUnavailable)
			}
			if got.Kind == nextaction.KindStalled || got.Details.StallReason == nextaction.StallUnclaimable {
				t.Fatalf("restored connection: kind=%s stall=%s, want no unclaimable stall", got.Kind, got.Details.StallReason)
			}
		})
	}
}
