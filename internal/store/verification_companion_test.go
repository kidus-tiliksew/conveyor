package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The shared verification claim check matches the caller to the stored claim
// attribution. A Companion connection passes only on its own live claim, and
// only a person keeps the read of a submitted or completed order.
//
// case: req-companion-connections REQ-6
func TestVerifyVerificationClaimActorCases(t *testing.T) {
	now := time.Now().UTC()
	const owner, companion = "usr_owner", "cmp_one"
	task := core.Task{ID: "task-1", Workspace: "alpha"}
	claimed := func(companionID string) core.WorkOrder {
		return core.WorkOrder{ID: "task-1-verify-1", TaskID: "task-1", Stage: core.StageVerify, State: core.WorkOrderClaimed, AttemptID: "attempt-1", SessionID: "session",
			ClaimantID: core.TaskRunClaimantID(owner), CompanionID: companionID, ClientTokenHash: verificationHash([]byte("token")), LeaseExpiresAt: now.Add(time.Hour), ExecutionDeadline: now.Add(time.Hour)}
	}
	access := VerificationAccess{TaskID: "task-1", WorkOrderID: "task-1-verify-1", WorkOrderAttemptID: "attempt-1", ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID(owner), SessionID: "session"}}
	as := func(actor Actor) context.Context {
		return WithActor(WithWorkspace(t.Context(), "alpha"), actor)
	}
	person := as(Actor{ID: UserActorID(owner), Role: core.ActorUser})
	connection := as(core.CompanionActor(companion, owner, ""))
	sibling := as(core.CompanionActor("cmp_two", owner, ""))
	foreignOwner := as(core.CompanionActor(companion, "usr_other", ""))
	runner := as(Actor{ID: "verification-runner", Role: core.ActorSystem})
	with := func(order core.WorkOrder, change func(*core.WorkOrder)) core.WorkOrder {
		change(&order)
		return order
	}
	wrongToken := access
	wrongToken.ClientToken = "guess"
	wrongSession := access
	wrongSession.Claim.SessionID = "other"
	submitted := func(o *core.WorkOrder) { o.State = core.WorkOrderSubmitted }
	cases := []struct {
		name   string
		ctx    context.Context
		access VerificationAccess
		order  core.WorkOrder
		write  bool
		admit  bool
	}{
		{"connection on its own claim writes", connection, access, claimed(companion), true, true},
		{"connection on its own claim reads", connection, access, claimed(companion), false, true},
		{"connection on its own review claim reads", connection, access, with(claimed(companion), func(o *core.WorkOrder) { o.Stage = core.StageReview }), false, true},
		{"connection on its own review claim writes", connection, access, with(claimed(companion), func(o *core.WorkOrder) { o.Stage = core.StageReview }), true, false},
		{"connection with the wrong token", connection, wrongToken, claimed(companion), false, false},
		{"connection with the wrong session", connection, wrongSession, claimed(companion), false, false},
		{"sibling connection of the same owner", sibling, access, claimed(companion), false, false},
		{"connection whose owner differs", foreignOwner, access, claimed(companion), false, false},
		{"connection on a person's claim", connection, access, claimed(""), false, false},
		{"person on a connection's claim", person, access, claimed(companion), false, false},
		{"person on a connection's submitted claim", person, access, with(claimed(companion), submitted), false, false},
		{"connection on its own submitted claim", connection, access, with(claimed(companion), submitted), false, false},
		{"connection on its own completed claim", connection, access, with(claimed(companion), func(o *core.WorkOrder) { o.State = core.WorkOrderCompleted }), false, false},
		{"connection after its lease ran out", connection, access, with(claimed(companion), func(o *core.WorkOrder) { o.LeaseExpiresAt = now.Add(-time.Minute) }), false, false},
		{"connection after its deadline passed", connection, access, with(claimed(companion), func(o *core.WorkOrder) { o.ExecutionDeadline = now.Add(-time.Minute) }), false, false},
		{"connection in another workspace", WithWorkspace(connection, "beta"), access, claimed(companion), false, false},
		{"person on own claim writes", person, access, claimed(""), true, true},
		{"person reads own submitted claim", person, access, with(claimed(""), submitted), false, true},
		{"runner keeps its access", runner, access, claimed(""), true, true},
	}
	for _, tc := range cases {
		err := VerifyVerificationClaim(tc.ctx, tc.access, task, tc.order, tc.write, now)
		if tc.admit && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !tc.admit && !errors.Is(err, ErrVerificationAccess) {
			t.Errorf("%s: %v, want the access refusal", tc.name, err)
		}
	}
}
