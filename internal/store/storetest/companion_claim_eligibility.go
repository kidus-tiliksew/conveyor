package storetest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runCompanionClaimEligibilitySuite runs the Companion claim rules on a fresh
// Companion fixture of every backend that keeps identities and memberships.
func runCompanionClaimEligibilitySuite(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	runCompanionClaimEligibility(t, newCompanionFixture(t, factory))
}

// runCompanionClaimEligibility proves the locked Companion claim rules on
// every backend: the stage allowlist with plan admitting spec, an empty
// allowlist admitting nothing, refusal of every assigned task including one
// assigned to the owning operator, the claim_work capability, a registered
// handle, a live connection and owner, the same checks on renewal and on a
// reclaim after release, race-safe refusal beside a concurrent revocation,
// and an unchanged claim by a person (req-companion-connections AC-2.3,
// AC-2.4, AC-2.5; component-companions v2 invariants 2 and 3).
func runCompanionClaimEligibility(t *testing.T, f companionFixture) {
	st, ctx := f.Backend, f.Context
	session := 0
	companionClaim := func(connection store.IssuedCompanionConnection, handle string) core.WorkOrderClaim {
		session++
		id := fmt.Sprintf("companion-eligibility-%d", session)
		return core.WorkOrderClaim{ClaimantID: "worker", SessionID: id, ClientToken: id + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour,
			CompanionID: connection.ID, OwnerUserID: connection.OwnerUserID, AgentHandle: handle}
	}
	requireRefused := func(t *testing.T, what string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrCompanionClaimRefused) {
			t.Fatalf("%s: err=%v, want ErrCompanionClaimRefused", what, err)
		}
	}
	requireQueued := func(t *testing.T, what, id string) {
		t.Helper()
		order, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		if order.State != core.WorkOrderQueued || order.CompanionID != "" || order.SessionID != "" {
			t.Fatalf("%s: a refused claim wrote the order: state=%s companion=%q session=%q", what, order.State, order.CompanionID, order.SessionID)
		}
	}
	releaseAndRecover := func(t *testing.T, claimed core.WorkOrder, request string) {
		t.Helper()
		_, err := ReleaseWorkerClaim(ctx, st, claimed.ID, "worker", core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
		_, err = RecoverWorkOrder(ctx, st, claimed.ID, request, time.Hour)
		requireOK(t, err)
	}

	t.Run("Stages", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			allowed []string
			stage   core.Stage
			admit   bool
		}{
			{"plan admits spec", []string{"plan"}, core.StageSpec, true},
			{"implement admits implement", []string{"implement"}, core.StageImplement, true},
			{"empty admits nothing", nil, core.StageImplement, false},
			{"implement does not admit spec", []string{"implement"}, core.StageSpec, false},
			{"plan does not admit implement", []string{"plan", "verify", "review", "risk"}, core.StageImplement, false},
		} {
			connection := f.create(t, "Stages "+c.name, store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: c.allowed})
			order := newAggregateOrder(t, f.Fixture, c.stage)
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
			if !c.admit {
				requireRefused(t, c.name, err)
				requireQueued(t, c.name, order.ID)
				continue
			}
			requireOK(t, err)
			if claimed.CompanionID != connection.ID || claimed.OwnerUserID != f.operator {
				t.Fatalf("%s: attribution = %q %q", c.name, claimed.CompanionID, claimed.OwnerUserID)
			}
		}
	})

	t.Run("CapabilityHandleAndIdentity", func(t *testing.T) {
		without := f.create(t, "No claim_work", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		_, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(without, ""))
		requireRefused(t, "a connection without claim_work", err)

		connection := f.create(t, "Handles", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, connection.ID, []store.CompanionAgentInput{companionAgent("eligible-bot")})
		requireOK(t, err)
		_, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, "unknown-bot"))
		requireRefused(t, "an unregistered handle", err)
		other := companionClaim(connection, "")
		other.OwnerUserID = f.member(t, f.Workspace, "impostor", core.WorkspaceRoleOperator)
		_, err = ClaimWorkOrder(ctx, st, order.ID, other)
		requireRefused(t, "an owner snapshot that is not the connection's owner", err)
		missing := companionClaim(connection, "")
		missing.CompanionID = "cmp_000000000000000000000000"
		_, err = ClaimWorkOrder(ctx, st, order.ID, missing)
		requireRefused(t, "an unknown connection", err)
		requireQueued(t, "refused identities", order.ID)

		claimed, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, "eligible-bot"))
		requireOK(t, err)
		if claimed.AgentHandle != "eligible-bot" {
			t.Fatalf("handle = %q", claimed.AgentHandle)
		}
	})

	t.Run("Assignment", func(t *testing.T) {
		connection := f.create(t, "Assignment", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		otherUser := f.member(t, f.Workspace, "assignee", core.WorkspaceRoleExecutor)
		for _, assignee := range []string{f.operator, otherUser} {
			_, err := taskops.New(st).SetAssignee(f.ctx, order.TaskID, assignee)
			requireOK(t, err)
			_, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
			requireRefused(t, "a task assigned to "+assignee, err)
			requireQueued(t, "an assigned task", order.ID)
		}
		// The person the task is assigned to still claims it as before.
		person := core.WorkOrderClaim{ClaimantID: "worker", SessionID: "assignee-person", ClientToken: "assignee-person-token", Lease: time.Minute, ExecutionTimeout: time.Hour, OwnerUserID: otherUser}
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, person)
		requireOK(t, err)
		requirePersonClaimJSON(t, "the assignee's claim", claimed)
		releaseAndRecover(t, claimed, "recover-assignee-person")
		_, err = taskops.New(st).SetAssignee(f.ctx, order.TaskID, "")
		requireOK(t, err)
		_, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
		requireOK(t, err)
	})

	t.Run("RevocationOwnerRenewAndReclaim", func(t *testing.T) {
		connection := f.create(t, "Lifecycle", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
		requireOK(t, err)
		// A renewal rechecks the live owner: a demoted owner's claim keeps
		// its lease no longer.
		_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
		requireOK(t, err)
		ownerEmail := f.email(t, f.operator)
		f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleMaintainer)
		_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
		requireRefused(t, "a renewal under a demoted owner", err)
		f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleOperator)
		_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
		requireOK(t, err)
		// A renewal rechecks the stage allowlist.
		stages := []string{"plan"}
		_, err = st.UpdateCompanionConnection(f.ctx, f.Workspace, connection.ID, store.CompanionConnectionUpdate{AllowedStages: &stages})
		requireOK(t, err)
		_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
		requireRefused(t, "a renewal outside the new allowlist", err)
		// A reclaim after release takes full fresh admission.
		releaseAndRecover(t, claimed, "recover-lifecycle-1")
		_, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
		requireRefused(t, "a reclaim outside the new allowlist", err)
		stages = []string{"implement"}
		_, err = st.UpdateCompanionConnection(f.ctx, f.Workspace, connection.ID, store.CompanionConnectionUpdate{AllowedStages: &stages})
		requireOK(t, err)
		f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleMaintainer)
		_, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
		requireRefused(t, "a claim under a demoted owner", err)
		f.grant(t, f.Workspace, f.operator, ownerEmail, core.WorkspaceRoleOperator)
		reclaimed, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
		requireOK(t, err)
		// A revoked connection is refused on renewal and on every claim.
		_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, connection.ID)
		requireOK(t, err)
		_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", reclaimed.SessionID, 2*time.Minute)
		requireRefused(t, "a renewal of a revoked connection", err)
		releaseAndRecover(t, reclaimed, "recover-lifecycle-2")
		_, err = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
		requireRefused(t, "a claim of a revoked connection", err)
		// A person's reclaim of the same order is unchanged and clears the
		// attribution.
		person := core.WorkOrderClaim{ClaimantID: "worker", SessionID: "lifecycle-person", ClientToken: "lifecycle-person-token", Lease: time.Minute, ExecutionTimeout: time.Hour, OwnerUserID: f.operator}
		personClaimed, err := ClaimWorkOrder(ctx, st, order.ID, person)
		requireOK(t, err)
		requirePersonClaimJSON(t, "a person's reclaim after a Companion claim", personClaimed)
		renewed, err := RenewWorkerClaim(ctx, st, order.ID, "worker", personClaimed.SessionID, 2*time.Minute)
		requireOK(t, err)
		requirePersonClaimJSON(t, "a person's renewal", renewed)
	})

	t.Run("RenewalBesideRoleRevocation", func(t *testing.T) {
		// A renewal of a claim whose task is then assigned to the owner runs
		// beside a revocation of the owner's role, which clears that
		// assignment. Each ends with its own answer; neither fails for a
		// lock cycle.
		for attempt := range 3 {
			ownerEmail := fmt.Sprintf("race-owner-%d@fixture-member.test", attempt)
			owner, err := st.ProvisionIdentityUser(ctx, ownerEmail, "Race owner")
			requireOK(t, err)
			f.grant(t, f.Workspace, owner.ID, ownerEmail, core.WorkspaceRoleOperator)
			ownerCtx := f.as(owner.ID)
			connection, err := st.CreateCompanionConnection(ownerCtx, f.Workspace, store.CompanionConnectionInput{Name: fmt.Sprintf("Role race %d", attempt), OwnerUserID: owner.ID, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
			requireOK(t, err)
			order := newAggregateOrder(t, f.Fixture)
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
			requireOK(t, err)
			_, err = taskops.New(st).SetAssignee(f.ctx, order.TaskID, owner.ID)
			requireOK(t, err)
			var renewErr, revokeErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, renewErr = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
			}()
			go func() {
				defer wg.Done()
				revokeErr = st.RevokeWorkspaceRole(store.WithWorkspace(f.ctx, f.Workspace), owner.ID, f.Workspace)
			}()
			wg.Wait()
			requireOK(t, revokeErr)
			if !errors.Is(renewErr, store.ErrCompanionClaimRefused) {
				t.Fatalf("a renewal beside a role revocation err=%v", renewErr)
			}
		}
	})

	t.Run("ConcurrentRevocation", func(t *testing.T) {
		// A claim beside a revocation either lands before it or is
		// refused; neither write fails for another reason or deadlocks.
		for attempt := range 4 {
			connection := f.create(t, fmt.Sprintf("Race %d", attempt), store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
			order := newAggregateOrder(t, f.Fixture)
			var claimErr, revokeErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, claimErr = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
			}()
			go func() {
				defer wg.Done()
				_, revokeErr = st.RevokeCompanionConnection(f.ctx, f.Workspace, connection.ID)
			}()
			wg.Wait()
			requireOK(t, revokeErr)
			if claimErr != nil && !errors.Is(claimErr, store.ErrCompanionClaimRefused) {
				t.Fatalf("a claim beside a revocation err=%v", claimErr)
			}
			_, err := ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
			if err == nil {
				t.Fatal("a claim after the revocation was accepted")
			}
		}
	})
}
