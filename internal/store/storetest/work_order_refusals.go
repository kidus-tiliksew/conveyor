package storetest

import (
	"errors"
	"fmt"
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

	t.Run("ScheduledAndExhaustedReleases", func(t *testing.T) {
		sessions := 0
		releaseOnce := func(t *testing.T, order core.WorkOrder) {
			t.Helper()
			sessions++
			session := fmt.Sprintf("release-%d", sessions)
			_, err := ClaimWorkOrder(ctx, st, order.ID, runClaim(session))
			requireOK(t, err)
			_, err = ReleaseWorkerClaim(ctx, st, order.ID, "", core.WorkOrderRelease{SessionID: session, Reason: "I stop here.", Outcome: core.WorkOrderOutcomeReleased})
			requireOK(t, err)
		}
		claimRefused := func(t *testing.T, order core.WorkOrder) (error, core.WorkOrder) {
			t.Helper()
			before := storedOrder(t, x, order)
			_, err := ClaimWorkOrder(ctx, st, order.ID, runClaim("next"))
			after := storedOrder(t, x, order)
			if after.State != before.State || after.SessionID != before.SessionID || after.RetrySuppressed != before.RetrySuppressed ||
				after.RetrySuppressionReason != before.RetrySuppressionReason || after.AutomaticRecoveryCount != before.AutomaticRecoveryCount ||
				!after.NextAutomaticRecoveryAt.Equal(before.NextAutomaticRecoveryAt) || !after.AutomaticRecoveryWindowStartedAt.Equal(before.AutomaticRecoveryWindowStartedAt) {
				t.Fatalf("a refused claim changed the order: before %+v after %+v", before, after)
			}
			return err, before
		}

		// The clock has set the next recovery time: the factory's step
		// carries it as after and in its text.
		scheduled := newAggregateOrder(t, x)
		releaseOnce(t, scheduled)
		t0 := time.Now().UTC().Truncate(time.Second)
		tickTask(t, x, scheduled.TaskID, t0)
		err, stored := claimRefused(t, scheduled)
		if stored.NextAutomaticRecoveryAt.IsZero() {
			t.Fatal("the clock did not schedule the plain release")
		}
		next := stored.NextAutomaticRecoveryAt.UTC()
		refusal := require(t, "scheduled release", err, store.RefusalPlainReleaseWait,
			"An agent released work order "+scheduled.ID+", and Conveyor has not recovered it yet.", granted, core.RefusalFactory, "")
		if refusal.NextStep.After == nil || !refusal.NextStep.After.Equal(next) ||
			refusal.NextStep.Text != "Conveyor recovers the order after a short wait. The next recovery is at "+next.Format(time.RFC3339Nano)+"." {
			t.Fatalf("scheduled release step = %+v, want the stored time %s", refusal.NextStep, next)
		}

		// The clock has stopped the order after the window's last
		// recovery: the operator recovers it.
		exhausted := newAggregateOrder(t, x)
		at := time.Now().UTC().Truncate(time.Second)
		for recovery := 1; ; recovery++ {
			releaseOnce(t, exhausted)
			tickTask(t, x, exhausted.TaskID, at)
			due := storedOrder(t, x, exhausted)
			if due.RetrySuppressionReason == core.AutomaticRecoveryExhaustedReason {
				break
			}
			if due.NextAutomaticRecoveryAt.IsZero() || recovery > 10 {
				t.Fatalf("release %d was neither scheduled nor stopped: %+v", recovery, due)
			}
			if acted := tickTask(t, x, exhausted.TaskID, due.NextAutomaticRecoveryAt); acted != 1 {
				t.Fatalf("recovery %d acted %d times", recovery, acted)
			}
			at = due.NextAutomaticRecoveryAt.Add(time.Minute)
		}
		err, _ = claimRefused(t, exhausted)
		require(t, "exhausted release", err, store.RefusalAutomaticRecoveryExhausted,
			"Work order "+exhausted.ID+" has used all of its automatic recoveries.", granted, core.RefusalOperator, "")
		if refusal := refusalOf(err); refusal.NextStep.Command != "conveyor task status "+exhausted.TaskID ||
			refusal.NextStep.Text != "Inspect the last failure of work order "+exhausted.ID+", then use the recovery action of task "+exhausted.TaskID+"." {
			t.Fatalf("exhausted release step = %+v", refusal.NextStep)
		}
	})

	t.Run("AcceptedReviewSeat", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		id := fixtureTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			PolicyVersion: 1, State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: now}
		requireOK(t, st.CreateTask(ctx, task))
		job := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
		requireOK(t, st.CreateJob(ctx, job))
		seat := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1,
			QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
		requireOK(t, CreateWorkOrder(ctx, st, seat))
		claimed, err := ClaimWorkOrder(ctx, st, seat.ID, runClaim("seat"))
		requireOK(t, err)
		claimed.State = core.WorkOrderCompleted
		requireOK(t, UpdateWorkOrder(ctx, st, claimed, core.WorkOrderCmdSubmitReviewVerdict))
		requireOK(t, For(st).AcceptReviewDecision(ctx, core.ReviewDecision{TaskID: task.ID, JobID: job.ID, ReviewWorkOrderID: seat.ID, ReviewRound: 1, ReviewSeat: 1,
			Verdict: "approve", ReasonCode: "approved", Summary: "accepted", PolicyVersion: 1}))
		before, err := st.GetWorkOrder(ctx, seat.ID)
		requireOK(t, err)
		message := "Review seat " + seat.ID + " already has an accepted verdict."
		_, err = ClaimWorkOrder(ctx, st, seat.ID, runClaim("reclaim"))
		require(t, "accepted seat claim", err, store.RefusalReviewVerdictRecorded, message, stopText(granted, task.ID), "", "")
		_, err = ReleaseWorkerClaim(ctx, st, seat.ID, "", core.WorkOrderRelease{SessionID: "seat", Outcome: core.WorkOrderOutcomeReleased})
		require(t, "accepted seat release", err, store.RefusalReviewVerdictRecorded, message, stopText(released, task.ID), "", "")
		unchangedOrder(t, "refused calls on an accepted seat", seat.ID, before)
	})

	t.Run("RiskIndependence", func(t *testing.T) {
		task := newCompanionRiskTask(t, x)
		implement := newCompanionRiskImplementOrder(t, x, task)
		_, err := ClaimWorkOrder(ctx, st, implement.ID, runClaim("implementer"))
		requireOK(t, err)
		risk := companionRiskOrder(t, x, task)
		before, err := st.GetWorkOrder(ctx, risk.ID)
		requireOK(t, err)
		_, err = ClaimWorkOrder(ctx, st, risk.ID, runClaim("implementer"))
		if !errors.Is(err, store.ErrRiskOrderNotIndependent) {
			t.Fatalf("risk claim by the implementer = %v, want ErrRiskOrderNotIndependent in the chain", err)
		}
		require(t, "risk claim by the implementer", err, store.RefusalRiskNotIndependent,
			"This session or client token already claimed a plan, implementation, or review order of task "+task.ID+".", granted, core.RefusalAnyAgent, take(risk.ID))
		unchangedOrder(t, "a refused risk claim", risk.ID, before)
		if _, err = ClaimWorkOrder(ctx, st, risk.ID, runClaim("independent")); err != nil {
			t.Fatalf("an independent session's risk claim: %v", err)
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

// refusalOf is the typed refusal in err's chain, or nil.
func refusalOf(err error) *core.Refusal {
	var refusal *core.Refusal
	if errors.As(err, &refusal) {
		return refusal
	}
	return nil
}
