package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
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

	// stageOrder makes one claimable order of stage on a fresh task: spec,
	// implement, and verify stage orders; a review seat of a created round;
	// and a risk order of a task whose policy records risk.
	stageOrder := func(t *testing.T, stage core.Stage) core.WorkOrder {
		t.Helper()
		switch stage {
		case core.StageReview:
			task := newAggregateTask(t, f.Fixture, core.StageReview)
			jobs, orders := reviewRound(task.ID, 1)
			requireOK(t, CreateReviewRound(ctx, st, task.ID, jobs, orders))
			order, err := st.GetWorkOrder(ctx, orders[0].ID)
			requireOK(t, err)
			return order
		case core.StageRisk:
			return companionRiskOrder(t, f.Fixture, newCompanionRiskTask(t, f.Fixture))
		}
		return newAggregateOrder(t, f.Fixture, stage)
	}
	allStages := []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk}

	t.Run("StageMatrix", func(t *testing.T) {
		// Every admitted stage is claimable with an allowlist that names
		// only it, and every stage is refused by an allowlist that names
		// every other stage (component-companions invariant 2).
		for index, stage := range allStages {
			name := store.CompanionStageName(stage)
			var others []string
			for _, other := range allStages {
				if other != stage {
					others = append(others, store.CompanionStageName(other))
				}
			}
			only := f.create(t, fmt.Sprintf("Only %s %d", name, index), store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{name}})
			admitted := stageOrder(t, stage)
			claimed, err := ClaimWorkOrder(ctx, st, admitted.ID, companionClaim(only, ""))
			if err != nil {
				t.Fatalf("%s with allowlist [%s]: %v", stage, name, err)
			}
			if claimed.CompanionID != only.ID || claimed.Stage != stage {
				t.Fatalf("%s claim = %q %s", stage, claimed.CompanionID, claimed.Stage)
			}
			rest := f.create(t, fmt.Sprintf("All but %s %d", name, index), store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: others})
			denied := stageOrder(t, stage)
			_, err = ClaimWorkOrder(ctx, st, denied.ID, companionClaim(rest, ""))
			requireRefused(t, string(stage)+" outside "+fmt.Sprint(others), err)
			requireQueued(t, string(stage)+" refused", denied.ID)
		}
	})

	t.Run("SuccessorOrders", func(t *testing.T) {
		// A successor order of the same task takes full fresh admission
		// against its own stage, and the review and risk independence rules
		// still refuse the session that claimed the implementation.
		implementOnly := f.create(t, "Successor implement", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		implementClaim := companionClaim(implementOnly, "")
		_, err := ClaimWorkOrder(ctx, st, order.ID, implementClaim)
		requireOK(t, err)
		jobs, seats := reviewRound(order.TaskID, 1)
		requireOK(t, CreateReviewRound(ctx, st, order.TaskID, jobs, seats))
		_, err = ClaimWorkOrder(ctx, st, seats[0].ID, companionClaim(implementOnly, ""))
		requireRefused(t, "a review successor outside the allowlist", err)
		both := []string{"implement", "review"}
		_, err = st.UpdateCompanionConnection(f.ctx, f.Workspace, implementOnly.ID, store.CompanionConnectionUpdate{AllowedStages: &both})
		requireOK(t, err)
		same := implementClaim
		if _, err = ClaimWorkOrder(ctx, st, seats[0].ID, same); err == nil || errors.Is(err, store.ErrCompanionClaimRefused) || store.RefusalCode(err) != store.RefusalReviewNotIndependent || !strings.Contains(store.RefusalCauseText(err), "self-review forbidden") {
			t.Fatalf("the implementing session's review claim err=%v, want the self-review refusal", err)
		}
		reviewed, err := ClaimWorkOrder(ctx, st, seats[0].ID, companionClaim(implementOnly, ""))
		requireOK(t, err)
		if reviewed.CompanionID != implementOnly.ID || reviewed.Stage != core.StageReview {
			t.Fatalf("review successor = %q %s", reviewed.CompanionID, reviewed.Stage)
		}

		// A risk successor: the implementing session is refused by risk
		// independence, a fresh session by an allowlist without risk, and a
		// fresh session of a connection that allows risk is admitted.
		riskTask := newCompanionRiskTask(t, f.Fixture)
		riskImplement := newCompanionRiskImplementOrder(t, f.Fixture, riskTask)
		riskClaim := companionClaim(implementOnly, "")
		_, err = ClaimWorkOrder(ctx, st, riskImplement.ID, riskClaim)
		requireOK(t, err)
		risk := companionRiskOrder(t, f.Fixture, riskTask)
		_, err = ClaimWorkOrder(ctx, st, risk.ID, companionClaim(implementOnly, ""))
		requireRefused(t, "a risk successor outside the allowlist", err)
		withRisk := []string{"implement", "review", "risk"}
		_, err = st.UpdateCompanionConnection(f.ctx, f.Workspace, implementOnly.ID, store.CompanionConnectionUpdate{AllowedStages: &withRisk})
		requireOK(t, err)
		if _, err = ClaimWorkOrder(ctx, st, risk.ID, riskClaim); !errors.Is(err, store.ErrRiskOrderNotIndependent) {
			t.Fatalf("the implementing session's risk claim err=%v, want ErrRiskOrderNotIndependent", err)
		}
		rated, err := ClaimWorkOrder(ctx, st, risk.ID, companionClaim(implementOnly, ""))
		requireOK(t, err)
		if rated.CompanionID != implementOnly.ID || rated.Stage != core.StageRisk {
			t.Fatalf("risk successor = %q %s", rated.CompanionID, rated.Stage)
		}
	})

	t.Run("ConcurrentAssignment", func(t *testing.T) {
		// A claim beside an assignment of its task either commits before the
		// assignment, so a renewal after it is refused, or is refused; it
		// never commits after an assignment it did not see.
		connection := f.create(t, "Assignment race", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		for attempt := range 4 {
			order := newAggregateOrder(t, f.Fixture)
			var claimed core.WorkOrder
			var claimErr, assignErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				claimed, claimErr = ClaimWorkOrder(ctx, st, order.ID, companionClaim(connection, ""))
			}()
			go func() {
				defer wg.Done()
				_, assignErr = taskops.New(st).SetAssignee(f.ctx, order.TaskID, f.operator)
			}()
			wg.Wait()
			requireOK(t, assignErr)
			if claimErr != nil {
				requireRefused(t, fmt.Sprintf("attempt %d: a claim beside an assignment", attempt), claimErr)
				continue
			}
			events, err := st.ListEvents(ctx, order.TaskID)
			requireOK(t, err)
			claimAt, assignAt := -1, -1
			for i, event := range events {
				switch {
				case event.Kind == "work_order.claimed" && event.JobID == order.JobID && claimAt < 0:
					claimAt = i
				case event.Kind == "task.assignee.set" && assignAt < 0:
					assignAt = i
				}
			}
			if claimAt < 0 || assignAt < 0 || claimAt > assignAt {
				t.Fatalf("attempt %d: an accepted claim (event %d) did not precede the assignment (event %d)", attempt, claimAt, assignAt)
			}
			_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
			requireRefused(t, fmt.Sprintf("attempt %d: a renewal after the assignment", attempt), err)
		}
	})

	t.Run("ConcurrentOwnerDemotion", func(t *testing.T) {
		// The claim pauses right after it has read its owner's live
		// eligibility, and a demotion of that owner runs meanwhile. The
		// demotion must not commit between that read and the claim's
		// commit: either it waits for the claim, and the claim, admitted
		// while its owner was an operator, is accepted, or it commits first
		// and the claim is refused. A claim accepted after a demotion that
		// committed during the pause fails the case (component-companions
		// invariant 3; req-companion-connections AC-2.5).
		ownerEmail := "demoted-owner@fixture-member.test"
		owner, err := st.ProvisionIdentityUser(ctx, ownerEmail, "Demoted owner")
		requireOK(t, err)
		f.grant(t, f.Workspace, owner.ID, ownerEmail, core.WorkspaceRoleOperator)
		connection, err := st.CreateCompanionConnection(f.as(owner.ID), f.Workspace, store.CompanionConnectionInput{Name: "Demotion race", OwnerUserID: owner.ID, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		requireOK(t, err)
		order := newAggregateOrder(t, f.Fixture)
		grantCtx := store.WithCredential(store.WithWorkspace(f.Context, f.Workspace), core.AuthenticatedCredential{ID: "fixture-operator", OwnerUserID: f.operator, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
		paused, resume := make(chan struct{}), make(chan struct{})
		var pause sync.Once
		claimCtx := store.WithCompanionClaimTestHook(ctx, func(stage string) error {
			if stage == store.CompanionHookOwnerRead {
				pause.Do(func() {
					close(paused)
					<-resume
				})
			}
			return nil
		})
		type claimResult struct {
			order core.WorkOrder
			err   error
		}
		claimDone := make(chan claimResult, 1)
		go func() {
			claimed, err := ClaimWorkOrder(claimCtx, st, order.ID, companionClaim(connection, ""))
			claimDone <- claimResult{claimed, err}
		}()
		select {
		case <-paused:
		case result := <-claimDone:
			t.Fatalf("the claim finished without reading its owner: %+v %v", result.order, result.err)
		case <-time.After(30 * time.Second):
			t.Fatal("the claim never reached its owner read")
		}
		demoteDone := make(chan error, 1)
		go func() {
			_, err := st.GrantWorkspaceRole(grantCtx, ownerEmail, f.Workspace, core.WorkspaceRoleMaintainer)
			demoteDone <- err
		}()
		demotedDuringPause := false
		select {
		case err := <-demoteDone:
			requireOK(t, err)
			demotedDuringPause = true
		case <-time.After(500 * time.Millisecond):
		}
		close(resume)
		var result claimResult
		select {
		case result = <-claimDone:
		case <-time.After(30 * time.Second):
			t.Fatal("the paused claim did not finish")
		}
		if !demotedDuringPause {
			select {
			case err := <-demoteDone:
				requireOK(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("the demotion did not finish after the claim")
			}
		}
		switch {
		case demotedDuringPause && result.err == nil:
			t.Fatal("an owner demotion committed after the claim read its owner, and the claim was still accepted")
		case demotedDuringPause:
			requireRefused(t, "a claim whose owner was demoted before it committed", result.err)
		default:
			requireOK(t, result.err)
		}
		// Separately: once the demotion has committed, a renewal of the
		// accepted claim is refused.
		if result.err == nil {
			_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", result.order.SessionID, 2*time.Minute)
			requireRefused(t, "a renewal after the owner demotion", err)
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
			// A fresh, otherwise claimable order is refused for the revoked
			// connection, whatever the concurrent claim did.
			fresh := newAggregateOrder(t, f.Fixture)
			_, err := ClaimWorkOrder(ctx, st, fresh.ID, companionClaim(connection, ""))
			requireRefused(t, fmt.Sprintf("attempt %d: a claim after the revocation", attempt), err)
			requireQueued(t, "a refused claim after the revocation", fresh.ID)
		}
	})

	runCompanionAssignment(t, f)
	t.Run("CallerBinding", func(t *testing.T) {
		runCompanionClaimCallerBinding(t, f)
	})
	t.Run("LateClaimActs", func(t *testing.T) {
		runCompanionLateClaimActs(t, f)
	})
	t.Run("BoundSubmittedActs", func(t *testing.T) {
		runCompanionBoundSubmittedActs(t, f)
	})
	t.Run("ClaimWaitsForTaskLock", func(t *testing.T) {
		runCompanionClaimWaitsForTaskLock(t, f)
	})
	t.Run("BoundRenewalAcknowledgement", func(t *testing.T) {
		runBoundRenewalAcknowledgement(t, f, BoundRenewalAcknowledgementOptions{})
	})
	t.Run("BoundVerdictCallers", func(t *testing.T) {
		runBoundVerdictCallers(t, f)
	})
}

// verdictParty is a caller or holder of a review seat: its actor context,
// the owner whose run:<owner> is its claimant, and its Companion
// connection, if any.
type verdictParty struct {
	ctx        context.Context
	owner      string
	connection *store.IssuedCompanionConnection
}

// runBoundVerdictCallers proves that the review verdict command judges a
// bound caller on the review seat it locks, before both its acceptance and
// its accepted replay (component-mcp-protocol v48 invariant 8). Each case
// admits the caller's claim, then releases, recovers, and reclaims the seat
// for another holder under the same session: two personal owners, a person
// on a Companion's claim, a Companion on a person's claim, and another
// connection of the same owner. The caller's delayed decision, with the
// claim binding or with the command-only binding the service passes, is
// refused and writes no verdict, seat change, or aggregate; the holder's
// decision is accepted; after it the caller's replay is refused and the
// holder's replay succeeds, both with no new writes.
func runBoundVerdictCallers(t *testing.T, f companionFixture) {
	st, base := f.Backend, f.Context
	owner := f.operator
	other := f.member(t, f.Workspace, "verdict-second-owner", core.WorkspaceRoleOperator)
	input := store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{store.CompanionStageName(core.StageReview)}}
	first := f.create(t, "Verdict first", input)
	second := f.create(t, "Verdict second", input)
	ownerPerson := verdictParty{f.as(owner), owner, nil}
	otherPerson := verdictParty{f.as(other), other, nil}
	firstConnection := verdictParty{store.WithActor(base, core.CompanionActor(first.ID, owner, "")), owner, &first}
	secondConnection := verdictParty{store.WithActor(base, core.CompanionActor(second.ID, owner, "")), owner, &second}
	sequence := 0
	claim := func(t *testing.T, id string, p verdictParty, session string) core.WorkOrder {
		t.Helper()
		sequence++
		request := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(p.owner), OwnerUserID: p.owner, SessionID: session,
			ClientToken: fmt.Sprintf("verdict-token-%d", sequence), Lease: time.Hour, ExecutionTimeout: time.Hour}
		if p.connection != nil {
			request.CompanionID = p.connection.ID
		}
		claimed, err := ClaimWorkOrder(base, st, id, request)
		requireOK(t, err)
		return claimed
	}
	decide := func(p verdictParty, order core.WorkOrder, commandOnly bool) error {
		binding := store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: core.TaskRunClaimantID(p.owner)}
		bound := store.WithClaimBinding(p.ctx, binding)
		if commandOnly {
			bound = store.WithClaimCommandBinding(p.ctx, binding)
		}
		return taskops.New(st).AcceptReviewDecision(bound, core.ReviewDecision{TaskID: order.TaskID, JobID: order.JobID, ReviewWorkOrderID: order.ID,
			ReviewRound: order.ReviewRound, ReviewSeat: order.ReviewSeat, ClaimSession: order.SessionID, Verdict: "approve", ReasonCode: "verified",
			Summary: "bound verdict fixture", PolicyVersion: 1, MaxBounces: 5})
	}
	seatOf := func(t *testing.T, id string) core.WorkOrder {
		t.Helper()
		order, err := st.GetWorkOrder(base, id)
		requireOK(t, err)
		return order
	}
	sameSeat := func(t *testing.T, label string, before core.WorkOrder) {
		t.Helper()
		after := seatOf(t, before.ID)
		if after.State != before.State || after.SessionID != before.SessionID || after.ClaimantID != before.ClaimantID || after.CompanionID != before.CompanionID ||
			after.AttemptID != before.AttemptID || !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) {
			t.Fatalf("%s changed the seat:\nbefore=%+v\nafter=%+v", label, before, after)
		}
	}
	for _, c := range []struct {
		name           string
		caller, holder verdictParty
	}{
		{"two personal owners with the same session", ownerPerson, otherPerson},
		{"a person on a Companion's claim", ownerPerson, firstConnection},
		{"a Companion on a person's claim", firstConnection, ownerPerson},
		{"another connection of the same owner", firstConnection, secondConnection},
	} {
		for _, commandOnly := range []bool{false, true} {
			name := c.name + " (claim binding)"
			if commandOnly {
				name = c.name + " (command binding)"
			}
			t.Run(name, func(t *testing.T) {
				task := newAggregateTask(t, f.Fixture, core.StageReview)
				jobs, orders := reviewRound(task.ID, 1)
				requireOK(t, CreateReviewRound(base, st, task.ID, jobs, orders))
				admitted := claim(t, orders[0].ID, c.caller, "verdict-shared")
				_, err := ReleaseWorkerClaim(base, st, admitted.ID, "worker", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "verdict seat released", Outcome: core.WorkOrderOutcomeReleased})
				requireOK(t, err)
				_, err = RecoverWorkOrder(base, st, admitted.ID, "verdict-recover-"+admitted.ID, time.Hour)
				requireOK(t, err)
				held := claim(t, admitted.ID, c.holder, "verdict-shared")
				if held.SessionID != admitted.SessionID {
					t.Fatalf("replacement session = %s, want %s", held.SessionID, admitted.SessionID)
				}

				// The caller's delayed decision is refused and writes nothing.
				eventsBefore, jobsBefore, artifactsBefore := companionActEffects(t, f.Fixture, task.ID)
				if err := decide(c.caller, admitted, commandOnly); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
					t.Fatalf("the delayed decision: err=%v, want ErrWorkOrderClaimUnauthorized", err)
				}
				if events, jobs, artifacts := companionActEffects(t, f.Fixture, task.ID); events != eventsBefore || jobs != jobsBefore || artifacts != artifactsBefore {
					t.Fatalf("the delayed decision wrote: events %d→%d, jobs %q→%q, artifacts %q→%q", eventsBefore, events, jobsBefore, jobs, artifactsBefore, artifacts)
				}
				sameSeat(t, "the delayed decision", held)

				// The current holder's decision is accepted.
				requireOK(t, decide(c.holder, held, commandOnly))
				accepted := seatOf(t, held.ID)
				if accepted.State != core.WorkOrderCompleted || accepted.ClaimantID != held.ClaimantID || accepted.CompanionID != held.CompanionID {
					t.Fatalf("the holder's decision left the seat %s/%s/%q", accepted.State, accepted.ClaimantID, accepted.CompanionID)
				}

				// After acceptance the caller's replay is refused, and the
				// holder's replay succeeds; neither writes.
				eventsBefore, jobsBefore, artifactsBefore = companionActEffects(t, f.Fixture, task.ID)
				if err := decide(c.caller, admitted, commandOnly); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
					t.Fatalf("the caller's replay after acceptance: err=%v, want ErrWorkOrderClaimUnauthorized", err)
				}
				requireOK(t, decide(c.holder, held, commandOnly))
				if events, jobs, artifacts := companionActEffects(t, f.Fixture, task.ID); events != eventsBefore || jobs != jobsBefore || artifacts != artifactsBefore {
					t.Fatalf("the replays wrote: events %d→%d, jobs %q→%q, artifacts %q→%q", eventsBefore, events, jobsBefore, jobs, artifactsBefore, artifacts)
				}
				sameSeat(t, "the replays", accepted)
			})
		}
	}
}

