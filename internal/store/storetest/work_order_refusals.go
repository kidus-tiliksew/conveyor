package storetest

import (
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runWorkOrderRefusals proves that every backend refuses the same cause of a
// claim, renewal, or release with the same code and the same text, and that
// a refused call keeps or loses the caller's claim as before
// (req-refusal-next-step AC-1.1 to AC-1.5; feature-refusal-next-step
// change 2). The expected texts are literal, so a backend that picks another
// cause or words it differently fails here.
func runWorkOrderRefusals(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	stopText := func(op, taskID string) string {
		return op + ` This agent must stop. There is no next step for this agent. Read get_task_status({"task_id":"` + taskID + `"}) to see what the task awaits.`
	}
	const (
		renewed  = "This call did not extend a lease."
		released = "This call did not release the order."
		granted  = "This call did not grant a claim."
	)
	require := func(t *testing.T, what string, err error, code, message, unchanged string, actor core.RefusalActor, tool string) *core.Refusal {
		t.Helper()
		var refusal *core.Refusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s: err = %v, want a typed refusal", what, err)
		}
		if refusal.Code != code || refusal.Message != message || refusal.Unchanged != unchanged {
			t.Fatalf("%s: refusal = %q %q %q, want %q %q %q", what, refusal.Code, refusal.Message, refusal.Unchanged, code, message, unchanged)
		}
		switch {
		case actor == "" && refusal.NextStep != nil:
			t.Fatalf("%s: step = %+v, want none", what, refusal.NextStep)
		case actor != "" && (refusal.NextStep == nil || refusal.NextStep.Actor != actor || refusal.NextStep.Tool != tool):
			t.Fatalf("%s: step = %+v, want actor %q and tool %q", what, refusal.NextStep, actor, tool)
		}
		return refusal
	}
	unchangedOrder := func(t *testing.T, what string, id string, before core.WorkOrder) {
		t.Helper()
		after, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		if after.State != before.State || after.SessionID != before.SessionID || !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) || after.AttemptID != before.AttemptID {
			t.Fatalf("%s changed the order: before %s/%s/%v after %s/%s/%v", what, before.State, before.SessionID, before.LeaseExpiresAt, after.State, after.SessionID, after.LeaseExpiresAt)
		}
	}
	take := func(id string) string {
		return `claim_work_order({"work_order_id":"` + id + `"}) then get_work_order({"work_order_id":"` + id + `"})`
	}
	runClaim := func(session string) core.WorkOrderClaim {
		return core.WorkOrderClaim{ClaimantID: "run:usr_refusal", SessionID: session, ClientToken: session + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour}
	}
	setOrder := func(t *testing.T, id string, edit func(*core.WorkOrder)) {
		t.Helper()
		order, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		edit(&order)
		requireOK(t, UpdateWorkOrder(ctx, st, order))
	}

	t.Run("LostClaimCauses", func(t *testing.T) {
		order := newAggregateOrder(t, x)
		_, err := ClaimWorkOrder(ctx, st, order.ID, runClaim("first"))
		requireOK(t, err)

		// A session that never held the order meets the live holder.
		before, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		_, err = RenewWorkerClaim(ctx, st, order.ID, "", "stranger", time.Minute)
		if !errors.Is(err, store.ErrWorkOrderClaimLost) {
			t.Fatalf("stranger renewal = %v, want the lost-claim error in the chain", err)
		}
		require(t, "stranger renewal", err, store.RefusalClaimReassigned, "Another session now holds the claim on work order "+order.ID+".", stopText(renewed, order.TaskID), "", "")
		unchangedOrder(t, "a refused renewal", order.ID, before)

		// The lease lapses and nobody else claims: the caller can take
		// the order again at once, through renewal and release alike.
		setOrder(t, order.ID, func(o *core.WorkOrder) { o.LeaseExpiresAt = time.Now().Add(-time.Second) })
		expired := "The lease on work order " + order.ID + " expired, and Conveyor returned the order to the queue. No other session holds it."
		_, err = RenewWorkerClaim(ctx, st, order.ID, "", "first", time.Minute)
		require(t, "expired renewal", err, store.RefusalLeaseExpired, expired, renewed, core.RefusalThisAgent, take(order.ID))
		_, err = ReleaseWorkerClaim(ctx, st, order.ID, "", core.WorkOrderRelease{SessionID: "first", Outcome: core.WorkOrderOutcomeReleased})
		if !errors.Is(err, store.ErrWorkOrderClaimLost) {
			t.Fatalf("expired release = %v, want the lost-claim error in the chain", err)
		}
		require(t, "expired release", err, store.RefusalLeaseExpired, expired, released, core.RefusalThisAgent, take(order.ID))
		stored, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		if stored.State != core.WorkOrderQueued || stored.SessionID != "" || !stored.Claimable {
			t.Fatalf("expired order = %s session %q claimable %v, want queued, free, and claimable", stored.State, stored.SessionID, stored.Claimable)
		}
		second, err := ClaimWorkOrder(ctx, st, order.ID, runClaim("second"))
		requireOK(t, err)

		// The first session now meets the second session's claim.
		_, err = RenewWorkerClaim(ctx, st, order.ID, "", "first", time.Minute)
		require(t, "reassigned renewal", err, store.RefusalClaimReassigned, "Another session now holds the claim on work order "+order.ID+".", stopText(renewed, order.TaskID), "", "")
		_, err = ReleaseWorkerClaim(ctx, st, order.ID, "", core.WorkOrderRelease{SessionID: "first", Outcome: core.WorkOrderOutcomeReleased})
		require(t, "reassigned release", err, store.RefusalClaimReassigned, "Another session now holds the claim on work order "+order.ID+".", stopText(released, order.TaskID), "", "")
		live, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		if live.State != core.WorkOrderClaimed || live.SessionID != "second" || live.AttemptID != second.AttemptID {
			t.Fatalf("a refused call touched the second claim: %+v", live)
		}

		// The execution deadline passes before the lease: the deadline is
		// the cause, and the order ends timed out on every backend.
		setOrder(t, order.ID, func(o *core.WorkOrder) { o.ExecutionDeadline = time.Now().Add(-time.Second) })
		_, err = ReleaseWorkerClaim(ctx, st, order.ID, "", core.WorkOrderRelease{SessionID: "second", Outcome: core.WorkOrderOutcomeReleased})
		require(t, "deadline release", err, store.RefusalExecutionDeadlinePassed,
			"The execution deadline of work order "+order.ID+" has passed, so this attempt has ended.", stopText(released, order.TaskID), "", "")
		timedOut, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		if timedOut.State != core.WorkOrderTimedOut {
			t.Fatalf("deadline order = %s, want timed_out", timedOut.State)
		}
		_, err = RenewWorkerClaim(ctx, st, order.ID, "", "second", time.Minute)
		require(t, "deadline renewal", err, store.RefusalExecutionDeadlinePassed,
			"The execution deadline of work order "+order.ID+" has passed, so this attempt has ended.", stopText(renewed, order.TaskID), "", "")
		_, err = ClaimWorkOrder(ctx, st, order.ID, runClaim("third"))
		require(t, "timed-out claim", err, store.RefusalExecutionDeadlinePassed,
			"The execution deadline of work order "+order.ID+" has passed, so this attempt has ended.", stopText(granted, order.TaskID), "", "")
		if !errors.Is(err, store.ErrWorkOrderTimedOut) {
			t.Fatalf("timed-out claim = %v, want ErrWorkOrderTimedOut in the chain", err)
		}

		// No claim at all, and no session at all.
		idle := newAggregateOrder(t, x)
		before, err = st.GetWorkOrder(ctx, idle.ID)
		requireOK(t, err)
		_, err = RenewWorkerClaim(ctx, st, idle.ID, "", "nobody", time.Minute)
		require(t, "unheld renewal", err, store.RefusalClaimNotHeld, "This session does not hold a claim on work order "+idle.ID+".", stopText(renewed, idle.TaskID), "", "")
		_, err = ReleaseWorkerClaim(ctx, st, idle.ID, "", core.WorkOrderRelease{SessionID: "nobody", Outcome: core.WorkOrderOutcomeReleased})
		require(t, "unheld release", err, store.RefusalClaimNotHeld, "This session does not hold a claim on work order "+idle.ID+".", stopText(released, idle.TaskID), "", "")
		_, err = RenewWorkerClaim(ctx, st, idle.ID, "", "", time.Minute)
		require(t, "empty-session renewal", err, store.RefusalSessionRequired, "The call has no session_id.", renewed, core.RefusalThisAgent, `renew_work_order({"work_order_id":"`+idle.ID+`"})`)
		unchangedOrder(t, "refused calls on an idle order", idle.ID, before)
	})

	t.Run("ClaimStops", func(t *testing.T) {
		release := func(t *testing.T, release core.WorkOrderRelease) core.WorkOrder {
			t.Helper()
			order := newAggregateOrder(t, x)
			_, err := ClaimWorkOrder(ctx, st, order.ID, runClaim("holder"))
			requireOK(t, err)
			release.SessionID = "holder"
			_, err = ReleaseWorkerClaim(ctx, st, order.ID, "", release)
			requireOK(t, err)
			stored, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			return stored
		}
		claimAfter := func(t *testing.T, order core.WorkOrder) error {
			t.Helper()
			_, err := ClaimWorkOrder(ctx, st, order.ID, runClaim("next"))
			unchangedOrder(t, "a refused claim", order.ID, order)
			return err
		}

		// A plain release before the clock has set the next recovery time
		// names the factory, gives no time, and names the status read.
		plain := release(t, core.WorkOrderRelease{Reason: "I stop here.", Outcome: core.WorkOrderOutcomeReleased})
		refusal := require(t, "plain release", claimAfter(t, plain), store.RefusalPlainReleaseWait,
			"An agent released work order "+plain.ID+", and Conveyor has not recovered it yet.", granted, core.RefusalFactory, "")
		if refusal.NextStep.After != nil || refusal.NextStep.Text != `Conveyor recovers the order after a short wait. Conveyor schedules the next try at its next check. Read get_task_status({"task_id":"`+plain.TaskID+`"}) to see the time.` {
			t.Fatalf("plain release step = %+v", refusal.NextStep)
		}

		checkpoint := release(t, core.WorkOrderRelease{Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Outcome: core.WorkOrderOutcomeReleased,
			Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Choose the merge order."}})
		require(t, "checkpoint release", claimAfter(t, checkpoint), store.RefusalOperatorCheckpoint,
			"Work order "+checkpoint.ID+" stopped at an operator checkpoint.", granted, core.RefusalOperator, "")

		conflict := release(t, core.WorkOrderRelease{Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Outcome: core.WorkOrderOutcomeReleased,
			Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Resolve the conflict.", Class: core.WorkOrderCheckpointClassAuthorityConflict,
				Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-work-orders", CitedVersion: 1}}}})
		require(t, "authority conflict release", claimAfter(t, conflict), store.RefusalAuthorityConflict,
			"Work order "+conflict.ID+" stopped at an authority conflict checkpoint.", granted, core.RefusalOperator, "")

		failed := release(t, core.WorkOrderRelease{Reason: "The child failed.", Outcome: core.WorkOrderOutcomeChildFailure, FailureDetail: "exit 1",
			InitialRetryDelay: time.Hour, MaximumRetryDelay: time.Hour, AutomaticRetryLimit: 3})
		refusal = require(t, "retry backoff", claimAfter(t, failed), store.RefusalRetryBackoff,
			"Work order "+failed.ID+" waits before its next retry.", granted, core.RefusalThisAgent, `claim_work_order({"work_order_id":"`+failed.ID+`"})`)
		if refusal.NextStep.After == nil || !refusal.NextStep.After.Equal(failed.NextRetryAt.UTC()) {
			t.Fatalf("retry backoff after = %v, want the stored retry time %v", refusal.NextStep.After, failed.NextRetryAt)
		}
	})

	t.Run("DependenciesUnmerged", func(t *testing.T) {
		dependency := newAggregateTask(t, x)
		order := newAggregateOrder(t, x)
		_, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: order.TaskID, DependsOnTaskID: dependency.ID, Reason: "refusal fixture", RequestID: "refusal-" + order.TaskID})
		requireOK(t, err)
		before, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		_, err = ClaimWorkOrder(ctx, st, order.ID, runClaim("blocked"))
		refusal := require(t, "blocked claim", err, store.RefusalDependenciesUnmerged,
			"Task "+order.TaskID+" waits for dependencies that have not merged.", granted, core.RefusalThisAgent, `get_task_status({"task_id":"`+order.TaskID+`"})`)
		if refusal.NextStep.Command != "conveyor task status "+order.TaskID {
			t.Fatalf("blocked claim command = %q", refusal.NextStep.Command)
		}
		unchangedOrder(t, "a blocked claim", order.ID, before)
	})
}