// RunBoundRenewalAcknowledgement runs the bound renewal acknowledgement
// cases on a fresh Companion fixture of factory's backend. A PostgreSQL test
// runs it over a store with one pool connection, where an acknowledgement
// that reads through the pool while its transaction holds the only
// connection waits on itself until the case's timeout.
func RunBoundRenewalAcknowledgement(t *testing.T, factory Factory, options BoundRenewalAcknowledgementOptions) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	runBoundRenewalAcknowledgement(t, newCompanionFixture(t, factory), options)
}

// BoundRenewalAcknowledgementOptions states what a backend's acknowledgement
// carries beyond its unbound acknowledgement's reply.
type BoundRenewalAcknowledgementOptions struct {
	// HydratesAssignee requires the reply to carry the task's assignee, as
	// the PostgreSQL acknowledgement's full order read does.
	HydratesAssignee bool
	// Acknowledger is the store the renewals run on, over the same data as
	// the fixture's backend, such as a store with one pool connection. Nil
	// uses the fixture's backend.
	Acknowledger store.Store
}

// runCompanionClaimCallerBinding proves that renewal, release, and plan
// revision judge the caller against the order the command reads under its
// lock or transaction (component-mcp-protocol v48 invariant 8). Each call
// keeps the order's session and run:<owner> claimant, as a claim replaced
// between the service's admission and the store command would. Another
// connection of the same owner, a person on a Companion's claim, and a
// Companion on a person's claim are each refused, and the claim, its lease,
// and its task stay unchanged. The claim's own holder still renews it.
func runCompanionClaimCallerBinding(t *testing.T, f companionFixture) {
	st, base := f.Backend, f.Context
	owner := f.operator
	claimant := core.TaskRunClaimantID(owner)
	input := store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}}
	first := f.create(t, "Binding first", input)
	second := f.create(t, "Binding second", input)
	firstActor := store.WithActor(base, core.CompanionActor(first.ID, owner, ""))
	secondActor := store.WithActor(base, core.CompanionActor(second.ID, owner, ""))
	person := f.as(owner)

	companionOrder := newAggregateOrder(t, f.Fixture)
	companionClaim, err := ClaimWorkOrder(base, st, companionOrder.ID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: "binding-shared", ClientToken: "binding-companion-token",
		Lease: time.Hour, ExecutionTimeout: time.Hour, CompanionID: first.ID, OwnerUserID: owner})
	requireOK(t, err)
	if companionClaim.CompanionID != first.ID || companionClaim.ClaimantID != claimant {
		t.Fatalf("companion claim attribution = %q %q", companionClaim.CompanionID, companionClaim.ClaimantID)
	}
	personOrder := newAggregateOrder(t, f.Fixture)
	personClaim, err := ClaimWorkOrder(base, st, personOrder.ID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: "binding-person", ClientToken: "binding-person-token",
		Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: owner})
	requireOK(t, err)
	if personClaim.CompanionID != "" {
		t.Fatalf("person claim attribution = %q", personClaim.CompanionID)
	}

	renew := func(ctx context.Context, order core.WorkOrder) error {
		_, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdRenew, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			return st.RenewWorkerClaimCommand(ctx, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}, 2*time.Hour)
		})
		return err
	}
	release := func(ctx context.Context, order core.WorkOrder) error {
		_, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdRelease, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			return st.ReleaseWorkerClaimCommand(ctx, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID},
				core.WorkOrderRelease{SessionID: order.SessionID, Reason: "binding release", Outcome: core.WorkOrderOutcomeReleased, Cause: core.WorkOrderReleaseCauseOperatorAction})
		})
		return err
	}
	revise := func(ctx context.Context, order core.WorkOrder) error {
		_, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdRequestPlanRevision, func(lease taskops.TaskLease) (store.PlanRevisionRequestResult, error) {
			return st.RequestPlanRevisionCommand(ctx, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}, "The plan names a file that does not exist.")
		})
		return err
	}
	unchanged := func(t *testing.T, label string, before core.WorkOrder) {
		t.Helper()
		after, err := st.GetWorkOrder(base, before.ID)
		requireOK(t, err)
		if after.State != core.WorkOrderClaimed || after.SessionID != before.SessionID || after.ClaimantID != before.ClaimantID || after.CompanionID != before.CompanionID ||
			after.AttemptID != before.AttemptID || !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) {
			t.Fatalf("%s changed the claim: before=%s/%s/%s/%v after=%s/%s/%s/%v", label, before.State, before.SessionID, before.CompanionID, before.LeaseExpiresAt,
				after.State, after.SessionID, after.CompanionID, after.LeaseExpiresAt)
		}
		task, err := st.GetTask(base, before.TaskID)
		requireOK(t, err)
		if task.State == core.TaskAwaiting {
			t.Fatalf("%s started a plan revision", label)
		}
	}
	for _, command := range []struct {
		name string
		run  func(context.Context, core.WorkOrder) error
	}{{"renewal", renew}, {"release", release}, {"plan revision", revise}} {
		for _, c := range []struct {
			name  string
			ctx   context.Context
			order core.WorkOrder
		}{
			{"another connection of the same owner", secondActor, companionClaim},
			{"a person on a Companion's claim", person, companionClaim},
			{"a Companion on a person's claim", firstActor, personClaim},
		} {
			before, err := st.GetWorkOrder(base, c.order.ID)
			requireOK(t, err)
			if err := command.run(c.ctx, c.order); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
				t.Fatalf("%s by %s: err=%v, want ErrWorkOrderClaimUnauthorized", command.name, c.name, err)
			}
			unchanged(t, command.name+" by "+c.name, before)
		}
	}
	// Each claim's own holder still renews it.
	if err := renew(firstActor, companionClaim); err != nil {
		t.Fatalf("the Companion renewing its own claim: %v", err)
	}
	if err := renew(person, personClaim); err != nil {
		t.Fatalf("the person renewing their own claim: %v", err)
	}
}

// companionLateAct is one claim-bound store write that judged its caller
// only before the write until the store checked it under its lock.
type companionLateAct struct {
	name  string
	order func(t *testing.T) core.WorkOrder
	run   func(ctx context.Context, order core.WorkOrder) error
}

// runCompanionLateClaimActs proves that a progress report, a usage report, a
// plan submission, an implementation submission, a review verdict, a risk
// rating, and a self-reported transcript judge the caller against the order
// the store reads under its lock or transaction (component-mcp-protocol v48
// invariant 8). A call admitted for one connection's claim runs after that
// claim was released, recovered, and reclaimed by another connection of the
// same owner under the same session, and it fails and leaves the replacement
// claim, its attribution, attempt, lease, progress, usage, and transcript
// unchanged. A person on a Companion's claim and a Companion on a person's
// claim fail the same way. The live Companion holder and a person on their
// own claim still perform every act.
func runCompanionLateClaimActs(t *testing.T, f companionFixture) {
	st, base := f.Backend, f.Context
	owner := f.operator
	claimant := core.TaskRunClaimantID(owner)
	var stages []string
	for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageReview, core.StageRisk} {
		stages = append(stages, store.CompanionStageName(stage))
	}
	input := store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: stages}
	first := f.create(t, "Late acts first", input)
	second := f.create(t, "Late acts second", input)
	firstActor := store.WithActor(base, core.CompanionActor(first.ID, owner, ""))
	secondActor := store.WithActor(base, core.CompanionActor(second.ID, owner, ""))
	person := f.as(owner)
	sequence := 0
	claim := func(t *testing.T, order core.WorkOrder, session string, connection *store.IssuedCompanionConnection) core.WorkOrder {
		t.Helper()
		sequence++
		request := core.WorkOrderClaim{ClaimantID: claimant, SessionID: session, ClientToken: fmt.Sprintf("late-act-token-%d", sequence),
			Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: owner}
		if connection != nil {
			request.CompanionID = connection.ID
		}
		claimed, err := ClaimWorkOrder(base, st, order.ID, request)
		requireOK(t, err)
		return claimed
	}
	transcriptOf := func(t *testing.T, jobID string) core.Transcript {
		t.Helper()
		transcript, err := st.GetTranscript(base, jobID)
		if err != nil {
			return core.Transcript{}
		}
		return transcript
	}
	bind := func(ctx context.Context, order core.WorkOrder) context.Context {
		return store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: order.ClaimantID})
	}
	acts := []companionLateAct{
		{"progress report", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			order.Progress = "late progress from " + store.ActorFromContext(ctx).ID
			return UpdateWorkOrder(ctx, st, order)
		}},
		{"usage report", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			order.TokensIn, order.TokensOut, order.UsageReported = 911, 922, true
			return UpdateWorkOrder(ctx, st, order)
		}},
		{"plan submission", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture, core.StageSpec) }, func(ctx context.Context, order core.WorkOrder) error {
			order.State = core.WorkOrderCompleted
			return UpdateWorkOrder(ctx, st, order, core.WorkOrderCmdSubmitSpec)
		}},
		{"implementation submission", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			order.State, order.HeadSHA = core.WorkOrderSubmitted, "late-act-head"
			_, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
				return st.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
			})
			return err
		}},
		{"review verdict", func(t *testing.T) core.WorkOrder {
			task := newAggregateTask(t, f.Fixture, core.StageReview)
			jobs, orders := reviewRound(task.ID, 1)
			requireOK(t, CreateReviewRound(base, st, task.ID, jobs, orders))
			return orders[0]
		}, func(ctx context.Context, order core.WorkOrder) error {
			return taskops.New(st).AcceptReviewDecision(ctx, core.ReviewDecision{TaskID: order.TaskID, JobID: order.JobID, ReviewWorkOrderID: order.ID,
				ReviewRound: order.ReviewRound, ReviewSeat: order.ReviewSeat, ClaimSession: order.SessionID, Verdict: "approve", ReasonCode: "verified",
				Summary: "late verdict fixture", PolicyVersion: 1, MaxBounces: 5})
		}},
		{"risk rating", func(t *testing.T) core.WorkOrder {
			return companionRiskOrder(t, f.Fixture, newCompanionRiskTask(t, f.Fixture))
		}, func(ctx context.Context, order core.WorkOrder) error {
			_, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
				return st.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: order.ID,
					Claim: core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID, WorkerID: order.WorkerID}, Tier: riskpolicy.TierLow, Reason: "late rating fixture"})
			})
			return err
		}},
		{"bound artifact write", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			actor := store.ActorFromContext(ctx).ID
			_, err := st.CreateArtifact(bind(ctx, order), core.Artifact{Workspace: f.Workspace, Name: "late-" + order.ID + ".txt", ContentType: "text/plain",
				Role: core.ArtifactRoleGeneratedAudit, TaskID: order.TaskID}, []byte("late artifact from "+actor+" for "+order.ID))
			return err
		}},
		{"bound job update", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			jobs, err := st.ListJobs(base, order.TaskID)
			if err != nil {
				return err
			}
			for _, job := range jobs {
				if job.ID == order.JobID {
					job.TokensIn, job.TokensOut = 911, 922
					return st.UpdateJob(bind(ctx, order), job)
				}
			}
			return fmt.Errorf("job %s not found", order.JobID)
		}},
		{"bound event", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			return st.AppendEvent(bind(ctx, order), core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.progress_reported",
				Payload: core.JSONPayload(map[string]any{"work_order_id": order.ID, "message": "late"})})
		}},
		{"bound renewal", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			bound := bind(ctx, order)
			_, err := taskops.ExecuteWorkOrder(bound, st, order.TaskID, core.WorkOrderCmdRenew, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				return st.RenewWorkerClaimCommand(bound, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}, 2*time.Hour)
			})
			return err
		}},
		{"transcript upload", func(t *testing.T) core.WorkOrder { return newAggregateOrder(t, f.Fixture) }, func(ctx context.Context, order core.WorkOrder) error {
			claimed := store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: order.ClaimantID})
			return st.UpsertTranscript(claimed, core.Transcript{JobID: order.JobID, URI: "artifact://late-" + store.ActorFromContext(ctx).ID,
				RedactionStats: core.RedactionStats{Exact: 7}, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)})
		}},
	}
	for _, act := range acts {
		t.Run(act.name, func(t *testing.T) {
			refused := func(t *testing.T, label string, ctx context.Context, admitted core.WorkOrder) {
				t.Helper()
				// The current holder keeps a transcript the late call must
				// not replace.
				holder := firstActor
				current, err := st.GetWorkOrder(base, admitted.ID)
				requireOK(t, err)
				switch {
				case current.CompanionID == second.ID:
					holder = secondActor
				case current.CompanionID == "":
					holder = person
				}
				replacement := core.Transcript{JobID: current.JobID, URI: "artifact://replacement-" + current.ID, RedactionStats: core.RedactionStats{Exact: 3, Pattern: 2},
					CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
				requireOK(t, st.UpsertTranscript(store.WithClaimBinding(holder, store.ClaimBinding{WorkOrderID: current.ID, SessionID: current.SessionID, ClaimantID: current.ClaimantID}), replacement))
				before, err := st.GetWorkOrder(base, admitted.ID)
				requireOK(t, err)
				eventsBefore, jobsBefore, artifactsBefore := companionActEffects(t, f.Fixture, before.TaskID)
				if err := act.run(ctx, admitted); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
					t.Fatalf("%s: err=%v, want ErrWorkOrderClaimUnauthorized", label, err)
				}
				if events, jobs, artifacts := companionActEffects(t, f.Fixture, before.TaskID); events != eventsBefore || jobs != jobsBefore || artifacts != artifactsBefore {
					t.Fatalf("%s wrote: events %d→%d, jobs %q→%q, artifacts %q→%q", label, eventsBefore, events, jobsBefore, jobs, artifactsBefore, artifacts)
				}
				after, err := st.GetWorkOrder(base, admitted.ID)
				requireOK(t, err)
				if after.State != before.State || after.SessionID != before.SessionID || after.ClaimantID != before.ClaimantID || after.CompanionID != before.CompanionID ||
					after.AttemptID != before.AttemptID || !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) || after.Progress != before.Progress ||
					after.TokensIn != before.TokensIn || after.TokensOut != before.TokensOut || after.UsageReported != before.UsageReported || after.HeadSHA != before.HeadSHA {
					t.Fatalf("%s changed the claim:\nbefore=%+v\nafter=%+v", label, before, after)
				}
				if kept := transcriptOf(t, before.JobID); kept.URI != replacement.URI || kept.RedactionStats != replacement.RedactionStats {
					t.Fatalf("%s replaced the transcript: %+v, want %+v", label, kept, replacement)
				}
			}

			// A call admitted for the first connection's claim runs after
			// release, recovery, and a reclaim by another connection of the
			// same owner under the same session.
			order := act.order(t)
			admitted := claim(t, order, "late-act-shared", &first)
			_, err := ReleaseWorkerClaim(base, st, order.ID, "worker", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "late act released", Outcome: core.WorkOrderOutcomeReleased})
			requireOK(t, err)
			_, err = RecoverWorkOrder(base, st, order.ID, "late-act-recover-"+order.ID, time.Hour)
			requireOK(t, err)
			replacement := claim(t, order, "late-act-shared", &second)
			if replacement.SessionID != admitted.SessionID || replacement.ClaimantID != admitted.ClaimantID || replacement.CompanionID != second.ID {
				t.Fatalf("replacement claim = %s/%s/%s", replacement.SessionID, replacement.ClaimantID, replacement.CompanionID)
			}
			refused(t, "a late call from another connection of the same owner", firstActor, admitted)

			// A person on a Companion's claim and a Companion on a person's
			// claim are refused.
			companionOrder := claim(t, act.order(t), "late-act-companion", &first)
			refused(t, "a person on a Companion's claim", person, companionOrder)
			personOrder := claim(t, act.order(t), "late-act-person", nil)
			refused(t, "a Companion on a person's claim", firstActor, personOrder)

			// The live Companion holder and a person on their own claim keep
			// the act.
			if err := act.run(firstActor, claim(t, act.order(t), "late-act-holder", &first)); err != nil {
				t.Fatalf("the live Companion holder: %v", err)
			}
			if err := act.run(person, claim(t, act.order(t), "late-act-own", nil)); err != nil {
				t.Fatalf("a person on their own claim: %v", err)
			}
		})
	}
}

// companionActEffects reads what a refused claim act must leave unchanged:
// the task's event count, its jobs, and its artifacts.
func companionActEffects(t *testing.T, x Fixture, taskID string) (int, string, string) {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	jobs, err := x.Backend.ListJobs(x.Context, taskID)
	requireOK(t, err)
	artifacts, err := x.Backend.ListArtifactsForLineage(x.Context, []core.LineageNode{{Type: core.LineageTask, ID: taskID}})
	requireOK(t, err)
	var jobText, artifactText strings.Builder
	for _, job := range jobs {
		fmt.Fprintf(&jobText, "%s:%s:%d:%d;", job.ID, job.State, job.TokensIn, job.TokensOut)
	}
	for _, artifact := range artifacts {
		fmt.Fprintf(&artifactText, "%s:%s;", artifact.ID, artifact.Role)
	}
	return len(events), jobText.String(), artifactText.String()
}

// runCompanionBoundSubmittedActs proves that a bound order update of a
// submitted order (a progress report) and a bound renewal's submitted
// acknowledgement judge the caller on the row the store reads under its
// lock, though updateRequiresClaim is false for a submitted order
// (component-mcp-protocol v48 invariant 8). Another connection of the same
// owner with the same session, a person on a Companion's submitted order,
// and a Companion on a person's submitted order are refused, and the order,
// events, and jobs stay unchanged. The holder and a person on their own
// order keep both acts.
func runCompanionBoundSubmittedActs(t *testing.T, f companionFixture) {
	st, base := f.Backend, f.Context
	owner := f.operator
	claimant := core.TaskRunClaimantID(owner)
	input := store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}}
	first := f.create(t, "Submitted first", input)
	second := f.create(t, "Submitted second", input)
	firstActor := store.WithActor(base, core.CompanionActor(first.ID, owner, ""))
	secondActor := store.WithActor(base, core.CompanionActor(second.ID, owner, ""))
	person := f.as(owner)
	sequence := 0
	submitted := func(t *testing.T, connection *store.IssuedCompanionConnection) core.WorkOrder {
		t.Helper()
		sequence++
		order := newAggregateOrder(t, f.Fixture)
		request := core.WorkOrderClaim{ClaimantID: claimant, SessionID: fmt.Sprintf("submitted-%d", sequence), ClientToken: fmt.Sprintf("submitted-token-%d", sequence),
			Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: owner}
		if connection != nil {
			request.CompanionID = connection.ID
		}
		claimed, err := ClaimWorkOrder(base, st, order.ID, request)
		requireOK(t, err)
		claimed.State, claimed.HeadSHA = core.WorkOrderSubmitted, "submitted-head"
		_, err = taskops.ExecuteWorkOrder(base, st, claimed.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
			return st.SubmitImplementationCommand(base, lease, store.ImplementationSubmission{Order: claimed, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
		})
		requireOK(t, err)
		current, err := st.GetWorkOrder(base, order.ID)
		requireOK(t, err)
		if current.State != core.WorkOrderSubmitted {
			t.Fatalf("fixture order state = %s", current.State)
		}
		return current
	}
	bind := func(ctx context.Context, order core.WorkOrder) context.Context {
		return store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: order.ClaimantID})
	}
	acts := []struct {
		name string
		run  func(context.Context, core.WorkOrder) error
	}{
		{"bound submitted progress", func(ctx context.Context, order core.WorkOrder) error {
			order.Progress = "late progress from " + store.ActorFromContext(ctx).ID
			return UpdateWorkOrder(bind(ctx, order), st, order)
		}},
		{"bound renewal acknowledgement", func(ctx context.Context, order core.WorkOrder) error {
			bound := bind(ctx, order)
			acknowledged, err := taskops.ExecuteWorkOrder(bound, st, order.TaskID, core.WorkOrderCmdRenew, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				return st.RenewWorkerClaimCommand(bound, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}, time.Hour)
			})
			if err == nil && (acknowledged.ID != order.ID || acknowledged.State != core.WorkOrderSubmitted || acknowledged.CompanionID != order.CompanionID) {
				return fmt.Errorf("acknowledgement returned %s/%s/%q", acknowledged.ID, acknowledged.State, acknowledged.CompanionID)
			}
			return err
		}},
	}
	for _, act := range acts {
		t.Run(act.name, func(t *testing.T) {
			for _, c := range []struct {
				name       string
				ctx        context.Context
				connection *store.IssuedCompanionConnection
			}{
				{"another connection of the same owner", secondActor, &first},
				{"a person on a Companion's order", person, &first},
				{"a Companion on a person's order", firstActor, nil},
			} {
				order := submitted(t, c.connection)
				events, jobs, artifacts := companionActEffects(t, f.Fixture, order.TaskID)
				if err := act.run(c.ctx, order); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
					t.Fatalf("%s: err=%v, want ErrWorkOrderClaimUnauthorized", c.name, err)
				}
				after, err := st.GetWorkOrder(base, order.ID)
				requireOK(t, err)
				if after.State != order.State || after.Progress != order.Progress || after.CompanionID != order.CompanionID || after.SessionID != order.SessionID || after.AttemptID != order.AttemptID {
					t.Fatalf("%s changed the order: before=%+v after=%+v", c.name, order, after)
				}
				if e, j, a := companionActEffects(t, f.Fixture, order.TaskID); e != events || j != jobs || a != artifacts {
					t.Fatalf("%s wrote: events %d→%d jobs %q→%q artifacts %q→%q", c.name, events, e, jobs, j, artifacts, a)
				}
			}
			if err := act.run(firstActor, submitted(t, &first)); err != nil {
				t.Fatalf("the Companion holder: %v", err)
			}
			if err := act.run(person, submitted(t, nil)); err != nil {
				t.Fatalf("a person on their own order: %v", err)
			}
		})
	}
}

// runCompanionClaimWaitsForTaskLock proves that a claim is serialized with
// the task side-effect lock on every backend, as plan and implementation
// submission rely on (component-mcp-protocol v48 invariant 8): a claim from
// an independent context waits while the lock is held and succeeds once it
// is released. On the memory stores, a claim made with the lock holder's own
// context reuses the lock without deadlock.
func runCompanionClaimWaitsForTaskLock(t *testing.T, f companionFixture) {
	st, base := f.Backend, f.Context
	owner := f.operator
	connection := f.create(t, "Lock waiter", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	claim := func(ctx context.Context, order core.WorkOrder, session string) error {
		_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(owner), SessionID: session, ClientToken: session + "-token",
			Lease: time.Hour, ExecutionTimeout: time.Hour, CompanionID: connection.ID, OwnerUserID: owner})
		return err
	}
	order := newAggregateOrder(t, f.Fixture)
	locked, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		held <- st.WithTaskSideEffectLock(base, order.TaskID, func(context.Context) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	claimed := make(chan error, 1)
	go func() { claimed <- claim(base, order, "lock-waiter") }()
	select {
	case err := <-claimed:
		close(release)
		t.Fatalf("the claim finished while the task lock was held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	requireOK(t, <-held)
	select {
	case err := <-claimed:
		requireOK(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the claim did not finish after the task lock was released")
	}

	// Nested ownership is the memory stores' rule: their claim reuses a lock
	// the caller's context already owns, on the volatile store under test
	// and on the plain memory store. The SQL stores' claim runs its own
	// transaction and never runs under a held side-effect lock.
	if !strings.HasPrefix(fmt.Sprintf("%T", st), "*store.") {
		return
	}
	nestedClaim := func(t *testing.T, backend store.Store, order core.WorkOrder, run func(context.Context) error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- backend.WithTaskSideEffectLock(base, order.TaskID, run)
		}()
		select {
		case err := <-done:
			requireOK(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("a claim with the lock holder's context deadlocked")
		}
	}
	nested := newAggregateOrder(t, f.Fixture)
	nestedClaim(t, st, nested, func(lockedCtx context.Context) error { return claim(lockedCtx, nested, "lock-owner") })

	// A claim whose request is cancelled while it waits for the lock claims
	// nothing once the lock is released.
	cancelledOrder := newAggregateOrder(t, f.Fixture)
	waitLocked, waitRelease, waitHeld := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		waitHeld <- st.WithTaskSideEffectLock(base, cancelledOrder.TaskID, func(context.Context) error {
			close(waitLocked)
			<-waitRelease
			return nil
		})
	}()
	<-waitLocked
	waiting, cancelWaiting := context.WithCancel(base)
	cancelledClaim := make(chan error, 1)
	go func() { cancelledClaim <- claim(waiting, cancelledOrder, "lock-cancelled") }()
	time.Sleep(100 * time.Millisecond)
	cancelWaiting()
	close(waitRelease)
	requireOK(t, <-waitHeld)
	select {
	case err := <-cancelledClaim:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a claim cancelled while it waited: err=%v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a cancelled claim did not finish after the task lock was released")
	}
	if current, err := st.GetWorkOrder(base, cancelledOrder.ID); err != nil || current.State != core.WorkOrderQueued || current.SessionID != "" {
		t.Fatalf("a cancelled claim wrote the order: state=%s session=%q err=%v", current.State, current.SessionID, err)
	}

	plain := store.NewMemory()
	task := core.Task{ID: fixtureTaskID(), Workspace: f.Workspace, Repo: "conveyor", Title: "Plain memory lock", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, plain.CreateTask(base, task))
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	requireOK(t, plain.CreateJob(base, job))
	plainOrder := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: time.Now().UTC(), QueueDeadline: time.Now().UTC().Add(time.Hour)}
	requireOK(t, CreateWorkOrder(base, plain, plainOrder))
	nestedClaim(t, plain, plainOrder, func(lockedCtx context.Context) error {
		_, err := ClaimWorkOrder(lockedCtx, plain, plainOrder.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(owner), SessionID: "plain-lock-owner", ClientToken: "plain-lock-owner-token",
			Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: owner})
		return err
	})
}

// runBoundRenewalAcknowledgement proves that a bound renewal of a submitted
// order answers within a bounded time with the full order, judged on the row
// it returns (component-mcp-protocol v48 invariant 8): a person's own order
// and the Companion holder's order each return their state, session,
// claimant, Companion attribution, attempt, head, and both snapshots, and
// the same assignee as the backend's unbound acknowledgement, which the
// options can require. Another connection of the same owner, a person on a
// Companion's order, and a Companion on a person's order are refused.
func runBoundRenewalAcknowledgement(t *testing.T, f companionFixture, options BoundRenewalAcknowledgementOptions) {
	st, base := f.Backend, f.Context
	owner := f.operator
	claimant := core.TaskRunClaimantID(owner)
	input := store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}}
	first := f.create(t, "Acknowledgement first", input)
	second := f.create(t, "Acknowledgement second", input)
	firstActor := store.WithActor(base, core.CompanionActor(first.ID, owner, ""))
	secondActor := store.WithActor(base, core.CompanionActor(second.ID, owner, ""))
	person := f.as(owner)
	governance := ClaimSessionGovernance()
	sequence := 0
	submitted := func(t *testing.T, connection *store.IssuedCompanionConnection) core.WorkOrder {
		t.Helper()
		sequence++
		// The implement order carries both authority snapshots from its
		// creation, as dispatch pins them.
		task := newAggregateTask(t, f.Fixture, core.StageImplement)
		job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA,
			QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt,
			ServedRequirementSnapshot: ClaimSessionRequirements(), GovernanceSnapshot: &governance}
		created, err := CreateStageWorkOrder(base, st, job, order)
		requireOK(t, err)
		if !created {
			t.Fatal("acknowledgement order was not created")
		}
		request := core.WorkOrderClaim{ClaimantID: claimant, SessionID: fmt.Sprintf("acknowledged-%d", sequence), ClientToken: fmt.Sprintf("acknowledged-token-%d", sequence),
			Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: owner}
		if connection != nil {
			request.CompanionID = connection.ID
		}
		claimed, err := ClaimWorkOrder(base, st, order.ID, request)
		requireOK(t, err)
		_, err = taskops.New(st).SetAssignee(f.ctx, order.TaskID, owner)
		requireOK(t, err)
		claimed.State, claimed.HeadSHA = core.WorkOrderSubmitted, "acknowledged-head"
		_, err = taskops.ExecuteWorkOrder(base, st, claimed.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
			return st.SubmitImplementationCommand(base, lease, store.ImplementationSubmission{Order: claimed, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
		})
		requireOK(t, err)
		current, err := st.GetWorkOrder(base, order.ID)
		requireOK(t, err)
		if current.State != core.WorkOrderSubmitted || current.Assignee == nil || current.Assignee.UserID != owner || current.ServedRequirementSnapshot == nil || current.GovernanceSnapshot == nil {
			t.Fatalf("fixture order = %s assignee=%v requirements=%v governance=%v", current.State, current.Assignee, current.ServedRequirementSnapshot != nil, current.GovernanceSnapshot != nil)
		}
		return current
	}
	acknowledger := options.Acknowledger
	if acknowledger == nil {
		acknowledger = st
	}
	renew := func(ctx context.Context, order core.WorkOrder) (core.WorkOrder, error) {
		bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return taskops.ExecuteWorkOrder(bounded, acknowledger, order.TaskID, core.WorkOrderCmdRenew, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			return acknowledger.RenewWorkerClaimCommand(bounded, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}, time.Hour)
		})
	}
	acknowledge := func(ctx context.Context, order core.WorkOrder) (core.WorkOrder, error) {
		return renew(store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: order.ClaimantID}), order)
	}
	for _, c := range []struct {
		name       string
		ctx        context.Context
		connection *store.IssuedCompanionConnection
	}{
		{"a person on their own order", person, nil},
		{"the Companion holder", firstActor, &first},
	} {
		t.Run(c.name, func(t *testing.T) {
			order := submitted(t, c.connection)
			reply, err := acknowledge(c.ctx, order)
			if err != nil {
				t.Fatalf("acknowledgement: %v", err)
			}
			if reply.ID != order.ID || reply.State != core.WorkOrderSubmitted || reply.SessionID != order.SessionID || reply.ClaimantID != order.ClaimantID ||
				reply.CompanionID != order.CompanionID || reply.AttemptID != order.AttemptID || reply.HeadSHA != order.HeadSHA {
				t.Fatalf("acknowledgement = %s/%s/%s/%s/%q/%s/%s, want %s/%s/%s/%s/%q/%s/%s", reply.ID, reply.State, reply.SessionID, reply.ClaimantID, reply.CompanionID, reply.AttemptID, reply.HeadSHA,
					order.ID, order.State, order.SessionID, order.ClaimantID, order.CompanionID, order.AttemptID, order.HeadSHA)
			}
			unbound, err := renew(base, order)
			requireOK(t, err)
			if (reply.Assignee == nil) != (unbound.Assignee == nil) || (reply.Assignee != nil && reply.Assignee.UserID != unbound.Assignee.UserID) {
				t.Fatalf("acknowledgement assignee = %v, unbound acknowledgement = %v", reply.Assignee, unbound.Assignee)
			}
			if options.HydratesAssignee && (reply.Assignee == nil || reply.Assignee.UserID != owner) {
				t.Fatalf("acknowledgement assignee = %v, want %s", reply.Assignee, owner)
			}
			// The reply carries neither snapshot, whole or in part, and names
			// the pin by its digest. The stored order keeps both unchanged.
			if reply.ServedRequirementSnapshot != nil || reply.GovernanceSnapshot != nil || reply.GovernanceSnapshotDigest != order.GovernanceSnapshotDigest {
				t.Fatalf("acknowledgement carries snapshots or another digest: %d bytes, digest %q, want none and %q", encodedSnapshotBytes([]core.WorkOrder{reply}), reply.GovernanceSnapshotDigest, order.GovernanceSnapshotDigest)
			}
			stored, err := f.Backend.GetWorkOrder(base, order.ID)
			requireOK(t, err)
			requireSameJSON(t, "stored requirements after the acknowledgement", stored.ServedRequirementSnapshot, order.ServedRequirementSnapshot)
			requireSameJSON(t, "stored governance after the acknowledgement", stored.GovernanceSnapshot, order.GovernanceSnapshot)
			if stored.GovernanceSnapshot == nil || !stored.LeaseExpiresAt.Equal(order.LeaseExpiresAt) {
				t.Fatalf("the acknowledgement changed the stored order: pin=%t lease %s, want %s", stored.GovernanceSnapshot != nil, stored.LeaseExpiresAt, order.LeaseExpiresAt)
			}
		})
	}
	for _, c := range []struct {
		name       string
		ctx        context.Context
		connection *store.IssuedCompanionConnection
	}{
		{"another connection of the same owner", secondActor, &first},
		{"a person on a Companion's order", person, &first},
		{"a Companion on a person's order", firstActor, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			order := submitted(t, c.connection)
			if reply, err := acknowledge(c.ctx, order); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
				t.Fatalf("acknowledgement = %s err=%v, want ErrWorkOrderClaimUnauthorized", reply.ID, err)
			}
		})
	}
}

// newCompanionRiskTask files a running implement task whose frozen policy
// records risk, so the store creates risk orders for it.
func newCompanionRiskTask(t *testing.T, x Fixture) core.Task {
	t.Helper()
	record := riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
		State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &record,
		StageTimeouts: config.PolicyStageTimeouts{Spec: "30m", Implement: "4h", Verify: "1h", Review: "1h"}}
	requireOK(t, x.Backend.CreateTask(x.Context, task))
	return task
}

// newCompanionRiskImplementOrder creates the risk task's implement order.
func newCompanionRiskImplementOrder(t *testing.T, x Fixture, task core.Task) core.WorkOrder {
	t.Helper()
	id := core.NewTaskID()
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}))
	now := time.Now().UTC()
	order := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageImplement, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	requireOK(t, CreateWorkOrder(x.Context, x.Backend, order))
	return order
}

// companionRiskOrder creates a head risk order on a task whose policy
// records risk.
func companionRiskOrder(t *testing.T, x Fixture, task core.Task) core.WorkOrder {
	t.Helper()
	type created struct {
		order core.WorkOrder
		made  bool
	}
	out, err := taskops.ExecuteWorkOrder(x.Context, x.Backend, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (created, error) {
		order, made, err := x.Backend.CreateRiskOrderCommand(x.Context, lease, store.RiskOrderCreateRequest{TaskID: task.ID,
			Subject: core.RiskOrderSubject{HeadSHA: "head-" + task.ID, BaseSHA: "base-" + task.ID}, ChangedPaths: []string{"a.go"}})
		return created{order, made}, err
	})
	requireOK(t, err)
	if !out.made {
		t.Fatalf("risk order for %s was not created", task.ID)
	}
	return out.order
}

// runCompanionAssignment proves the Companion connection assignee on every
// backend (component-task-lifecycle invariant 26; component-companions
// invariants 2, 3, and 10; component-work-orders invariant 10; DEC-173(4)):
// the claim rule table, the assignment rule, the events and reads, renewal
// after a reassignment, the two commit orders of an assignment and a revoke,
// and the live reservation facts.
func runCompanionAssignment(t *testing.T, f companionFixture) {
	st, ctx := f.Backend, f.Context
	plane := taskops.New(st)
	session := 0
	nextSession := func(prefix string) string {
		session++
		return fmt.Sprintf("%s-%d", prefix, session)
	}
	memberClaim := func(userID string) core.WorkOrderClaim {
		id := nextSession("assignment-member")
		return core.WorkOrderClaim{ClaimantID: "worker", SessionID: id, ClientToken: id + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour, OwnerUserID: userID}
	}
	connectionClaim := func(connection store.IssuedCompanionConnection) core.WorkOrderClaim {
		id := nextSession("assignment-companion")
		return core.WorkOrderClaim{ClaimantID: "worker", SessionID: id, ClientToken: id + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour,
			CompanionID: connection.ID, OwnerUserID: connection.OwnerUserID}
	}
	assign := func(t *testing.T, taskID, userID, companionID string) {
		t.Helper()
		_, err := plane.SetAssignee(f.ctx, taskID, userID, companionID)
		requireOK(t, err)
	}
	assignmentEvents := func(t *testing.T, taskID string) []core.Event {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		var out []core.Event
		for _, event := range events {
			if strings.HasPrefix(event.Kind, "task.assignee.") {
				out = append(out, event)
			}
		}
		return out
	}
	payloadOf := func(t *testing.T, event core.Event) map[string]any {
		t.Helper()
		var payload map[string]any
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		return payload
	}
	claimWork := []core.Capability{core.CapabilityClaimWork}
	memberA := f.member(t, f.Workspace, "assignee-a", core.WorkspaceRoleExecutor)
	memberB := f.member(t, f.Workspace, "assignee-b", core.WorkspaceRoleExecutor)
	connectionC := f.create(t, "Assignee C", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
	connectionD := f.create(t, "Assignee D", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})

	t.Run("ClaimMatrix", func(t *testing.T) {
		// A and B are members, O is the operator who owns C and D, and C and
		// D are connections that allow implement. "in" is implement, which
		// both connections allow; "out" is spec (the plan stage), which
		// neither allows.
		type outcome string
		const (
			yes    outcome = "Yes"
			member outcome = "Member"
			other  outcome = "Other"
			stage  outcome = "Stage"
			both   outcome = "Both"
		)
		ids := map[string]string{"A": memberA, "B": memberB, "O": f.operator, "C": connectionC.ID, "D": connectionD.ID}
		connections := map[string]store.IssuedCompanionConnection{"C": connectionC, "D": connectionD}
		expect := func(assignee, caller, at string) outcome {
			_, callerIsConnection := connections[caller]
			_, assigneeIsConnection := connections[assignee]
			switch {
			case callerIsConnection:
				otherTask := assignee != "none" && assignee != caller
				switch {
				case at == "out" && otherTask:
					return both
				case at == "out":
					return stage
				case otherTask:
					return other
				}
				return yes
			case assignee == "none" || assignee == caller:
				return yes
			case assigneeIsConnection && at == "out":
				return yes
			}
			return member
		}
		for _, assignee := range []string{"none", "A", "O", "C", "D"} {
			for _, caller := range []string{"A", "B", "O", "C", "D"} {
				for _, at := range []string{"in", "out"} {
					t.Run(assignee+"/"+caller+"/"+at, func(t *testing.T) {
						orderStage := core.StageImplement
						if at == "out" {
							orderStage = core.StageSpec
						}
						order := newAggregateOrder(t, f.Fixture, orderStage)
						switch assignee {
						case "none":
						case "C", "D":
							assign(t, order.TaskID, "", ids[assignee])
						default:
							assign(t, order.TaskID, ids[assignee], "")
						}
						var claim core.WorkOrderClaim
						if connection, ok := connections[caller]; ok {
							claim = connectionClaim(connection)
						} else {
							claim = memberClaim(ids[caller])
						}
						claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
						want := expect(assignee, caller, at)
						switch want {
						case yes:
							requireOK(t, err)
							if claimed.State != core.WorkOrderClaimed || claimed.CompanionID != claim.CompanionID || (claim.CompanionID != "" && claimed.OwnerUserID != claim.OwnerUserID) {
								t.Fatalf("attribution state=%s companion=%q owner=%q", claimed.State, claimed.CompanionID, claimed.OwnerUserID)
							}
							return
						case member:
							if err == nil || errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(err.Error(), "is assigned to "+ids[assignee]) {
								t.Fatalf("member refusal = %v", err)
							}
						case other:
							if !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(err.Error(), "is assigned to "+ids[assignee]) {
								t.Fatalf("other-assignee refusal = %v", err)
							}
						case stage, both:
							if !errors.Is(err, store.ErrCompanionClaimRefused) || store.RefusalCode(err) != store.RefusalCompanionStageDenied || !strings.Contains(store.RefusalCauseText(err), "allowed stages") {
								t.Fatalf("stage refusal = %v", err)
							}
						}
						stored, getErr := st.GetWorkOrder(ctx, order.ID)
						requireOK(t, getErr)
						if stored.State != core.WorkOrderQueued || stored.SessionID != "" {
							t.Fatalf("a refused claim wrote the order: %+v", stored)
						}
					})
				}
			}
		}
		// The allowlists vary independently: on a task assigned to a
		// connection that does not allow the stage, another connection
		// that allows it is still refused, and a member is admitted.
		reviewOnly := f.create(t, "Assignee review only", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"review"}})
		order := newAggregateOrder(t, f.Fixture, core.StageImplement)
		assign(t, order.TaskID, "", reviewOnly.ID)
		_, err := ClaimWorkOrder(ctx, st, order.ID, connectionClaim(connectionD))
		if !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(err.Error(), reviewOnly.ID) {
			t.Fatalf("a connection that allows the stage on another connection's task = %v", err)
		}
		_, err = ClaimWorkOrder(ctx, st, order.ID, connectionClaim(reviewOnly))
		if !errors.Is(err, store.ErrCompanionClaimRefused) || store.RefusalCode(err) != store.RefusalCompanionStageDenied || !strings.Contains(store.RefusalCauseText(err), "allowed stages") {
			t.Fatalf("the assigned connection outside its stages = %v", err)
		}
		_, err = ClaimWorkOrder(ctx, st, order.ID, memberClaim(memberA))
		requireOK(t, err)
	})

	t.Run("AssignmentMatrix", func(t *testing.T) {
		order := newAggregateOrder(t, f.Fixture)
		taskID := order.TaskID
		otherWorkspace := f.otherWorkspace(t, "assignment")
		foreign, err := st.CreateCompanionConnection(store.WithWorkspace(f.ctx, otherWorkspace), otherWorkspace, store.CompanionConnectionInput{Name: "Foreign assignee", OwnerUserID: f.operator, Capabilities: claimWork, AllowedStages: []string{"implement"}})
		requireOK(t, err)
		revoked := f.create(t, "Assignee revoked", store.CompanionConnectionInput{Capabilities: claimWork})
		_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, revoked.ID)
		requireOK(t, err)
		noGrant := f.create(t, "Assignee forum only", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}})
		emptyStages := f.create(t, "Assignee empty stages", store.CompanionConnectionInput{Capabilities: claimWork})
		viewer := f.member(t, f.Workspace, "assignee-viewer", core.WorkspaceRoleViewer)
		for _, c := range []struct {
			name        string
			userID      string
			companionID string
			want        error
			assigned    string
			event       bool
		}{
			{"none to member", memberA, "", nil, memberA, true},
			{"member to connection", "", connectionC.ID, nil, connectionC.ID, true},
			{"same connection", "", " " + connectionC.ID + " ", nil, connectionC.ID, false},
			{"connection to connection", "", connectionD.ID, nil, connectionD.ID, true},
			{"connection to member", memberB, "", nil, memberB, true},
			{"clear a member", "", "", nil, "", true},
			{"clear an empty task", "", "", nil, "", false},
			{"none to connection", "", connectionC.ID, nil, connectionC.ID, true},
			{"clear a connection", "", "", nil, "", true},
			{"empty allowed stages", "", emptyStages.ID, nil, emptyStages.ID, true},
			{"missing connection", "", "cmp_000000000000000000000000", store.ErrAssigneeCompanionNotFound, emptyStages.ID, false},
			{"foreign connection", "", foreign.ID, store.ErrAssigneeCompanionNotFound, emptyStages.ID, false},
			{"revoked connection", "", revoked.ID, store.ErrAssigneeCompanionRevoked, emptyStages.ID, false},
			{"connection without claim_work", "", noGrant.ID, store.ErrAssigneeLacksCapability, emptyStages.ID, false},
			{"member without claim_work", viewer, "", store.ErrAssigneeLacksCapability, emptyStages.ID, false},
			{"not a member", "usr_not_a_member", "", store.ErrAssigneeNotMember, emptyStages.ID, false},
			{"both arms", memberA, connectionC.ID, store.ErrAssigneeAmbiguous, emptyStages.ID, false},
		} {
			before := len(assignmentEvents(t, taskID))
			beforeTask, err := st.GetTask(ctx, taskID)
			requireOK(t, err)
			_, err = plane.SetAssignee(f.ctx, taskID, c.userID, c.companionID)
			if c.want != nil {
				if !errors.Is(err, c.want) {
					t.Fatalf("%s: err=%v, want %v", c.name, err, c.want)
				}
			} else {
				requireOK(t, err)
			}
			task, err := st.GetTask(ctx, taskID)
			requireOK(t, err)
			if got := task.Assignee.AssigneeID(); got != c.assigned {
				t.Fatalf("%s: assignee %q, want %q", c.name, got, c.assigned)
			}
			events := assignmentEvents(t, taskID)
			if wrote := len(events) > before; wrote != c.event || len(events) > before+1 {
				t.Fatalf("%s: events %d -> %d, want one new event %v", c.name, before, len(events), c.event)
			}
			if !c.event && (task.State != beforeTask.State || !task.Assignee.SameIdentity(beforeTask.Assignee)) {
				t.Fatalf("%s: a refused or unchanged assignment changed the task", c.name)
			}
		}
	})

	t.Run("RenewalAfterReassignment", func(t *testing.T) {
		// The holder renews while the task is its own. Once the task moves to a
		// person or to another connection, the renewal is refused and changes
		// neither the order nor the events.
		for _, c := range []struct{ name, userID, companionID string }{
			{"to a member", memberA, ""},
			{"to another connection", "", connectionD.ID},
		} {
			order := newAggregateOrder(t, f.Fixture, core.StageImplement)
			assign(t, order.TaskID, "", connectionC.ID)
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, connectionClaim(connectionC))
			requireOK(t, err)
			renewed, err := RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
			requireOK(t, err)
			if !renewed.LeaseExpiresAt.After(claimed.LeaseExpiresAt) {
				t.Fatalf("%s: the holder's renewal left lease %s", c.name, renewed.LeaseExpiresAt)
			}
			assign(t, order.TaskID, c.userID, c.companionID)
			before, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			eventsBefore, err := st.ListEvents(ctx, order.TaskID)
			requireOK(t, err)
			_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 3*time.Minute)
			if !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(err.Error(), "is assigned to "+c.userID+c.companionID) {
				t.Fatalf("%s: renewal = %v, want the assignment refusal", c.name, err)
			}
			after, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			eventsAfter, err := st.ListEvents(ctx, order.TaskID)
			requireOK(t, err)
			requireSameJSON(t, c.name+" order after the refused renewal", after, before)
			requireSameJSON(t, c.name+" events after the refused renewal", eventsAfter, eventsBefore)
		}
	})

	t.Run("AssignmentReads", func(t *testing.T) {
		renamed := f.create(t, "Assignee before rename", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		first := newAggregateOrder(t, f.Fixture)
		second := newAggregateOrder(t, f.Fixture)
		third := newAggregateOrder(t, f.Fixture)
		queue := func(t *testing.T) []string {
			t.Helper()
			orders, err := st.ListWorkOrders(ctx)
			requireOK(t, err)
			var out []string
			for _, order := range orders {
				if order.State == core.WorkOrderQueued && (order.ID == first.ID || order.ID == second.ID || order.ID == third.ID) {
					out = append(out, order.ID+"@"+order.QueueEnteredAt.UTC().Format(time.RFC3339Nano))
				}
			}
			return out
		}
		queueBefore := queue(t)
		assign(t, second.TaskID, memberA, "")
		assign(t, second.TaskID, "", renamed.ID)
		assign(t, third.TaskID, "", renamed.ID)
		if got := queue(t); strings.Join(got, ",") != strings.Join(queueBefore, ",") {
			t.Fatalf("assignment moved the queue: %v, want %v", got, queueBefore)
		}
		events := assignmentEvents(t, second.TaskID)
		if len(events) != 2 || events[1].Kind != "task.assignee.set" {
			t.Fatalf("a cross-kind change wrote %+v", events)
		}
		memberPayload, connectionPayload := payloadOf(t, events[0]), payloadOf(t, events[1])
		if len(memberPayload) != 1 || memberPayload["assignee_user_id"] != memberA {
			t.Fatalf("member set payload = %v", memberPayload)
		}
		if len(connectionPayload) != 2 || connectionPayload["assignee_companion_id"] != renamed.ID || connectionPayload["assignee_companion_name"] != "Assignee before rename" {
			t.Fatalf("connection set payload = %v", connectionPayload)
		}
		if events[1].ActorID != store.UserActorID(f.operator) || events[1].ActorRole != core.ActorUser {
			t.Fatalf("assignment actor = %s/%s", events[1].ActorID, events[1].ActorRole)
		}
		name := "Assignee after rename"
		_, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, renamed.ID, store.CompanionConnectionUpdate{Name: &name})
		requireOK(t, err)
		task, err := st.GetTask(ctx, second.TaskID)
		requireOK(t, err)
		if task.Assignee.CompanionID != renamed.ID || task.Assignee.Name != name || task.Assignee.UserID != "" || task.Assignee.Email != "" {
			t.Fatalf("renamed task assignee = %+v", task.Assignee)
		}
		order, err := st.GetWorkOrder(ctx, second.ID)
		requireOK(t, err)
		if order.Assignee == nil || order.Assignee.CompanionID != renamed.ID || order.Assignee.Name != name {
			t.Fatalf("order assignee = %+v", order.Assignee)
		}
		listed, err := st.ListWorkOrders(ctx)
		requireOK(t, err)
		listedThird := false
		for _, listedOrder := range listed {
			if listedOrder.ID != third.ID {
				continue
			}
			listedThird = true
			if listedOrder.Assignee == nil || listedOrder.Assignee.CompanionID != renamed.ID || listedOrder.Assignee.Name != name {
				t.Fatalf("listed order assignee = %+v, want %s named %q", listedOrder.Assignee, renamed.ID, name)
			}
		}
		if !listedThird {
			t.Fatalf("the order list lacks order %s of the task assigned to the renamed connection", third.ID)
		}
		taskMap, err := st.ListTaskMap(ctx, store.TaskMapQuery{})
		requireOK(t, err)
		mapped := false
		for _, open := range taskMap.OpenTasks {
			if open.ID == second.TaskID {
				mapped = open.Assignee != nil && open.Assignee.CompanionID == renamed.ID && open.Assignee.Name == name
			}
		}
		if !mapped {
			t.Fatalf("the task map lacks the renamed connection assignee")
		}
		if payload := payloadOf(t, assignmentEvents(t, second.TaskID)[1]); payload["assignee_companion_name"] != "Assignee before rename" {
			t.Fatalf("a rename rewrote the set event: %v", payload)
		}
		filtered, err := st.ListTasksFiltered(ctx, store.TaskFilter{Assignee: renamed.ID})
		requireOK(t, err)
		if len(filtered) != 2 || filtered[0].Assignee.Name != name {
			t.Fatalf("filter by connection = %+v", filtered)
		}
		unassigned, err := st.ListTasksFiltered(ctx, store.TaskFilter{Assignee: "unassigned"})
		requireOK(t, err)
		for _, unassignedTask := range unassigned {
			if unassignedTask.Assignee != nil || unassignedTask.ID == second.TaskID || unassignedTask.ID == third.TaskID {
				t.Fatalf("unassigned filter holds %s assigned to %+v", unassignedTask.ID, unassignedTask.Assignee)
			}
		}
		page, err := st.ListTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: store.TaskFilter{Assignee: renamed.ID}, Limit: 1})
		requireOK(t, err)
		if page.Total != 2 || len(page.Tasks) != 1 || page.Tasks[0].Assignee.CompanionID != renamed.ID {
			t.Fatalf("paged connection filter = %+v", page)
		}
		attention, err := st.ListCallerAttentionTaskPage(ctx, store.CallerAttentionQuery{UserID: renamed.ID, Limit: 10})
		requireOK(t, err)
		if len(attention.Tasks) != 0 {
			t.Fatalf("a connection ID read personal attention: %+v", attention.Tasks)
		}
		// A clear and a reassignment record the name at that moment; a
		// revoke changes neither event.
		assign(t, second.TaskID, "", "")
		assign(t, second.TaskID, "", renamed.ID)
		events = assignmentEvents(t, second.TaskID)
		if len(events) != 4 || len(payloadOf(t, events[2])) != 1 || payloadOf(t, events[2])["assignee_user_id"] != "" || payloadOf(t, events[3])["assignee_companion_name"] != name {
			t.Fatalf("clear and reassignment events = %+v", events)
		}
		_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, renamed.ID)
		requireOK(t, err)
		reread := assignmentEvents(t, second.TaskID)
		if payloadOf(t, reread[1])["assignee_companion_name"] != "Assignee before rename" || payloadOf(t, reread[3])["assignee_companion_name"] != name {
			t.Fatalf("a revoke rewrote the set events: %+v", reread)
		}
	})

	t.Run("AssignmentRenewal", func(t *testing.T) {
		order := newAggregateOrder(t, f.Fixture)
		assign(t, order.TaskID, "", connectionC.ID)
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, connectionClaim(connectionC))
		requireOK(t, err)
		_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
		requireOK(t, err)
		for _, replacement := range []struct{ userID, companionID string }{{"", connectionD.ID}, {memberA, ""}} {
			assign(t, order.TaskID, replacement.userID, replacement.companionID)
			before, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			_, err = RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 3*time.Minute)
			if !errors.Is(err, store.ErrCompanionClaimRefused) {
				t.Fatalf("renewal after reassignment to %v: err=%v", replacement, err)
			}
			after, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			if !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) {
				t.Fatalf("a refused renewal moved the lease")
			}
			assign(t, order.TaskID, "", connectionC.ID)
		}
		// A member's renewal is unchanged by a later assignment.
		memberOrder := newAggregateOrder(t, f.Fixture)
		memberClaimed, err := ClaimWorkOrder(ctx, st, memberOrder.ID, memberClaim(memberA))
		requireOK(t, err)
		assign(t, memberOrder.TaskID, "", connectionC.ID)
		_, err = RenewWorkerClaim(ctx, st, memberOrder.ID, "worker", memberClaimed.SessionID, 2*time.Minute)
		requireOK(t, err)
	})

	t.Run("AssignmentRevokeRace", func(t *testing.T) {
		// Revoke first: the locked connection read refuses the assignment.
		revokedFirst := f.create(t, "Race revoked first", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		_, err := st.RevokeCompanionConnection(f.ctx, f.Workspace, revokedFirst.ID)
		requireOK(t, err)
		if _, err = plane.SetAssignee(f.ctx, order.TaskID, "", revokedFirst.ID); !errors.Is(err, store.ErrAssigneeCompanionRevoked) {
			t.Fatalf("assignment after revoke: err=%v", err)
		}
		if task, err := st.GetTask(ctx, order.TaskID); err != nil || task.Assignee != nil || len(assignmentEvents(t, order.TaskID)) != 0 {
			t.Fatalf("a refused assignment wrote %+v, %v", task.Assignee, err)
		}
		// Assignment first: the revoke clears the assignment in its own
		// transaction, with one task.assignee.cleared that names the
		// connection and the revoking operator (component-companions
		// invariant 10).
		assignedFirst := f.create(t, "Race assigned first", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		assign(t, order.TaskID, "", assignedFirst.ID)
		_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, assignedFirst.ID)
		requireOK(t, err)
		task, err := st.GetTask(ctx, order.TaskID)
		requireOK(t, err)
		if task.Assignee != nil {
			t.Fatalf("an assignment that committed first stays after the revoke: %+v", task.Assignee)
		}
		events := assignmentEvents(t, order.TaskID)
		if len(events) != 2 || events[0].Kind != "task.assignee.set" {
			t.Fatalf("assignment-first events = %+v, want the set then one clear", events)
		}
		requireCascadeClear(t, "the revoke of an assigned connection", events[1], assignedFirst.ID, "Race assigned first", f.operator)
		// Concurrently, either the assignment commits before the revoke and
		// the revoke clears it once, or the revoke commits first and refuses
		// it. No other result and no deadlock is accepted.
		for attempt := range 4 {
			racing := f.create(t, fmt.Sprintf("Race concurrent %d", attempt), store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
			raced := newAggregateOrder(t, f.Fixture)
			var assignErr, revokeErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); _, assignErr = plane.SetAssignee(f.ctx, raced.TaskID, "", racing.ID) }()
				go func() { defer wg.Done(); _, revokeErr = st.RevokeCompanionConnection(f.ctx, f.Workspace, racing.ID) }()
				wg.Wait()
			}()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("attempt %d: assignment and revoke did not finish", attempt)
			}
			requireOK(t, revokeErr)
			task, err := st.GetTask(ctx, raced.TaskID)
			requireOK(t, err)
			switch {
			case assignErr == nil:
				events := assignmentEvents(t, raced.TaskID)
				if task.Assignee != nil || len(events) != 2 || events[0].Kind != "task.assignee.set" {
					t.Fatalf("attempt %d: a committed assignment = %+v with events %+v, want it cleared once", attempt, task.Assignee, events)
				}
				requireCascadeClear(t, fmt.Sprintf("attempt %d: the clear of a committed assignment", attempt), events[1], racing.ID, racing.Name, f.operator)
			case errors.Is(assignErr, store.ErrAssigneeCompanionRevoked):
				if task.Assignee != nil || len(assignmentEvents(t, raced.TaskID)) != 0 {
					t.Fatalf("attempt %d: a refused assignment wrote %+v", attempt, task.Assignee)
				}
			default:
				t.Fatalf("attempt %d: assignment err=%v", attempt, assignErr)
			}
		}
	})

	// raceBounded runs two acts at once and fails when they do not both
	// finish in time, so a lock cycle fails the test instead of hanging it.
	raceBounded := func(t *testing.T, what string, first, second func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); first() }()
			go func() { defer wg.Done(); second() }()
			wg.Wait()
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not finish", what)
		}
	}
	// eventIndex is the position of the first event of kind in the task's
	// events, or -1.
	eventIndex := func(t *testing.T, taskID, kind, jobID string) int {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		for i, event := range events {
			if event.Kind == kind && (jobID == "" || event.JobID == jobID) {
				return i
			}
		}
		return -1
	}

	t.Run("AssignmentClaimRace", func(t *testing.T) {
		// An assignment of a task to a connection races a member's claim and
		// another connection's claim of its implement order, which the
		// connection allows. Each claim either commits before the
		// assignment, so its claim event precedes the set event and a
		// Companion renewal after it is refused, or is refused by the
		// assignment. No claim commits after an assignment it did not see.
		for attempt := range 4 {
			for _, caller := range []string{"member", "connection"} {
				order := newAggregateOrder(t, f.Fixture)
				var claim core.WorkOrderClaim
				if caller == "member" {
					claim = memberClaim(memberA)
				} else {
					claim = connectionClaim(connectionD)
				}
				var claimed core.WorkOrder
				var claimErr, assignErr error
				raceBounded(t, fmt.Sprintf("attempt %d %s", attempt, caller), func() {
					claimed, claimErr = ClaimWorkOrder(ctx, st, order.ID, claim)
				}, func() {
					_, assignErr = plane.SetAssignee(f.ctx, order.TaskID, "", connectionC.ID)
				})
				requireOK(t, assignErr)
				setAt := eventIndex(t, order.TaskID, "task.assignee.set", "")
				if claimErr != nil {
					if !strings.Contains(claimErr.Error(), "is assigned to "+connectionC.ID) {
						t.Fatalf("attempt %d %s: refusal = %v", attempt, caller, claimErr)
					}
					stored, err := st.GetWorkOrder(ctx, order.ID)
					requireOK(t, err)
					if stored.State != core.WorkOrderQueued || stored.SessionID != "" {
						t.Fatalf("attempt %d %s: a refused claim wrote the order", attempt, caller)
					}
					continue
				}
				claimAt := eventIndex(t, order.TaskID, "work_order.claimed", order.JobID)
				if claimAt < 0 || setAt < 0 || claimAt > setAt {
					t.Fatalf("attempt %d %s: an accepted claim (event %d) did not precede the assignment (event %d)", attempt, caller, claimAt, setAt)
				}
				if caller == "connection" {
					_, err := RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
					if !errors.Is(err, store.ErrCompanionClaimRefused) {
						t.Fatalf("attempt %d: a renewal after the assignment = %v", attempt, err)
					}
				}
			}
		}
	})

	// editObservation is how long a claim, holding its connection read at
	// the owner-read hook, watches for a concurrent edit of that connection
	// to finish. A correct store makes the edit wait for the claim, so the
	// window always runs out; it orders nothing and only detects an edit that
	// committed while the claim held the read.
	const editObservation = 300 * time.Millisecond
	// watchedClaim claims order with claim under the owner-read hook. At the
	// hook it records whether edit had already returned, then, when start is
	// set, starts edit itself so the claim's read comes first, and watches
	// for edit to return while the claim still holds its read. It returns
	// the claim's result and the two observations once both acts finished.
	watchedClaim := func(t *testing.T, what string, order core.WorkOrder, claim core.WorkOrderClaim, edit func() error, startFromHook bool) (core.WorkOrder, error, bool, bool) {
		t.Helper()
		editDone := make(chan struct{})
		var editErr error
		runEdit := func() { defer close(editDone); editErr = edit() }
		var once sync.Once
		var doneAtRead, doneDuringHold bool
		hooked := store.WithCompanionClaimTestHook(ctx, func(stage string) error {
			if stage != store.CompanionHookOwnerRead {
				return nil
			}
			once.Do(func() {
				select {
				case <-editDone:
					doneAtRead = true
					return
				default:
				}
				if startFromHook {
					go runEdit()
				}
				select {
				case <-editDone:
					doneDuringHold = true
				case <-time.After(editObservation):
				}
			})
			return nil
		})
		var claimed core.WorkOrder
		var claimErr error
		if startFromHook {
			finished := make(chan struct{})
			go func() { defer close(finished); claimed, claimErr = ClaimWorkOrder(hooked, st, order.ID, claim) }()
			select {
			case <-finished:
			case <-time.After(30 * time.Second):
				t.Fatalf("%s: the claim did not finish", what)
			}
		} else {
			raceBounded(t, what, func() { claimed, claimErr = ClaimWorkOrder(hooked, st, order.ID, claim) }, runEdit)
		}
		select {
		case <-editDone:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the edit did not finish", what)
		}
		requireOK(t, editErr)
		return claimed, claimErr, doneAtRead, doneDuringHold
	}

	t.Run("StageEditClaimRace", func(t *testing.T) {
		// An edit of the assigned connection's allowed_stages races a claim
		// of the task's implement order on every store, and both acts finish
		// within the bound. The member's claim is refused while the
		// connection still reserves implement and admitted once the edit
		// removing it committed; the admission is itself the order evidence,
		// because before the edit the connection reserves implement. The
		// connection's own claim is admitted only from the stages it read
		// before the edit, and then the edit waits for the claim: at the
		// claim's eligibility read the edit has not returned, and it does not
		// return while the claim holds that read. Otherwise the edit took
		// effect first and the claim is refused by its stages. A forced order
		// of each kind proves both serial outcomes.
		removeImplement := func(connection store.IssuedCompanionConnection) func() error {
			return func() error {
				stages := []string{"review"}
				_, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, connection.ID, store.CompanionConnectionUpdate{AllowedStages: &stages})
				return err
			}
		}
		requireUnwritten := func(t *testing.T, what string, order core.WorkOrder) {
			t.Helper()
			stored, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			if stored.State != core.WorkOrderQueued || stored.SessionID != "" {
				t.Fatalf("%s: a refused claim wrote the order", what)
			}
		}
		requireAdmittedBeforeEdit := func(t *testing.T, what string, order, claimed core.WorkOrder, doneAtRead, doneDuringHold bool) {
			t.Helper()
			if doneAtRead || doneDuringHold {
				t.Fatalf("%s: the claim was admitted, but the edit returned before its read (%v) or while it held the read (%v)", what, doneAtRead, doneDuringHold)
			}
			if claimed.State != core.WorkOrderClaimed || claimed.CompanionID == "" {
				t.Fatalf("%s: claim = %+v", what, claimed)
			}
			_, err := RenewWorkerClaim(ctx, st, order.ID, "worker", claimed.SessionID, 2*time.Minute)
			if !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(store.RefusalCauseText(err), "allowed stages") {
				t.Fatalf("%s: a renewal after the edit = %v", what, err)
			}
		}
		for attempt := range 4 {
			// The member's claim against the edit.
			edited := f.create(t, fmt.Sprintf("Stage race member %d", attempt), store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
			order := newAggregateOrder(t, f.Fixture)
			assign(t, order.TaskID, "", edited.ID)
			var claimed core.WorkOrder
			var claimErr, editErr error
			raceBounded(t, fmt.Sprintf("attempt %d member", attempt), func() {
				claimed, claimErr = ClaimWorkOrder(ctx, st, order.ID, memberClaim(memberA))
			}, func() { editErr = removeImplement(edited)() })
			requireOK(t, editErr)
			if claimErr != nil {
				if !strings.Contains(claimErr.Error(), "is assigned to "+edited.ID) {
					t.Fatalf("attempt %d member: refusal = %v", attempt, claimErr)
				}
				requireUnwritten(t, fmt.Sprintf("attempt %d member", attempt), order)
				// After the edit the member is always admitted.
				_, err := ClaimWorkOrder(ctx, st, order.ID, memberClaim(memberA))
				requireOK(t, err)
			} else if claimed.State != core.WorkOrderClaimed || claimed.CompanionID != "" {
				t.Fatalf("attempt %d member: claim = %+v", attempt, claimed)
			}

			// The connection's own claim against the edit, raced freely.
			edited = f.create(t, fmt.Sprintf("Stage race connection %d", attempt), store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
			order = newAggregateOrder(t, f.Fixture)
			assign(t, order.TaskID, "", edited.ID)
			what := fmt.Sprintf("attempt %d connection", attempt)
			claimed, claimErr, doneAtRead, doneDuringHold := watchedClaim(t, what, order, connectionClaim(edited), removeImplement(edited), false)
			if claimErr != nil {
				if !errors.Is(claimErr, store.ErrCompanionClaimRefused) || !strings.Contains(store.RefusalCauseText(claimErr), "allowed stages") {
					t.Fatalf("%s: refusal = %v", what, claimErr)
				}
				requireUnwritten(t, what, order)
			} else {
				requireAdmittedBeforeEdit(t, what, order, claimed, doneAtRead, doneDuringHold)
			}
		}

		// Forced order, claim first: the edit starts only once the claim
		// holds its eligibility read, and it waits for the claim to commit.
		edited := f.create(t, "Stage race claim first", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		assign(t, order.TaskID, "", edited.ID)
		claimed, claimErr, doneAtRead, doneDuringHold := watchedClaim(t, "claim first", order, connectionClaim(edited), removeImplement(edited), true)
		requireOK(t, claimErr)
		requireAdmittedBeforeEdit(t, "claim first", order, claimed, doneAtRead, doneDuringHold)

		// Forced order, edit first: the edit committed before the claim, so
		// the claim is refused by its stages and writes nothing.
		edited = f.create(t, "Stage race edit first", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		order = newAggregateOrder(t, f.Fixture)
		assign(t, order.TaskID, "", edited.ID)
		requireOK(t, removeImplement(edited)())
		if _, err := ClaimWorkOrder(ctx, st, order.ID, connectionClaim(edited)); !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(store.RefusalCauseText(err), "allowed stages") {
			t.Fatalf("edit first: claim = %v", err)
		}
		requireUnwritten(t, "edit first", order)
	})

	t.Run("AssignmentStageEditRace", func(t *testing.T) {
		// An assignment of a task to a connection races an edit that renames
		// the connection and removes implement from its allowed_stages, on
		// every store, and both acts finish within the bound. The set event
		// names the connection as the assignment's locked read saw it, so it
		// identifies which serial order happened: the old name when the
		// assignment committed first, the new name when the edit did. Either
		// way the final reservation is the edited connection: the task reads
		// the new name and stages, and a member's claim of the implement
		// order is admitted. Each forced order proves its serial outcome.
		setName := func(t *testing.T, taskID string) string {
			t.Helper()
			var set []core.Event
			for _, event := range assignmentEvents(t, taskID) {
				if event.Kind == "task.assignee.set" {
					set = append(set, event)
				}
			}
			if len(set) != 1 {
				t.Fatalf("task %s holds %d set events, want 1", taskID, len(set))
			}
			name, _ := payloadOf(t, set[0])["assignee_companion_name"].(string)
			return name
		}
		requireFinalReservation := func(t *testing.T, what string, order core.WorkOrder, connection store.IssuedCompanionConnection, newName string) {
			t.Helper()
			task, err := st.GetTask(ctx, order.TaskID)
			requireOK(t, err)
			if a := task.Assignee; a == nil || a.CompanionID != connection.ID || a.Name != newName || strings.Join(a.CompanionStages, ",") != "review" {
				t.Fatalf("%s: final reservation = %+v", what, task.Assignee)
			}
			if _, err := ClaimWorkOrder(ctx, st, order.ID, memberClaim(memberA)); err != nil {
				t.Fatalf("%s: a member's claim outside the final stages = %v", what, err)
			}
		}
		edit := func(connection store.IssuedCompanionConnection, newName string) func() error {
			return func() error {
				stages := []string{"review"}
				_, err := st.UpdateCompanionConnection(f.ctx, f.Workspace, connection.ID, store.CompanionConnectionUpdate{Name: &newName, AllowedStages: &stages})
				return err
			}
		}
		for attempt := range 4 {
			oldName, newName := fmt.Sprintf("Assignment race %d", attempt), fmt.Sprintf("Assignment race %d edited", attempt)
			connection := f.create(t, oldName, store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
			order := newAggregateOrder(t, f.Fixture)
			var assignErr, editErr error
			raceBounded(t, fmt.Sprintf("attempt %d", attempt), func() {
				_, assignErr = plane.SetAssignee(f.ctx, order.TaskID, "", connection.ID)
			}, func() { editErr = edit(connection, newName)() })
			requireOK(t, assignErr)
			requireOK(t, editErr)
			if got := setName(t, order.TaskID); got != oldName && got != newName {
				t.Fatalf("attempt %d: the set event names %q, want %q or %q", attempt, got, oldName, newName)
			}
			requireFinalReservation(t, fmt.Sprintf("attempt %d", attempt), order, connection, newName)
		}
		// Forced order, assignment first.
		connection := f.create(t, "Assignment first", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		order := newAggregateOrder(t, f.Fixture)
		assign(t, order.TaskID, "", connection.ID)
		requireOK(t, edit(connection, "Assignment first edited")())
		if got := setName(t, order.TaskID); got != "Assignment first" {
			t.Fatalf("assignment first: the set event names %q", got)
		}
		requireFinalReservation(t, "assignment first", order, connection, "Assignment first edited")
		// Forced order, edit first.
		connection = f.create(t, "Edit first", store.CompanionConnectionInput{Capabilities: claimWork, AllowedStages: []string{"implement"}})
		order = newAggregateOrder(t, f.Fixture)
		requireOK(t, edit(connection, "Edit first edited")())
		assign(t, order.TaskID, "", connection.ID)
		if got := setName(t, order.TaskID); got != "Edit first edited" {
			t.Fatalf("edit first: the set event names %q", got)
		}
		requireFinalReservation(t, "edit first", order, connection, "Edit first edited")
	})

	t.Run("ReservationRead", func(t *testing.T) {
		owner := f.member(t, f.Workspace, "reservation-owner", core.WorkspaceRoleOperator)
		reserved := f.create(t, "Reservation", store.CompanionConnectionInput{OwnerUserID: owner, Capabilities: claimWork, AllowedStages: []string{"plan", "implement"}})
		order := newAggregateOrder(t, f.Fixture, core.StageImplement)
		assign(t, order.TaskID, "", reserved.ID)
		facts := func(t *testing.T) *core.TaskAssignee {
			t.Helper()
			task, err := st.GetTask(ctx, order.TaskID)
			requireOK(t, err)
			if task.Assignee.CompanionID != reserved.ID {
				t.Fatalf("assignee = %+v", task.Assignee)
			}
			return task.Assignee
		}
		if a := facts(t); a.CompanionUnavailable != "" || strings.Join(a.CompanionStages, ",") != "plan,implement" {
			t.Fatalf("live facts = %+v", a)
		}
		_, err := ClaimWorkOrder(ctx, st, order.ID, memberClaim(memberA))
		if err == nil || !strings.Contains(err.Error(), "is assigned to "+reserved.ID) {
			t.Fatalf("member claim inside the stages = %v", err)
		}
		stages := []string{"review"}
		_, err = st.UpdateCompanionConnection(f.ctx, f.Workspace, reserved.ID, store.CompanionConnectionUpdate{AllowedStages: &stages})
		requireOK(t, err)
		if a := facts(t); strings.Join(a.CompanionStages, ",") != "review" {
			t.Fatalf("facts after a stage edit = %+v", a)
		}
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, memberClaim(memberA))
		requireOK(t, err)
		_, err = ReleaseWorkerClaim(ctx, st, claimed.ID, "worker", core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
		// An owner who stops being an active operator leaves the
		// assignment and makes the connection unavailable; restoring the
		// owner makes it available again.
		f.grant(t, f.Workspace, owner, f.email(t, owner), core.WorkspaceRoleContributor)
		if a := facts(t); a.CompanionUnavailable == "" {
			t.Fatalf("facts after owner demotion = %+v", a)
		}
		f.grant(t, f.Workspace, owner, f.email(t, owner), core.WorkspaceRoleOperator)
		if a := facts(t); a.CompanionUnavailable != "" {
			t.Fatalf("facts after owner restoration = %+v", a)
		}
	})
}
