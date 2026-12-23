package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runRecoveryRefusal(t *testing.T, x Fixture) {
	t.Run("PolicyEnableThenRecover", func(t *testing.T) { runRecoveryKeepsEnabledPolicy(t, x) })
	t.Run("IntakeVerifyIgnoresWorkspaceOff", func(t *testing.T) { runRecoveryKeepsIntakePolicy(t, x) })
	t.Run("RefuseWriteFree", func(t *testing.T) { runRecoveryRefuseWriteFree(t, x) })
	t.Run("PredicateMatrix", func(t *testing.T) { runRecoveryRefusalMatrix(t, x) })
	t.Run("PlainQueuedClaimRefusal", func(t *testing.T) { runPlainQueuedClaimRefusal(t, x) })
	t.Run("RedispatchPlanRevisionGuard", func(t *testing.T) { runRedispatchPlanRevisionGuard(t, x) })
	t.Run("RedispatchResetsQueueClockAndAudit", func(t *testing.T) { runRedispatchResetsQueueClockAndAudit(t, x) })
	t.Run("RedispatchStaleNeverClaimedGuard", func(t *testing.T) { runRedispatchStaleNeverClaimedGuard(t, x) })
	t.Run("QueuedStrandedVerifyCancelled", func(t *testing.T) { runQueuedStrandedVerifyCancelled(t, x) })
	t.Run("RecoverRequestIDReplayBeforeRefusal", func(t *testing.T) { runRecoverRequestIDReplayBeforeRefusal(t, x) })
	t.Run("AdvancedStageQueuedClaimRefusal", func(t *testing.T) { runAdvancedStageQueuedClaimRefusal(t, x) })
	t.Run("ClaimPlanRevisionAfterListing", func(t *testing.T) { runClaimPlanRevisionAfterListing(t, x) })
	t.Run("DispositionRecoverRefusal", func(t *testing.T) { runDispositionRecoverRefusal(t, x) })
	t.Run("RecoverEligibility", func(t *testing.T) { runRecoverEligibility(t, x) })
}

// runRecoverEligibility drives one table of order shapes through the recover
// route and requires every result to match the shared core eligibility that
// the next action asks, so an offered recover-route choice is one the route
// accepts on every backend (component-work-orders, Recovery and Next action;
// req-operator-next-action AC-1.4).
func runRecoverEligibility(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	type shape struct {
		name    string
		prepare func(t *testing.T, order core.WorkOrder)
		accept  bool
	}
	claim := func(t *testing.T, order core.WorkOrder) core.WorkOrder {
		t.Helper()
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{
			SessionID: "eligibility-" + order.ID, ClientToken: "eligibility-" + order.ID,
			ClaimantID: "worker", Lease: time.Minute, ExecutionTimeout: time.Hour,
		})
		requireOK(t, err)
		return claimed
	}
	checkpointRelease := func(t *testing.T, order core.WorkOrder) {
		t.Helper()
		claimed := claim(t, order)
		_, err := ReleaseWorkerClaim(ctx, st, order.ID, claimed.WorkerID, core.WorkOrderRelease{
			SessionID: claimed.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
			Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Which route?"},
		})
		requireOK(t, err)
	}
	shapes := []shape{
		{name: "never claimed", prepare: func(*testing.T, core.WorkOrder) {}},
		{name: "released at a checkpoint", prepare: checkpointRelease, accept: true},
		{name: "released for automatic retry", prepare: func(t *testing.T, order core.WorkOrder) {
			t.Helper()
			claimed := claim(t, order)
			_, err := ReleaseWorkerClaim(ctx, st, order.ID, claimed.WorkerID, core.WorkOrderRelease{SessionID: claimed.SessionID})
			requireOK(t, err)
		}, accept: true},
		// An order nobody claimed that waited past its stored queue deadline
		// is waiting, not stopped: the clock leaves it queued and the recover
		// route refuses it like any never-claimed order. This replaces the
		// retired "stale" shape, which the clock marked stale and recover
		// accepted (component-work-orders invariant 5; DEC-117(2)).
		{name: "waiting past the former queue deadline", prepare: func(t *testing.T, order core.WorkOrder) {
			t.Helper()
			_, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdTimeout, func(lease taskops.TaskLease) (int, error) {
				return st.ApplyWorkOrderClock(ctx, lease, order.TaskID, order.QueueDeadline.Add(time.Second))
			})
			requireOK(t, err)
		}},
		{name: "timed out", prepare: func(t *testing.T, order core.WorkOrder) {
			t.Helper()
			timeoutQueuedOrder(t, x, order)
		}, accept: true},
		{name: "claimed", prepare: func(t *testing.T, order core.WorkOrder) {
			t.Helper()
			claim(t, order)
		}},
		{name: "recovered by an operator", prepare: func(t *testing.T, order core.WorkOrder) {
			t.Helper()
			checkpointRelease(t, order)
			_, err := RecoverWorkOrderWithDirection(ctx, st, order.ID, "eligibility-first-"+order.ID, "Use the documented route.", time.Hour)
			requireOK(t, err)
		}},
	}
	for _, item := range shapes {
		t.Run(item.name, func(t *testing.T) {
			now := time.Now().UTC()
			task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
			task.Branch = "conveyor/task-" + task.ID
			requireOK(t, st.CreateTask(ctx, task))
			order := core.WorkOrder{
				ID: task.ID + "-implement-1", JobID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement,
				State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
			}
			requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
			requireOK(t, CreateWorkOrder(ctx, st, order))
			item.prepare(t, order)

			stored, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			projected := store.ProjectWorkOrderAt(stored, time.Now().UTC())
			state := core.WorkOrderRecoverStateRefusal(projected)
			nextAction := core.NextActionRecoverRefusal(projected)
			if item.accept != (state == "") || item.accept != (nextAction == "") {
				t.Fatalf("%s order (outcome %q, suppressed %v, retry %s): state refusal %q, next-action refusal %q, want accept=%v",
					projected.State, projected.LastAttemptOutcome, projected.RetrySuppressed, projected.NextRetryAt, state, nextAction, item.accept)
			}
			_, recoverErr := RecoverWorkOrderWithDirection(ctx, st, order.ID, "eligibility-"+core.NewTaskID(), "Recover.", time.Hour)
			switch {
			case item.accept && recoverErr != nil:
				t.Fatalf("recover err = %v, want accepted like the shared eligibility", recoverErr)
			case !item.accept && recoverErr == nil:
				t.Fatalf("recover accepted an order the shared eligibility refuses (%q)", state)
			case !item.accept && projected.State == core.WorkOrderQueued && recoverErr.Error() != state:
				t.Fatalf("recover err = %q, want the shared refusal %q", recoverErr, state)
			case !item.accept && !errors.Is(recoverErr, store.ErrRefusal):
				t.Fatalf("recover err = %v does not carry store.ErrRefusal, so a route would answer a store failure", recoverErr)
			}
		})
	}
}

func policyChange(t *testing.T, x Fixture, taskID string, r store.SetupChangeRequest) (store.SetupChangeResult, error) {
	t.Helper()
	return taskops.ExecuteSetupChange(x.Context, x.Backend, taskID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
		return x.Backend.ChangeTaskPolicyCommand(x.Context, l, r)
	})
}

func snapshotRecovery(t *testing.T, x Fixture, taskID, orderID string) (core.WorkOrder, core.Job, core.Task, int) {
	t.Helper()
	order, err := x.Backend.GetWorkOrder(x.Context, orderID)
	requireOK(t, err)
	jobs, err := x.Backend.ListJobs(x.Context, taskID)
	requireOK(t, err)
	var job core.Job
	for _, candidate := range jobs {
		if candidate.ID == order.JobID {
			job = candidate
			break
		}
	}
	task, err := x.Backend.GetTask(x.Context, taskID)
	requireOK(t, err)
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	return order, job, task, len(events)
}

func requireNoSetupRefreeze(t *testing.T, x Fixture, taskID string) {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	for _, event := range events {
		if event.Kind == "task.setup.refrozen" {
			t.Fatalf("recovery rewrote frozen policy: %+v", event)
		}
	}
}

func timeoutQueuedOrder(t *testing.T, x Fixture, order core.WorkOrder) core.WorkOrder {
	t.Helper()
	claim := core.WorkOrderClaim{
		SessionID: "timeout-" + order.ID, ClientToken: "timeout-" + order.ID,
		ClaimantID: "worker", Lease: time.Minute, ExecutionTimeout: time.Nanosecond,
	}
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, claim)
	requireOK(t, err)
	_, err = taskops.New(x.Backend).TickOrderClock(x.Context, time.Now().UTC())
	requireOK(t, err)
	timedOut, err := x.Backend.GetWorkOrder(x.Context, claimed.ID)
	requireOK(t, err)
	if timedOut.State != core.WorkOrderTimedOut {
		t.Fatalf("clock state=%s, want timed_out", timedOut.State)
	}
	return timedOut
}

func createReviewSource(t *testing.T, x Fixture, task core.Task) {
	t.Helper()
	source := core.WorkOrder{
		ID: task.ID + "-review-1", JobID: task.ID + "-review-1", TaskID: task.ID, Stage: core.StageReview,
		State: core.WorkOrderQueued, BaselineSHA: "submitted-base", HeadSHA: task.ReviewedHeadSHA, ReviewRound: 1,
		CreatedAt: time.Now().UTC(),
	}
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: source.JobID, TaskID: task.ID, Stage: source.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(x.Context, x.Backend, source))
}

func runRecoveryKeepsEnabledPolicy(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageReview, ReviewedHeadSHA: "submitted-head", CreatedAt: time.Now().UTC(),
	}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupContract = config.PolicyContract{
		MaxBounces:    3,
		Review:        config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
		StageTimeouts: config.PolicyStageTimeouts{Review: "1h"},
	}
	requireOK(t, st.CreateTask(ctx, task))
	createReviewSource(t, x, task)
	enabled := true
	result, err := policyChange(t, x, task.ID, store.SetupChangeRequest{
		TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "enable verification",
		Policy: &store.TaskPolicyChange{VerifyStage: &enabled, StageTimeouts: map[string]string{"verify": "45m"}},
	})
	requireOK(t, err)
	verify, err := st.GetWorkOrder(ctx, result.CreatedWorkOrders[0])
	requireOK(t, err)
	timeoutQueuedOrder(t, x, verify)
	recovered, err := RecoverWorkOrder(ctx, st, verify.ID, "recover-enabled-"+task.ID, time.Hour)
	requireOK(t, err)
	if recovered.State != core.WorkOrderQueued || recovered.ExecutionTimeoutText != "45m" {
		t.Fatalf("recovered=%+v", recovered)
	}
	stored, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if !stored.SetupContract.VerifyStage || stored.SetupContract.StageTimeouts.Verify != "45m" {
		t.Fatalf("frozen policy changed: %+v", stored.SetupContract)
	}
	requireNoSetupRefreeze(t, x, task.ID)
	claimed, err := ClaimWorkOrder(ctx, st, recovered.ID, core.WorkOrderClaim{
		SessionID: "claim-enabled", ClientToken: "claim-enabled", ClaimantID: "worker", Lease: time.Minute,
	})
	requireOK(t, err)
	if claimed.HeadSHA != "submitted-head" || claimed.State != core.WorkOrderClaimed {
		t.Fatalf("claim=%+v", claimed)
	}
}

func runRecoveryKeepsIntakePolicy(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageVerify, ReviewedHeadSHA: "submitted-head", CreatedAt: time.Now().UTC(),
	}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupContract = config.PolicyContract{
		VerifyStage:   true,
		StageTimeouts: config.PolicyStageTimeouts{Verify: "45m"},
	}
	requireOK(t, st.CreateTask(ctx, task))
	order := core.WorkOrder{
		ID: task.ID + "-verify-1", JobID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, CreatedAt: time.Now().UTC(),
		QueueEnteredAt: time.Now().UTC(), QueueDeadline: time.Now().UTC().Add(time.Hour), ExecutionTimeoutText: "45m",
	}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	timeoutQueuedOrder(t, x, order)
	recovered, err := RecoverWorkOrder(ctx, st, order.ID, "recover-intake-"+task.ID, time.Hour)
	requireOK(t, err)
	if recovered.ExecutionTimeoutText != "45m" {
		t.Fatalf("timeout drifted: %+v", recovered)
	}
	stored, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if !stored.SetupContract.VerifyStage || stored.SetupContract.StageTimeouts.Verify != "45m" {
		t.Fatalf("intake policy changed: %+v", stored.SetupContract)
	}
	requireNoSetupRefreeze(t, x, task.ID)
	if _, err = ClaimWorkOrder(ctx, st, recovered.ID, core.WorkOrderClaim{
		SessionID: "claim-intake", ClientToken: "claim-intake", ClaimantID: "worker", Lease: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
}

func assertUnchanged(t *testing.T, beforeOrder, afterOrder core.WorkOrder, beforeJob, afterJob core.Job, beforeTask, afterTask core.Task, beforeEvents, afterEvents int) {
	t.Helper()
	if afterOrder.State != beforeOrder.State || afterOrder.UpdatedAt != beforeOrder.UpdatedAt || afterOrder.RedispatchCount != beforeOrder.RedispatchCount {
		t.Fatalf("order mutated: before=%+v after=%+v", beforeOrder, afterOrder)
	}
	if afterJob.State != beforeJob.State {
		t.Fatalf("job mutated: before=%+v after=%+v", beforeJob, afterJob)
	}
	if afterTask.SetupContract.VerifyStage != beforeTask.SetupContract.VerifyStage || afterTask.NextStage != beforeTask.NextStage {
		t.Fatalf("task mutated: before=%+v after=%+v", beforeTask, afterTask)
	}
	if afterEvents != beforeEvents {
		t.Fatalf("events %d -> %d", beforeEvents, afterEvents)
	}
}

func runRecoveryRefuseWriteFree(t *testing.T, x Fixture) {
	cases := []struct {
		name   string
		mutate func(*core.Task, *core.WorkOrder)
		want   string
	}{
		{
			name: "approval_stale_refresh_head",
			mutate: func(task *core.Task, order *core.WorkOrder) {
				task.SetupContract.VerifyStage = true
				task.NextStage = core.StageVerify
				task.ReviewedHeadSHA = "reviewed"
				task.ApprovalStale = true
				task.RefreshHeadSHA = "refresh-head"
				order.HeadSHA = "order-head"
			},
			want: "differs from the verify head refresh-head (the refresh head, because approval_stale is set)",
		},
		{
			name: "next_stage_implement",
			mutate: func(task *core.Task, order *core.WorkOrder) {
				task.SetupContract.VerifyStage = true
				task.NextStage = core.StageImplement
				task.ReviewedHeadSHA = "head"
				order.HeadSHA = "head"
			},
			want: "next_stage is implement, not verify",
		},
		{
			name: "missing_head",
			mutate: func(task *core.Task, order *core.WorkOrder) {
				task.SetupContract.VerifyStage = true
				task.NextStage = core.StageVerify
				task.ReviewedHeadSHA = ""
				order.HeadSHA = ""
			},
			want: "the order has no head",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/recover", func(t *testing.T) { refuseRecoverWriteFree(t, x, tc.mutate, tc.want) })
		// The redispatch probe waited past its stored queue deadline unclaimed
		// and never went stale, so redispatch refuses it, write-free, before
		// any policy predicate. This replaces the retired expectation that
		// redispatch of a queue-clock stale order reached tc.want
		// (component-work-orders invariant 5).
		t.Run(tc.name+"/redispatch", func(t *testing.T) { refuseRedispatchWriteFree(t, x, tc.mutate, "is not stale") })
	}
}

func refuseRecoverWriteFree(t *testing.T, x Fixture, mutate func(*core.Task, *core.WorkOrder), want string) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning, CreatedAt: now}
	task.Branch = "conveyor/task-" + task.ID
	order := core.WorkOrder{
		ID: task.ID + "-verify-1", JobID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	mutate(&task, &order)
	requireOK(t, st.CreateTask(ctx, task))
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	persisted, err := st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	persisted.State = core.WorkOrderTimedOut
	requireOK(t, UpdateWorkOrder(ctx, st, persisted, core.WorkOrderCmdTimeout))
	beforeOrder, beforeJob, beforeTask, beforeEvents := snapshotRecovery(t, x, task.ID, order.ID)
	requestID := "refuse-recover-" + task.ID
	_, err = RecoverWorkOrder(ctx, st, order.ID, requestID, time.Hour)
	if err == nil || !strings.Contains(RefusalDiagnostic(err), want) || core.RefusalCodeOf(err) == "" {
		t.Fatalf("recover err=%v want %q", err, want)
	}
	afterOrder, afterJob, afterTask, afterEvents := snapshotRecovery(t, x, task.ID, order.ID)
	assertUnchanged(t, beforeOrder, afterOrder, beforeJob, afterJob, beforeTask, afterTask, beforeEvents, afterEvents)
	_, retry := RecoverWorkOrder(ctx, st, order.ID, requestID, time.Hour)
	if retry == nil || !strings.Contains(RefusalDiagnostic(retry), want) {
		t.Fatalf("retry recover err=%v", retry)
	}
	afterRetry, _, _, afterRetryEvents := snapshotRecovery(t, x, task.ID, order.ID)
	if afterRetry.State != beforeOrder.State || afterRetryEvents != beforeEvents {
		t.Fatal("retry recorded recovery")
	}
}

func refuseRedispatchWriteFree(t *testing.T, x Fixture, mutate func(*core.Task, *core.WorkOrder), want string) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning, CreatedAt: now}
	task.Branch = "conveyor/task-" + task.ID
	order := core.WorkOrder{
		ID: task.ID + "-verify-1", JobID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now.Add(-2 * time.Hour), QueueDeadline: now.Add(-time.Hour),
	}
	mutate(&task, &order)
	requireOK(t, st.CreateTask(ctx, task))
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	beforeOrder, beforeJob, beforeTask, beforeEvents := snapshotRecovery(t, x, task.ID, order.ID)
	_, err := RedispatchWorkOrder(ctx, st, order.ID, time.Hour)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("redispatch err=%v want %q", err, want)
	}
	afterOrder, afterJob, afterTask, afterEvents := snapshotRecovery(t, x, task.ID, order.ID)
	assertUnchanged(t, beforeOrder, afterOrder, beforeJob, afterJob, beforeTask, afterTask, beforeEvents, afterEvents)
}

func runRecoveryRefusalMatrix(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	type cell struct {
		name        string
		task        core.Task
		order       core.WorkOrder
		successor   bool
		clock       core.WorkOrderState
		queuedRetry bool
		want        func(taskID, orderID, successorID string) string
	}
	cells := []cell{
		{
			name:        "running/verify-on/equal/verify/queued",
			task:        core.Task{State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "head", SetupContract: config.PolicyContract{VerifyStage: true}},
			order:       core.WorkOrder{Stage: core.StageVerify, HeadSHA: "head"},
			clock:       core.WorkOrderQueued,
			queuedRetry: true,
			want:        func(string, string, string) string { return "" },
		},
		{
			name:  "running/verify-on/equal/verify/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "head", SetupContract: config.PolicyContract{VerifyStage: true}},
			order: core.WorkOrder{Stage: core.StageVerify, HeadSHA: "head"},
			clock: core.WorkOrderTimedOut,
			want:  func(string, string, string) string { return "" },
		},
		{
			name:  "running/verify-off/equal/verify/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "head"},
			order: core.WorkOrder{Stage: core.StageVerify, HeadSHA: "head"},
			clock: core.WorkOrderTimedOut,
			want: func(taskID, orderID, _ string) string {
				return "verify order " + orderID + " cannot be claimed: verify stage is off in task " + taskID + "'s frozen policy"
			},
		},
		{
			name:  "running/verify-on/mismatch/verify/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "task-head", SetupContract: config.PolicyContract{VerifyStage: true}},
			order: core.WorkOrder{Stage: core.StageVerify, HeadSHA: "order-head"},
			clock: core.WorkOrderTimedOut,
			want: func(_, orderID, _ string) string {
				return "verify order " + orderID + " cannot be claimed: order head order-head differs from the verify head task-head"
			},
		},
		{
			name:  "running/verify-on/empty/verify/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageVerify, SetupContract: config.PolicyContract{VerifyStage: true}},
			order: core.WorkOrder{Stage: core.StageVerify},
			clock: core.WorkOrderTimedOut,
			want: func(_, orderID, _ string) string {
				return "verify order " + orderID + " cannot be claimed: the order has no head"
			},
		},
		{
			name:  "running/verify-on/refresh/verify/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "reviewed", ApprovalStale: true, RefreshHeadSHA: "refresh", SetupContract: config.PolicyContract{VerifyStage: true}},
			order: core.WorkOrder{Stage: core.StageVerify, HeadSHA: "order"},
			clock: core.WorkOrderTimedOut,
			want: func(_, orderID, _ string) string {
				return "verify order " + orderID + " cannot be claimed: order head order differs from the verify head refresh (the refresh head, because approval_stale is set)"
			},
		},
		{
			name:  "running/next-review/verify/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "head", SetupContract: config.PolicyContract{VerifyStage: true}},
			order: core.WorkOrder{Stage: core.StageVerify, HeadSHA: "head"},
			clock: core.WorkOrderTimedOut,
			want: func(taskID, orderID, _ string) string {
				return "verify order " + orderID + " cannot be claimed: task " + taskID + " next_stage is review, not verify"
			},
		},
		{
			name:  "awaiting/recovery-implement/spec/timed-out",
			task:  core.Task{State: core.TaskAwaiting, RecoveryStage: core.StageImplement, NextStage: core.StageSpec},
			order: core.WorkOrder{Stage: core.StageSpec},
			clock: core.WorkOrderTimedOut,
			want: func(taskID, orderID, _ string) string {
				return "work order " + orderID + " cannot be recovered because task " + taskID + " has passed the plan gate"
			},
		},
		{
			name:  "running/implement-advanced/implement/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageReview},
			order: core.WorkOrder{Stage: core.StageImplement},
			clock: core.WorkOrderTimedOut,
			want: func(taskID, orderID, _ string) string {
				return "work order " + orderID + " cannot be recovered because task " + taskID + " has advanced to review"
			},
		},
		{
			name:  "running/implement-advanced-verify/implement/timed-out",
			task:  core.Task{State: core.TaskRunning, NextStage: core.StageVerify},
			order: core.WorkOrder{Stage: core.StageImplement},
			clock: core.WorkOrderTimedOut,
			want: func(taskID, orderID, _ string) string {
				return "work order " + orderID + " cannot be recovered because task " + taskID + " has advanced to verify"
			},
		},
		{
			name:      "running/verify-on/equal/verify/timed-out/successor",
			task:      core.Task{State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "head", SetupContract: config.PolicyContract{VerifyStage: true}},
			order:     core.WorkOrder{Stage: core.StageVerify, HeadSHA: "head"},
			clock:     core.WorkOrderTimedOut,
			successor: true,
			want: func(_, orderID, successorID string) string {
				return "work order " + orderID + " was superseded by same-stage successor " + successorID
			},
		},
	}
	for _, item := range cells {
		item := item
		t.Run(item.name, func(t *testing.T) {
			task := item.task
			task.ID = core.NewTaskID()
			task.Workspace = x.Workspace
			task.Repo = "conveyor"
			task.CreatedAt = now
			task.Branch = "conveyor/task-" + task.ID
			requireOK(t, st.CreateTask(ctx, task))
			order := item.order
			order.ID = task.ID + "-" + string(order.Stage) + "-1"
			order.JobID = order.ID
			order.TaskID = task.ID
			order.State = core.WorkOrderQueued
			order.CreatedAt = now
			order.QueueEnteredAt = now
			order.QueueDeadline = now.Add(time.Hour)
			requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
			requireOK(t, CreateWorkOrder(ctx, st, order))
			if item.queuedRetry {
				claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{
					SessionID: "retry-" + order.ID, ClientToken: "retry-" + order.ID,
					ClaimantID: "worker", Lease: time.Minute,
				})
				requireOK(t, err)
				_, err = ReleaseWorkerClaim(ctx, st, order.ID, claimed.WorkerID, core.WorkOrderRelease{SessionID: claimed.SessionID})
				requireOK(t, err)
			}
			// A never-claimed order no longer goes stale, so each stopped cell
			// is a timed-out order, recorded through the work-order timeout
			// command as refuseRecoverWriteFree records it. These cells replace
			// the retired stale cells, which the queue clock reached
			// (component-work-orders invariant 5).
			if item.clock == core.WorkOrderTimedOut {
				persisted, err := st.GetWorkOrder(ctx, order.ID)
				requireOK(t, err)
				persisted.State = core.WorkOrderTimedOut
				requireOK(t, UpdateWorkOrder(ctx, st, persisted, core.WorkOrderCmdTimeout))
			}
			successorID := ""
			if item.successor {
				later := core.WorkOrder{
					ID: task.ID + "-" + string(order.Stage) + "-2", JobID: task.ID + "-" + string(order.Stage) + "-2",
					TaskID: task.ID, Stage: order.Stage, State: core.WorkOrderQueued, HeadSHA: order.HeadSHA,
					CreatedAt: now.Add(time.Second), QueueEnteredAt: now.Add(time.Second), QueueDeadline: now.Add(2 * time.Hour),
				}
				requireOK(t, st.CreateJob(ctx, core.Job{ID: later.JobID, TaskID: task.ID, Stage: later.Stage, State: core.JobPending}))
				requireOK(t, CreateWorkOrder(ctx, st, later))
				successorID = later.ID
			}
			current, err := st.GetWorkOrder(ctx, order.ID)
			requireOK(t, err)
			want := item.want(task.ID, current.ID, successorID)
			_, recoverErr := RecoverWorkOrder(ctx, st, current.ID, "matrix-"+current.ID, time.Hour)
			if want != "" {
				// The typed refusal keeps the earlier diagnostic as its cause
				// and names the cause with a stable code
				// (req-refusal-next-step AC-1.3).
				if recoverErr == nil || RefusalDiagnostic(recoverErr) != want || core.RefusalCodeOf(recoverErr) == "" || !errors.Is(recoverErr, store.ErrRefusal) {
					t.Fatalf("recover err=%v want %q", recoverErr, want)
				}
			} else if recoverErr != nil {
				t.Fatalf("recover err=%v", recoverErr)
			}
			if item.clock == core.WorkOrderTimedOut {
				if _, redispatchErr := RedispatchWorkOrder(ctx, st, current.ID, time.Hour); redispatchErr == nil || !strings.Contains(redispatchErr.Error(), "is not stale") {
					t.Fatalf("redispatch err=%v, want a timed-out order that is not stale", redispatchErr)
				}
			}
			if recoverErr != nil {
				return
			}
			recovered, getErr := st.GetWorkOrder(ctx, current.ID)
			requireOK(t, getErr)
			_, claimErr := ClaimWorkOrder(ctx, st, recovered.ID, core.WorkOrderClaim{
				SessionID: "matrix-claim-" + recovered.ID, ClientToken: "matrix-claim-" + recovered.ID,
				ClaimantID: "worker", Lease: time.Minute,
			})
			if claimErr != nil && deterministicClaimRefusal(claimErr) {
				t.Fatalf("claim refused after successful recover: %v", claimErr)
			}
		})
	}
}

func deterministicClaimRefusal(err error) bool {
	text := err.Error()
	return strings.Contains(text, "cannot be claimed") ||
		strings.Contains(text, "cannot be recovered") ||
		strings.Contains(text, "was superseded") ||
		strings.Contains(text, "is superseded")
}

func runPlainQueuedClaimRefusal(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageImplement, ReviewedHeadSHA: "head", CreatedAt: now,
	}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupContract.VerifyStage = true
	requireOK(t, st.CreateTask(ctx, task))
	older := core.WorkOrder{
		ID: task.ID + "-verify-1", JobID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	newer := older
	newer.ID, newer.JobID = task.ID+"-verify-2", task.ID+"-verify-2"
	newer.CreatedAt = now.Add(time.Second)
	requireOK(t, st.CreateJob(ctx, core.Job{ID: newer.JobID, TaskID: task.ID, Stage: newer.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, newer))
	requireOK(t, st.CreateJob(ctx, core.Job{ID: older.JobID, TaskID: task.ID, Stage: older.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, older))
	_, err := ClaimWorkOrder(ctx, st, older.ID, core.WorkOrderClaim{
		SessionID: "plain-queued", ClientToken: "plain-queued", ClaimantID: "worker", Lease: time.Minute,
	})
	if err == nil || store.RefusalCode(err) != store.RefusalOrderSuperseded || !strings.Contains(store.RefusalCauseText(err), "was superseded by same-stage successor") {
		t.Fatalf("claim err=%v", err)
	}
	_, err = ClaimWorkOrder(ctx, st, newer.ID, core.WorkOrderClaim{
		SessionID: "plain-queued-next", ClientToken: "plain-queued-next", ClaimantID: "worker", Lease: time.Minute,
	})
	if err == nil || store.RefusalCode(err) != store.RefusalVerifyNotNext || !strings.Contains(store.RefusalCauseText(err), "next_stage is implement, not verify") {
		t.Fatalf("newer claim err=%v", err)
	}
}

func runRedispatchPlanRevisionGuard(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskAwaiting, CreatedAt: now,
	}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, st.CreateTask(ctx, task))
	requireOK(t, st.AppendEvent(ctx, core.Event{
		TaskID: task.ID, Kind: "task.state_changed", At: now,
		Payload: core.JSONPayload(map[string]any{"command": core.TaskGatePlanRevision, "from": core.TaskRunning, "to": core.TaskAwaiting}),
	}))
	order := core.WorkOrder{
		ID: task.ID + "-implement-1", JobID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement,
		State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now.Add(-2 * time.Hour), QueueDeadline: now.Add(-time.Hour),
	}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	// The order waited past its stored queue deadline unclaimed and never
	// went stale, so redispatch refuses it write-free before the plan-revision
	// guard. This replaces the retired expectation that redispatch of a
	// queue-clock stale order reached that guard (component-work-orders
	// invariant 5).
	beforeOrder, beforeJob, beforeTask, beforeEvents := snapshotRecovery(t, x, task.ID, order.ID)
	_, err := RedispatchWorkOrder(ctx, st, order.ID, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "is not stale") {
		t.Fatalf("redispatch err=%v", err)
	}
	afterOrder, afterJob, afterTask, afterEvents := snapshotRecovery(t, x, task.ID, order.ID)
	assertUnchanged(t, beforeOrder, afterOrder, beforeJob, afterJob, beforeTask, afterTask, beforeEvents, afterEvents)
}

// runRedispatchResetsQueueClockAndAudit proves on every backend that an order
// nobody claimed keeps its queue window when it waits past its stored queue
// deadline: the clock records nothing, redispatch refuses it write-free, and a
// claim succeeds in its original queue position with no stale or redispatch
// audit. This replaces the retired expectation that the clock marked it stale
// and redispatch gave it a fresh queue window with one audit event for each
// step (component-work-orders invariants 5 and 41; req-task-lifecycle-and-queue
// AC-9.5).
func runRedispatchResetsQueueClockAndAudit(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	acted, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdTimeout, func(lease taskops.TaskLease) (int, error) {
		return st.ApplyWorkOrderClock(ctx, lease, order.TaskID, order.QueueDeadline.Add(time.Second))
	})
	requireOK(t, err)
	if acted != 0 {
		t.Fatalf("clock acted %d times on a waiting order", acted)
	}
	beforeOrder, beforeJob, beforeTask, beforeEvents := snapshotRecovery(t, x, order.TaskID, order.ID)
	if _, err = RedispatchWorkOrder(ctx, st, order.ID, 3*time.Hour); err == nil || !strings.Contains(err.Error(), "is not stale") {
		t.Fatalf("redispatch err=%v, want a waiting order that is not stale", err)
	}
	afterOrder, afterJob, afterTask, afterEvents := snapshotRecovery(t, x, order.TaskID, order.ID)
	assertUnchanged(t, beforeOrder, afterOrder, beforeJob, afterJob, beforeTask, afterTask, beforeEvents, afterEvents)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{SessionID: "after-wait", ClientToken: "fixture", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	if claimed.RedispatchCount != 0 || !claimed.QueueEnteredAt.Equal(order.QueueEnteredAt) {
		t.Fatalf("claimed=%+v, want the original queue position", claimed)
	}
	events, err := st.ListEvents(ctx, order.TaskID)
	requireOK(t, err)
	counts := map[string]int{}
	for _, event := range events {
		counts[event.Kind]++
	}
	if counts["work_order.stale"] != 0 || counts["work_order.redispatched"] != 0 {
		t.Fatalf("audit events stale=%d redispatched=%d, want none", counts["work_order.stale"], counts["work_order.redispatched"])
	}
}

// runRedispatchStaleNeverClaimedGuard proves the order-level redispatch refuses,
// with no write, every order outside the stale never-claimed guard, on every
// backend (component-work-orders invariants 5 and 39).
func runRedispatchStaleNeverClaimedGuard(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	for _, tc := range []struct {
		name    string
		state   core.WorkOrderState
		command core.WorkOrderCommand
		want    string
	}{
		{name: "claimed", state: core.WorkOrderClaimed, want: "cannot be redispatched"},
		{name: "submitted", state: core.WorkOrderSubmitted, command: core.WorkOrderCmdSubmitForReview, want: "is not stale and cannot be redispatched"},
		{name: "timed-out", state: core.WorkOrderTimedOut, command: core.WorkOrderCmdTimeout, want: "is not stale and cannot be redispatched"},
		// A stored stale value reads as the queued order the clock returns it
		// to, so redispatch finds nothing stale. This replaces the retired
		// "was already claimed" refusal (component-work-orders invariant 5).
		{name: "previously-claimed-stale", state: core.WorkOrderStale, command: core.WorkOrderCmdMarkStale, want: "is not stale and cannot be redispatched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := newAggregateOrder(t, x)
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{SessionID: "guard-" + tc.name, ClientToken: "fixture", Lease: time.Minute, ExecutionTimeout: time.Hour})
			requireOK(t, err)
			if tc.state != core.WorkOrderClaimed {
				claimed.State = tc.state
				requireOK(t, UpdateWorkOrder(ctx, st, claimed, tc.command))
			}
			beforeOrder, beforeJob, beforeTask, beforeEvents := snapshotRecovery(t, x, order.TaskID, order.ID)
			if _, err = RedispatchWorkOrder(ctx, st, order.ID, time.Hour); err == nil || !strings.Contains(RefusalDiagnostic(err), tc.want) || core.RefusalCodeOf(err) == "" {
				t.Fatalf("redispatch err=%v, want %q", err, tc.want)
			}
			afterOrder, afterJob, afterTask, afterEvents := snapshotRecovery(t, x, order.TaskID, order.ID)
			assertUnchanged(t, beforeOrder, afterOrder, beforeJob, afterJob, beforeTask, afterTask, beforeEvents, afterEvents)
		})
	}
}

func runQueuedStrandedVerifyCancelled(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageReview, ReviewedHeadSHA: "submitted-head", CreatedAt: time.Now().UTC(),
	}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupContract = config.PolicyContract{
		VerifyStage:   false,
		Review:        config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
		StageTimeouts: config.PolicyStageTimeouts{Review: "1h", Verify: "30m"},
	}
	requireOK(t, st.CreateTask(ctx, task))
	createReviewSource(t, x, task)
	enabled := true
	result, err := policyChange(t, x, task.ID, store.SetupChangeRequest{
		TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "enable verification",
		Policy: &store.TaskPolicyChange{VerifyStage: &enabled},
	})
	requireOK(t, err)
	verify, err := st.GetWorkOrder(ctx, result.CreatedWorkOrders[0])
	requireOK(t, err)
	disabled := false
	result, err = policyChange(t, x, task.ID, store.SetupChangeRequest{
		TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "disable verification",
		Policy: &store.TaskPolicyChange{VerifyStage: &disabled},
	})
	requireOK(t, err)
	events, err := st.ListEvents(ctx, task.ID)
	requireOK(t, err)
	var cancelled, retired bool
	for _, event := range events {
		if event.JobID != verify.JobID {
			continue
		}
		switch event.Kind {
		case "work_order.cancelled":
			cancelled = true
		case "work_order.retired":
			retired = true
		}
	}
	if !cancelled || retired {
		t.Fatalf("queued stranded verify cancelled=%v retired=%v", cancelled, retired)
	}
}

func runRecoverRequestIDReplayBeforeRefusal(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageVerify, ReviewedHeadSHA: "head", CreatedAt: now,
	}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupContract.VerifyStage = true
	requireOK(t, st.CreateTask(ctx, task))
	order := core.WorkOrder{
		ID: task.ID + "-verify-1", JobID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	persisted, err := st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	persisted.State = core.WorkOrderTimedOut
	requireOK(t, UpdateWorkOrder(ctx, st, persisted, core.WorkOrderCmdTimeout))
	requestID := "replay-before-refusal-" + task.ID
	recovered, err := RecoverWorkOrder(ctx, st, order.ID, requestID, time.Hour)
	requireOK(t, err)
	successor := core.WorkOrder{
		ID: task.ID + "-verify-2", JobID: task.ID + "-verify-2", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: now.Add(time.Second), QueueEnteredAt: now.Add(time.Second), QueueDeadline: now.Add(2 * time.Hour),
	}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: successor.JobID, TaskID: task.ID, Stage: successor.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, successor))
	replayed, err := RecoverWorkOrder(ctx, st, recovered.ID, requestID, time.Hour)
	if err != nil {
		t.Fatalf("replay after successor err=%v", err)
	}
	if replayed.ID != recovered.ID {
		t.Fatalf("replayed=%+v", replayed)
	}
}

func runAdvancedStageQueuedClaimRefusal(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageReview, CreatedAt: now,
	}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, st.CreateTask(ctx, task))
	order := core.WorkOrder{
		ID: task.ID + "-implement-1", JobID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement,
		State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{
		SessionID: "advanced-stage", ClientToken: "advanced-stage", ClaimantID: "worker", Lease: time.Minute,
	})
	if err == nil || store.RefusalCode(err) != store.RefusalImplementationPassedReview || !strings.Contains(store.RefusalCauseText(err), "has advanced to review") {
		t.Fatalf("claim error=%v", err)
	}
}

func runClaimPlanRevisionAfterListing(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC()
	task := core.Task{
		ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, st.CreateTask(ctx, task))
	order := core.WorkOrder{
		ID: task.ID + "-implement-1", JobID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement,
		State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, order))
	if _, err := st.GetWorkOrder(ctx, order.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGatePlanRevision}); err != nil {
		t.Fatalf("plan-revision gate err=%v", err)
	}
	_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{
		SessionID: "plan-revision-after-list", ClientToken: "plan-revision-after-list", ClaimantID: "worker", Lease: time.Minute,
	})
	if err == nil || store.RefusalCode(err) != store.RefusalPlanRevisionUnreadable || !strings.Contains(store.RefusalCauseText(err), "unreadable plan-revision request") {
		t.Fatalf("claim error=%v", err)
	}
}

func runDispositionRecoverRefusal(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	v := newVerificationFixture(t, x)
	op := v.apply(t, store.VerificationCommand{Kind: store.VerificationPrepareOperation, Key: "disposition-refusal-" + v.runID, Operation: &store.VerificationOperation{StepID: "step", Target: "fixture", InputDigest: verificationSHA([]byte("{}"))}})
	v.apply(t, store.VerificationCommand{Kind: store.VerificationTerminateAttempt, Attempt: &store.VerificationAttempt{State: "failed", Explanation: "provider acknowledgement lost"}})
	order, err := st.GetWorkOrder(ctx, v.access.WorkOrderID)
	requireOK(t, err)
	order.State = core.WorkOrderTimedOut
	requireOK(t, UpdateWorkOrder(ctx, st, order, core.WorkOrderCmdTimeout))
	order, err = st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	now := time.Now().UTC()
	successorJob := core.Job{ID: v.access.TaskID + "-verify-2", TaskID: v.access.TaskID, Stage: core.StageVerify, State: core.JobPending}
	successor := core.WorkOrder{
		ID: successorJob.ID, JobID: successorJob.ID, TaskID: v.access.TaskID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, HeadSHA: order.HeadSHA, CreatedAt: now.Add(time.Second),
		QueueEnteredAt: now.Add(time.Second), QueueDeadline: now.Add(2 * time.Hour),
	}
	requireOK(t, st.CreateJob(ctx, successorJob))
	requireOK(t, CreateWorkOrder(ctx, st, successor))
	operator, owner := bootstrapOwner(t, x)
	operator = store.WithActor(operator, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	observer := v
	observer.ctx, observer.access.UserID = operator, owner.ID
	beforeSnapshot := verificationPublicState(t, &observer)
	beforeOrder, beforeJob, beforeTask, beforeEvents := snapshotRecovery(t, x, v.access.TaskID, order.ID)
	disposition := &store.VerificationRecovery{Reason: "Operator inspected provider state and authorizes one retry.", Dispositions: []store.VerificationRecoveryDisposition{{ContextID: v.contextID, RunID: v.runID, OperationIDs: []string{op.ID},
		InputDigest: verificationSHA([]byte("{}")), Disposition: "not_applied"}}}
	want := "was superseded by same-stage successor"
	requestID := "disposition-refuse-" + v.access.TaskID
	_, err = RecoverWorkOrder(store.WithVerificationRecovery(operator, disposition), st, order.ID, requestID, time.Hour)
	if err == nil || !strings.Contains(RefusalDiagnostic(err), want) {
		t.Fatalf("disposition recover err=%v want %q", err, want)
	}
	afterOrder, afterJob, afterTask, afterEvents := snapshotRecovery(t, x, v.access.TaskID, order.ID)
	assertUnchanged(t, beforeOrder, afterOrder, beforeJob, afterJob, beforeTask, afterTask, beforeEvents, afterEvents)
	if !reflect.DeepEqual(beforeSnapshot, verificationPublicState(t, &observer)) {
		t.Fatal("disposition recover changed verification snapshot")
	}
}

// RefusalDiagnostic is the earlier diagnostic text that a typed refusal in
// err's chain wraps, or err's own text when err holds no typed refusal. The
// refusal's message is plain text for a person; the diagnostic keeps the IDs
// that a conformance case checks.
func RefusalDiagnostic(err error) string {
	var refusal *core.Refusal
	if errors.As(err, &refusal) && refusal.Unwrap() != nil {
		return refusal.Unwrap().Error()
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

// refusalUnchanged is what the typed refusal in err's chain states did not
// change, or empty when err holds none.
func refusalUnchanged(err error) string {
	var refusal *core.Refusal
	if errors.As(err, &refusal) {
		return refusal.Unchanged
	}
	return ""
}

// failOnce claims order and releases it with one retry-consuming outcome. The
// retry delay is one nanosecond, so the next claim never waits.
func failOnce(t *testing.T, x Fixture, order core.WorkOrder, outcome, detail, category string) core.WorkOrder {
	t.Helper()
	session := "fail-" + core.NewTaskID()
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	_, err = ReleaseWorkerClaim(x.Context, x.Backend, order.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: session, Reason: "The harness exited.", Outcome: outcome,
		FailureDetail: detail, FailureCategory: category, AutomaticRetryLimit: 5, InitialRetryDelay: time.Nanosecond, MaximumRetryDelay: time.Nanosecond})
	requireOK(t, err)
	return storedOrder(t, x, order)
}

func requireIdenticalStop(t *testing.T, x Fixture, label string, order core.WorkOrder) {
	t.Helper()
	stored := storedOrder(t, x, order)
	if stored.State != core.WorkOrderQueued || !stored.RetrySuppressed || stored.RetrySuppressionReason != core.IdenticalFailureSuppressionReason || !stored.NextRetryAt.IsZero() {
		t.Fatalf("%s: suppressed=%v reason=%q next retry=%s, want the identical failure stop at once", label, stored.RetrySuppressed, stored.RetrySuppressionReason, stored.NextRetryAt)
	}
	action, err := store.ReadNextAction(x.Context, x.Backend, order.TaskID, store.NextActionOptions{Now: time.Now().UTC(), Capabilities: map[core.Capability]bool{core.CapabilityRecoverWork: true, core.CapabilityOperateGates: true}})
	requireOK(t, err)
	if action.Details.StallReason != nextaction.StallIdenticalFailure || action.Details.LastFailure == nil || *action.Details.LastFailure != stored.LastFailureMessage {
		t.Fatalf("%s: next action %s/%q, want the identical_failure stop", label, action.Kind, action.Details.StallReason)
	}
	events, err := x.Backend.ListEvents(x.Context, order.TaskID)
	requireOK(t, err)
	if acted := tickTask(t, x, order.TaskID, time.Now().UTC().Add(48*time.Hour)); acted != 0 {
		t.Fatalf("%s: the clock acted %d times on the stop", label, acted)
	}
	after, err := x.Backend.ListEvents(x.Context, order.TaskID)
	requireOK(t, err)
	if got := storedOrder(t, x, order); !reflect.DeepEqual(got, stored) || len(after) != len(events) {
		t.Fatalf("%s: the clock changed the stopped order to %+v", label, got)
	}
}

// runRetryOnce proves one retry of an identical failure: the recovery keeps
// the failed outcome and detail, so the release that repeats them stops the
// order again at once, and every other release gets an ordinary retry
// (req-bounded-automatic-recovery REQ-2; DEC-207).
func runRetryOnce(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	const detail = "exit status 1: provider rejected the model"
	stopped := func(t *testing.T, outcome string) core.WorkOrder {
		t.Helper()
		order := newAggregateOrder(t, x)
		first := failOnce(t, x, order, outcome, detail, "")
		if first.RetrySuppressed || first.NextRetryAt.IsZero() || first.AutomaticRetryCount != 1 {
			t.Fatalf("first failure = suppressed %v next retry %s count %d, want an ordinary retry", first.RetrySuppressed, first.NextRetryAt, first.AutomaticRetryCount)
		}
		failOnce(t, x, order, outcome, detail, "")
		requireIdenticalStop(t, x, "second failure", order)
		return order
	}
	retryOnce := func(t *testing.T, order core.WorkOrder) string {
		t.Helper()
		request := "retry-once-" + order.ID
		_, err := RecoverWorkOrder(ctx, st, order.ID, request, time.Hour)
		requireOK(t, err)
		return request
	}
	for _, outcome := range []string{core.WorkOrderOutcomeChildFailure, core.WorkOrderOutcomeStalled} {
		t.Run(outcome, func(t *testing.T) {
			order := stopped(t, outcome)
			before := storedOrder(t, x, order)
			request := retryOnce(t, order)
			retried := storedOrder(t, x, order)
			if retried.State != core.WorkOrderQueued || retried.RetrySuppressed || retried.RetrySuppressionReason != "" || !retried.NextRetryAt.IsZero() || retried.AutomaticRetryCount != 0 ||
				retried.AutomaticRecoveryCount != 0 || !retried.AutomaticRecoveryWindowStartedAt.IsZero() || !retried.QueueEnteredAt.After(before.QueueEnteredAt) {
				t.Fatalf("retried order = %+v, want it queued again at the tail with no retry or recovery state", retried)
			}
			action, err := store.ReadNextAction(ctx, st, order.TaskID, store.NextActionOptions{Now: time.Now().UTC()})
			requireOK(t, err)
			if action.Kind != nextaction.KindQueued {
				t.Fatalf("next action after the retry = %s/%q, want an order that waits for an agent", action.Kind, action.Details.StallReason)
			}
			// The order that waits for its one retry takes no second recovery,
			// and a repeat of the first request changes nothing.
			_, err = RecoverWorkOrder(ctx, st, order.ID, request+"-again", time.Hour)
			if !errors.Is(err, store.ErrRefusal) || core.RefusalCodeOf(err) != core.OrderNotRecoverableCode {
				t.Fatalf("second recovery = %v, want %s", err, core.OrderNotRecoverableCode)
			}
			_, err = RecoverWorkOrder(ctx, st, order.ID, request, time.Hour)
			requireOK(t, err)
			if got := storedOrder(t, x, order); !reflect.DeepEqual(got, retried) {
				t.Fatalf("a refused or repeated recovery changed the order to %+v", got)
			}
			if acted := tickTask(t, x, order.TaskID, time.Now().UTC().Add(48*time.Hour)); acted != 0 {
				t.Fatalf("the clock acted %d times on the retried order", acted)
			}
			again := failOnce(t, x, order, outcome, detail, "")
			if again.AutomaticRetryCount != 1 {
				t.Fatalf("the retry consumed %d attempts, want 1", again.AutomaticRetryCount)
			}
			requireIdenticalStop(t, x, "repeated failure after the retry", order)
			// The order's own row carried the comparison across the recovery.
			if retried.LastAttemptOutcome != outcome || retried.LastFailureDetail != detail {
				t.Fatalf("retried order kept outcome %q detail %q, want %q %q", retried.LastAttemptOutcome, retried.LastFailureDetail, outcome, detail)
			}
			// The stop takes the act again.
			_, err = RecoverWorkOrder(ctx, st, order.ID, request+"-next", time.Hour)
			requireOK(t, err)
		})
	}
	t.Run("control", func(t *testing.T) {
		requireRetry := func(t *testing.T, label string, order core.WorkOrder) {
			t.Helper()
			if order.RetrySuppressed || order.NextRetryAt.IsZero() || order.AutomaticRetryCount != 1 {
				t.Fatalf("%s: suppressed=%v next retry=%s count=%d, want an ordinary retry", label, order.RetrySuppressed, order.NextRetryAt, order.AutomaticRetryCount)
			}
		}
		t.Run("DifferentDetail", func(t *testing.T) {
			order := stopped(t, core.WorkOrderOutcomeChildFailure)
			retryOnce(t, order)
			requireRetry(t, "another failure", failOnce(t, x, order, core.WorkOrderOutcomeChildFailure, "the disk is full", ""))
		})
		t.Run("DifferentOutcome", func(t *testing.T) {
			order := stopped(t, core.WorkOrderOutcomeChildFailure)
			retryOnce(t, order)
			requireRetry(t, "another outcome", failOnce(t, x, order, core.WorkOrderOutcomeStalled, detail, ""))
		})
		t.Run("EmptyDetail", func(t *testing.T) {
			order := stopped(t, core.WorkOrderOutcomeChildFailure)
			retryOnce(t, order)
			requireRetry(t, "a failure without detail", failOnce(t, x, order, core.WorkOrderOutcomeChildFailure, "", ""))
		})
		t.Run("TransientConnectivity", func(t *testing.T) {
			order := stopped(t, core.WorkOrderOutcomeChildFailure)
			retryOnce(t, order)
			start := time.Now().UTC()
			released := failOnce(t, x, order, core.WorkOrderOutcomeChildFailure, detail, core.WorkOrderFailureTransientConnectivity)
			requireRetry(t, "a connectivity failure", released)
			if wait := released.NextRetryAt.Sub(start); wait < core.TransientConnectivityRetryDelay(1)-time.Second || wait >= core.TransientConnectivityRetryDelay(2) {
				t.Fatalf("connectivity retry waits %s, want the first step of its own pacing", wait)
			}
		})
		t.Run("RecoveryOfAnotherStop", func(t *testing.T) {
			order := newAggregateOrder(t, x)
			failed := failOnce(t, x, order, core.WorkOrderOutcomeChildFailure, detail, "")
			failed.RetrySuppressed, failed.RetrySuppressionReason, failed.NextRetryAt = true, core.AttemptRetriesExhaustedReason, time.Time{}
			requireOK(t, UpdateWorkOrder(ctx, st, failed))
			retryOnce(t, order)
			if got := storedOrder(t, x, order); got.LastAttemptOutcome != "" || got.LastFailureDetail != detail {
				t.Fatalf("recovery of spent retries kept outcome %q detail %q, want none and the detail", got.LastAttemptOutcome, got.LastFailureDetail)
			}
			requireRetry(t, "the same failure after another recovery", failOnce(t, x, order, core.WorkOrderOutcomeChildFailure, detail, ""))
		})
		t.Run("Success", func(t *testing.T) {
			order := stopped(t, core.WorkOrderOutcomeChildFailure)
			retryOnce(t, order)
			session := "success-" + order.ID
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour})
			requireOK(t, err)
			action, err := store.ReadNextAction(ctx, st, order.TaskID, store.NextActionOptions{Now: time.Now().UTC()})
			requireOK(t, err)
			if action.Kind != nextaction.KindWorking {
				t.Fatalf("claimed retry reads %s, want working", action.Kind)
			}
			_, err = submitImplementation(x, core.WorkOrderCmdSubmitForReview, claimed, "submitted-head")
			requireOK(t, err)
			done := storedOrder(t, x, order)
			if done.State != core.WorkOrderSubmitted || done.RetrySuppressed || !done.NextRetryAt.IsZero() || done.AutomaticRetryCount != 0 {
				t.Fatalf("submitted order = %+v, want no retry state", done)
			}
			events, err := st.ListEvents(ctx, order.TaskID)
			requireOK(t, err)
			if acted := tickTask(t, x, order.TaskID, time.Now().UTC().Add(48*time.Hour)); acted != 0 {
				t.Fatalf("the clock acted %d times on the submitted order", acted)
			}
			after, err := st.ListEvents(ctx, order.TaskID)
			requireOK(t, err)
			if got := storedOrder(t, x, order); !reflect.DeepEqual(got, done) || len(after) != len(events) {
				t.Fatalf("the clock changed the submitted order to %+v", got)
			}
			action, err = store.ReadNextAction(ctx, st, order.TaskID, store.NextActionOptions{Now: time.Now().UTC()})
			requireOK(t, err)
			if action.Details.StallReason != "" {
				t.Fatalf("a submitted order still reads as the stop %q", action.Details.StallReason)
			}
		})
	})
}

// waitFixture is one caller and the acts of the wait cases.
type waitFixture struct {
	Fixture
	person context.Context
	owner  core.IdentityUser
}

// stoppedAt creates a task with one order that stopped at an identical
// failure, beside a second queued order of the same stage.
func (w waitFixture) stoppedAt(t *testing.T, stage core.Stage) core.WorkOrder {
	t.Helper()
	task := newAggregateTask(t, w.Fixture, stage)
	now := time.Now().UTC().Truncate(time.Microsecond)
	order := core.WorkOrder{ID: task.ID + "-" + string(stage) + "-1", TaskID: task.ID, Stage: stage, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA,
		QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now, RetrySuppressed: true, RetrySuppressionReason: core.IdenticalFailureSuppressionReason,
		LastAttemptOutcome: core.WorkOrderOutcomeChildFailure, LastFailureMessage: "the build failed", LastFailureDetail: "exit status 1", AutomaticRetryCount: 2}
	if stage == core.StageReview {
		order.ReviewRound, order.ReviewSeat = 1, 1
	}
	order.JobID = order.ID
	requireOK(t, w.Backend.CreateJob(w.Context, core.Job{ID: order.JobID, TaskID: task.ID, Stage: stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(w.Context, w.Backend, order))
	return order
}

func (w waitFixture) wait(ctx context.Context, order core.WorkOrder, target, request, reason string) (core.WorkOrder, error) {
	return taskops.ExecuteWorkOrder(ctx, w.Backend, order.TaskID, core.WorkOrderCmdRecover, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		return w.Backend.RecoverWorkOrderCommand(store.WithRecoveryWait(ctx, target), lease, order.ID, request, reason, time.Hour)
	})
}

// waitState is everything that a wait can change, on both tasks.
type waitState struct {
	Orders   [2][]core.WorkOrder
	Jobs     [2][]core.Job
	Events   [2][]core.Event
	Blocking [2][]string
	Tasks    [2]core.Task
}

func (w waitFixture) state(t *testing.T, taskID, targetID string) waitState {
	t.Helper()
	var state waitState
	for i, id := range []string{taskID, targetID} {
		if _, err := w.Backend.GetTask(w.Context, id); errors.Is(err, store.ErrNotFound) {
			continue
		}
		var err error
		state.Tasks[i], err = w.Backend.GetTask(w.Context, id)
		requireOK(t, err)
		state.Orders[i], err = w.Backend.ListTaskWorkOrdersStored(w.Context, id)
		requireOK(t, err)
		state.Jobs[i], err = w.Backend.ListJobs(w.Context, id)
		requireOK(t, err)
		state.Events[i], err = w.Backend.ListEvents(w.Context, id)
		requireOK(t, err)
		state.Blocking[i], err = w.Backend.ListBlockingTaskIDs(w.Context, id)
		requireOK(t, err)
	}
	return state
}

func requireWaitRefusal(t *testing.T, label string, err error, code, message string) {
	t.Helper()
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || !errors.Is(err, store.ErrRefusal) {
		t.Fatalf("%s: %v, want the refusal %s", label, err, code)
	}
	if refusal.Code != code || refusal.Message != message || refusal.Unchanged != "Conveyor did not recover the work order or change its dependencies." ||
		refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalOperator {
		t.Fatalf("%s: refusal %+v, want %s %q", label, refusal, code, message)
	}
}

// requireRefusedThenAccepted sends a refused wait, requires that neither task
// changed, and sends the corrected wait with the same request ID. The success
// proves that the refused request left no receipt and that the fixture
// reaches the write. named are the tasks that the refused request names
// besides target.
func (w waitFixture) requireRefusedThenAccepted(t *testing.T, order core.WorkOrder, target string, refused func(request string) error, code, message string, named ...string) {
	t.Helper()
	request := "wait-" + core.NewTaskID()
	states := func() []waitState {
		var out []waitState
		for _, id := range append([]string{target}, named...) {
			out = append(out, w.state(t, order.TaskID, id))
		}
		return out
	}
	before := states()
	requireWaitRefusal(t, code, refused(request), code, message)
	if after := states(); !reflect.DeepEqual(before, after) {
		t.Fatalf("%s changed the tasks:\nbefore %+v\nafter  %+v", code, before, after)
	}
	_, err := w.wait(w.person, order, target, request, "Needs the fix.")
	requireOK(t, err)
	if got, err := w.Backend.ListBlockingTaskIDs(w.Context, order.TaskID); err != nil || !slices.Equal(got, []string{target}) {
		t.Fatalf("the accepted control blocks on %v (%v), want %s", got, err, target)
	}
}

// runWaitForTask proves a recovery that waits for a named task: one
// transaction adds the dependency with its audit and recovers the order,
// which no agent can claim until that task merges. A refused or failed wait
// changes nothing (req-bounded-automatic-recovery REQ-2;
// component-task-lifecycle rules 6 and 9; component-work-orders rule 3).
func runWaitForTask(t *testing.T, x Fixture) {
	person, owner := bootstrapOwner(t, x)
	w := waitFixture{Fixture: x, person: person, owner: owner}
	st, ctx := x.Backend, x.Context
	claim := func(order core.WorkOrder) error {
		session := "wait-claim-" + core.NewTaskID()
		_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour})
		return err
	}
	merge := func(t *testing.T, taskID string) {
		t.Helper()
		_, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskMergeRecover})
		requireOK(t, err)
	}
	kinds := func(events []core.Event, kind string) []core.Event {
		var out []core.Event
		for _, event := range events {
			if event.Kind == kind {
				out = append(out, event)
			}
		}
		return out
	}

	for _, stage := range []core.Stage{core.StageImplement, core.StageVerify} {
		t.Run(string(stage), func(t *testing.T) {
			order, target := w.stoppedAt(t, stage), newAggregateTask(t, x)
			request := "wait-" + order.ID
			before := w.state(t, order.TaskID, target.ID)
			collected, collector := store.WithOccurrenceCollector(w.person)
			collected, outcome := store.WithMutationOutcome(collected)
			recovered, err := w.wait(collected, order, target.ID, " "+request+" ", "  Needs the schema first.  ")
			requireOK(t, err)
			if recovered.State != core.WorkOrderQueued || recovered.Claimable || recovered.QueueBlockedAt.IsZero() || recovered.OperatorDirection != "Needs the schema first." {
				t.Fatalf("answer = %+v, want a queued order that nobody can claim, with the direction", recovered)
			}
			after := w.state(t, order.TaskID, target.ID)
			if !slices.Equal(after.Blocking[0], []string{target.ID}) || !slices.ContainsFunc(after.Tasks[0].Dependencies, func(d core.TaskRelation) bool { return d.ID == target.ID }) {
				t.Fatalf("dependencies = %v / %+v, want %s", after.Blocking[0], after.Tasks[0].Dependencies, target.ID)
			}
			stored := storedOrder(t, x, order)
			if stored.LastAttemptOutcome != "" || stored.RetrySuppressed || stored.AutomaticRetryCount != 0 || stored.QueueBlockedAt.IsZero() || !stored.QueueEnteredAt.After(order.QueueEnteredAt) {
				t.Fatalf("stored order = %+v, want a recovered order with a new comparison, blocked at the tail", stored)
			}
			fresh := after.Events[0][len(before.Events[0]):]
			added, redispatched := kinds(fresh, "task.dependency_added"), kinds(fresh, "work_order.redispatched")
			if len(added) != 1 || len(redispatched) != 1 {
				t.Fatalf("events = %+v, want one dependency add and one recovery", fresh)
			}
			var dependency map[string]string
			requireOK(t, json.Unmarshal(added[0].Payload, &dependency))
			if !maps.Equal(dependency, map[string]string{"task_id": order.TaskID, "depends_on_task_id": target.ID, "reason": "Needs the schema first.", "request_id": request}) ||
				added[0].ActorID != store.UserActorID(w.owner.ID) || added[0].ActorRole != core.ActorUser || redispatched[0].ActorID != added[0].ActorID {
				t.Fatalf("dependency event = %+v by %s, want the task, target, reason, request and person", dependency, added[0].ActorID)
			}
			if got := len(collector.Events()); got != len(fresh) || !outcome.Committed() {
				t.Fatalf("collected %d events committed=%v, want the %d committed events", got, outcome.Committed(), len(fresh))
			}
			if !reflect.DeepEqual(before.Events[1], after.Events[1]) || !reflect.DeepEqual(before.Orders[1], after.Orders[1]) {
				t.Fatal("the wait changed the named task")
			}
			if err = claim(order); err == nil {
				t.Fatal("an agent claimed the order before the named task merged")
			}
			merge(t, target.ID)
			if err = claim(order); err != nil {
				t.Fatalf("claim after the merge: %v", err)
			}
		})
	}

	t.Run("TimedOutOrderOnAnExistingEdge", func(t *testing.T) {
		order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
		stopped := storedOrder(t, x, order)
		stopped.RetrySuppressed, stopped.RetrySuppressionReason, stopped.LastAttemptOutcome = false, "", ""
		requireOK(t, UpdateWorkOrder(ctx, st, stopped))
		timeoutQueuedOrder(t, x, stopped)
		_, err := st.AddTaskDependency(w.person, store.DependencyAdditionRequest{TaskID: order.TaskID, DependsOnTaskID: target.ID, Reason: "first", RequestID: "edge-" + order.ID})
		requireOK(t, err)
		before := w.state(t, order.TaskID, target.ID)
		request := "existing-" + order.ID
		_, err = w.wait(w.person, order, target.ID, request, "Still needs it.")
		requireOK(t, err)
		after := w.state(t, order.TaskID, target.ID)
		fresh := after.Events[0][len(before.Events[0]):]
		if len(kinds(fresh, "task.dependency_added")) != 0 || len(kinds(fresh, "work_order.recovered")) != 1 || !slices.Equal(after.Blocking[0], []string{target.ID}) {
			t.Fatalf("events %+v blocking %v, want one recovery and no second dependency", fresh, after.Blocking[0])
		}
		// The receipt of the request exists although the edge did, so the
		// same request ID with another reason conflicts.
		_, err = st.AddTaskDependency(w.person, store.DependencyAdditionRequest{TaskID: order.TaskID, DependsOnTaskID: target.ID, Reason: "another reason", RequestID: request})
		if !errors.Is(err, store.ErrTaskDependencyConflict) {
			t.Fatalf("reuse of the receipt = %v, want a conflict", err)
		}
		if stored := storedOrder(t, x, order); stored.State != core.WorkOrderQueued || stored.QueueBlockedAt.IsZero() {
			t.Fatalf("recovered order = %+v, want it queued and blocked", stored)
		}
		if err = claim(order); err == nil {
			t.Fatal("an agent claimed the order before the named task merged")
		}
		merge(t, target.ID)
		requireOK(t, claim(order))
	})

	t.Run("stage", func(t *testing.T) {
		for _, stage := range []core.Stage{core.StageSpec, core.StageReview, core.StageRisk} {
			order, target := w.stoppedAt(t, stage), newAggregateTask(t, x)
			before := w.state(t, order.TaskID, target.ID)
			_, err := w.wait(w.person, order, target.ID, "stage-"+order.ID, "Needs the fix.")
			requireWaitRefusal(t, string(stage), err, store.RecoveryWaitStageCode, "Only implementation and verification can wait for another task.")
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("the refused %s wait changed the tasks", stage)
			}
			// The same order takes the same recovery without a task to wait for.
			_, err = RecoverWorkOrder(w.person, st, order.ID, "stage-"+order.ID, time.Hour)
			requireOK(t, err)
		}
	})

	t.Run("access", func(t *testing.T) {
		member := func(t *testing.T, role core.WorkspaceRole) (context.Context, core.IdentityUser) {
			t.Helper()
			user, err := st.ProvisionIdentityUser(w.person, "wait-"+core.NewTaskID()+"@example.test", "Wait")
			requireOK(t, err)
			_, err = st.GrantWorkspaceRole(w.person, user.Email, x.Workspace, role)
			requireOK(t, err)
			return store.WithActor(x.Context, store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user
		}
		for _, tc := range []struct {
			name   string
			caller func(t *testing.T) context.Context
		}{
			{"RecoveryRightsOnly", func(*testing.T) context.Context {
				return store.WithRecoveryWaitRightWithheld(w.person, core.CapabilityOperateGates)
			}},
			{"GateRightsOnly", func(*testing.T) context.Context {
				return store.WithRecoveryWaitRightWithheld(w.person, core.CapabilityRecoverWork)
			}},
			{"MembershipEnded", func(t *testing.T) context.Context {
				caller, user := member(t, core.WorkspaceRoleOperator)
				// The caller could wait until the membership ended.
				order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
				_, err := w.wait(caller, order, target.ID, "member-"+order.ID, "Needs the fix.")
				requireOK(t, err)
				requireOK(t, st.RevokeWorkspaceRole(w.person, user.ID, x.Workspace))
				return caller
			}},
			{"ExecutorRole", func(t *testing.T) context.Context {
				caller, _ := member(t, core.WorkspaceRoleExecutor)
				return caller
			}},
			{"NotAPerson", func(*testing.T) context.Context {
				return store.WithActor(x.Context, store.SystemActor("queue:wait"))
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caller := tc.caller(t)
				order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
				w.requireRefusedThenAccepted(t, order, target.ID, func(request string) error {
					_, err := w.wait(caller, order, target.ID, request, "Needs the fix.")
					return err
				}, store.RecoveryWaitForbiddenCode, "You need recover_work and operate_gates to make a task wait for another task.")
			})
		}
	})

	t.Run("reason", func(t *testing.T) {
		for _, reason := range []string{"", " \n\t "} {
			order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
			w.requireRefusedThenAccepted(t, order, target.ID, func(request string) error {
				_, err := w.wait(w.person, order, target.ID, request, reason)
				return err
			}, store.RecoveryWaitReasonMissingCode, "A wait for another task needs a reason.")
		}
	})

	t.Run("invalid", func(t *testing.T) {
		closed := func(t *testing.T, state core.TaskState) string {
			t.Helper()
			id := fixtureTaskID()
			requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, CreatedAt: time.Now().UTC()}))
			return id
		}
		for _, tc := range []struct {
			name, code, message string
			target              func(t *testing.T, order core.WorkOrder) string
		}{
			{"BlankTarget", store.RecoveryWaitTaskInvalidCode, "The recovery request does not name a task to wait for.", func(*testing.T, core.WorkOrder) string { return " \t" }},
			{"MissingTarget", store.RecoveryWaitTaskNotFoundCode, "Conveyor cannot find the task that you named.", func(*testing.T, core.WorkOrder) string { return "no-such-task" }},
			{"Itself", store.RecoveryWaitSelfCode, "A task cannot wait for itself.", func(_ *testing.T, order core.WorkOrder) string { return " " + order.TaskID }},
			{"MergedTarget", store.RecoveryWaitTargetClosedCode, "The task you named is no longer open.", func(t *testing.T, _ core.WorkOrder) string { return closed(t, core.TaskMerged) }},
			{"ClosedTarget", store.RecoveryWaitTargetClosedCode, "The task you named is no longer open.", func(t *testing.T, _ core.WorkOrder) string { return closed(t, core.TaskClosed) }},
			{"DirectCycle", store.RecoveryWaitCycleCode, "These tasks would wait for each other.", func(t *testing.T, order core.WorkOrder) string {
				target := newAggregateTask(t, x)
				_, err := st.AddTaskDependency(w.person, store.DependencyAdditionRequest{TaskID: target.ID, DependsOnTaskID: order.TaskID, Reason: "reverse", RequestID: "cycle-" + target.ID})
				requireOK(t, err)
				return target.ID
			}},
			{"LongCycle", store.RecoveryWaitCycleCode, "These tasks would wait for each other.", func(t *testing.T, order core.WorkOrder) string {
				middle, target := newAggregateTask(t, x), newAggregateTask(t, x)
				for _, edge := range [][2]string{{middle.ID, order.TaskID}, {target.ID, middle.ID}} {
					_, err := st.AddTaskDependency(w.person, store.DependencyAdditionRequest{TaskID: edge[0], DependsOnTaskID: edge[1], Reason: "chain", RequestID: "cycle-" + edge[0]})
					requireOK(t, err)
				}
				return target.ID
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				order, control := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
				target := tc.target(t, order)
				w.requireRefusedThenAccepted(t, order, control.ID, func(request string) error {
					_, err := w.wait(w.person, order, target, request, "Needs the fix.")
					return err
				}, tc.code, tc.message, strings.TrimSpace(target))
			})
		}
		t.Run("TargetInAnotherWorkspace", func(t *testing.T) {
			foreign := x.Workspace + "-wait"
			foreignCtx := store.WithWorkspace(x.Context, foreign)
			_, err := st.BootstrapWorkspaceConfig(foreignCtx, &config.Config{Workspace: foreign, Repos: x.Config.Repos})
			requireOK(t, err)
			id := fixtureTaskID()
			requireOK(t, st.CreateTask(foreignCtx, core.Task{ID: id, Workspace: foreign, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}))
			order, control := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
			w.requireRefusedThenAccepted(t, order, control.ID, func(request string) error {
				_, err := w.wait(w.person, order, id, request, "Needs the fix.")
				return err
			}, store.RecoveryWaitTaskNotFoundCode, "Conveyor cannot find the task that you named.")
		})
		t.Run("CallerInAnotherWorkspace", func(t *testing.T) {
			order, control := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
			// The person has no role there, so the workspace of the request
			// answers before anything reads the order.
			w.requireRefusedThenAccepted(t, order, control.ID, func(request string) error {
				_, err := w.wait(store.WithWorkspace(w.person, x.Workspace+"-foreign"), order, control.ID, request, "Needs the fix.")
				return err
			}, store.RecoveryWaitForbiddenCode, "You need recover_work and operate_gates to make a task wait for another task.")
		})
		t.Run("MissingOrder", func(t *testing.T) {
			target := newAggregateTask(t, x)
			_, err := w.wait(w.person, core.WorkOrder{ID: "no-such-order", TaskID: target.ID}, target.ID, "missing-"+target.ID, "Needs the fix.")
			requireWaitRefusal(t, "missing order", err, store.RecoveryWaitOrderNotFoundCode, "Conveyor cannot find this work order.")
		})
		t.Run("ClosedTask", func(t *testing.T) {
			order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
			merge(t, order.TaskID)
			before := w.state(t, order.TaskID, target.ID)
			_, err := w.wait(w.person, order, target.ID, "closed-"+order.ID, "Needs the fix.")
			requireWaitRefusal(t, "closed task", err, store.RecoveryWaitTaskClosedCode, "This task is no longer open.")
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatal("the refused wait changed the tasks")
			}
		})
		t.Run("Verification", func(t *testing.T) {
			order, target := w.stoppedAt(t, core.StageVerify), newAggregateTask(t, x)
			w.requireRefusedThenAccepted(t, order, target.ID, func(request string) error {
				_, err := w.wait(store.WithVerificationRecovery(w.person, &store.VerificationRecovery{Reason: "Checked.", Dispositions: []store.VerificationRecoveryDisposition{{RunID: "run", OperationIDs: []string{}, Disposition: "not_applied"}}}), order, target.ID, request, "Needs the fix.")
				return err
			}, store.RecoveryWaitVerificationCode, "Record verification results separately from waiting for a task.")
		})
		t.Run("OrderThatNeedsNoRecovery", func(t *testing.T) {
			// A refusal of the recovery itself keeps its own code, and the
			// dependency is not added either.
			order, target := newAggregateOrder(t, x), newAggregateTask(t, x)
			before := w.state(t, order.TaskID, target.ID)
			_, err := w.wait(w.person, order, target.ID, "healthy-"+order.ID, "Needs the fix.")
			if core.RefusalCodeOf(err) != core.OrderNotRecoverableCode {
				t.Fatalf("wait on a healthy order = %v, want %s", err, core.OrderNotRecoverableCode)
			}
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatal("the refused wait changed the tasks")
			}
		})
	})

	t.Run("replay", func(t *testing.T) {
		const conflict = "This request ID was used for a different request."
		order, target, other := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x), newAggregateTask(t, x)
		request := "replay-" + order.ID
		_, err := w.wait(w.person, order, target.ID, request, "Needs the fix.")
		requireOK(t, err)
		unchanged := func(t *testing.T, label string, act func() (core.WorkOrder, error)) (core.WorkOrder, error) {
			t.Helper()
			before := w.state(t, order.TaskID, target.ID)
			answer, err := act()
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("%s changed the tasks", label)
			}
			return answer, err
		}
		requireReplay := func(t *testing.T, label string, claimable bool) {
			t.Helper()
			collected, outcome := store.WithMutationOutcome(w.person)
			answer, err := unchanged(t, label, func() (core.WorkOrder, error) {
				return w.wait(collected, order, target.ID, request, " Needs the fix. ")
			})
			requireOK(t, err)
			if answer.ID != order.ID || answer.State != core.WorkOrderQueued || answer.Claimable != claimable || outcome.Committed() {
				t.Fatalf("%s = %+v committed=%v, want the current order and no write", label, answer, outcome.Committed())
			}
		}
		requireReplay(t, "replay", false)
		second, err := st.ProvisionIdentityUser(w.person, "replay-"+core.NewTaskID()+"@example.test", "Second")
		requireOK(t, err)
		_, err = st.GrantWorkspaceRole(w.person, second.Email, x.Workspace, core.WorkspaceRoleOperator)
		requireOK(t, err)
		for _, tc := range []struct {
			name   string
			ctx    context.Context
			target string
			reason string
		}{
			{"changed target", w.person, other.ID, "Needs the fix."},
			{"changed reason", w.person, target.ID, "Needs another fix."},
			{"changed person", store.WithActor(x.Context, store.Actor{ID: store.UserActorID(second.ID), Role: core.ActorUser}), target.ID, "Needs the fix."},
		} {
			_, err := unchanged(t, tc.name, func() (core.WorkOrder, error) { return w.wait(tc.ctx, order, tc.target, request, tc.reason) })
			requireWaitRefusal(t, tc.name, err, store.RecoveryWaitRequestConflictCode, conflict)
		}
		_, err = st.RemoveTaskDependency(w.person, store.DependencyRemovalRequest{TaskID: order.TaskID, DependsOnTaskID: target.ID, Reason: "not needed", RequestID: "unlink-" + order.ID})
		requireOK(t, err)
		requireReplay(t, "replay after the removal", true)
		if blocking, err := st.ListBlockingTaskIDs(ctx, order.TaskID); err != nil || len(blocking) != 0 {
			t.Fatalf("blocking = %v (%v), want none after the removal", blocking, err)
		}
		// The same request ID without a task to wait for keeps today's answer.
		_, err = unchanged(t, "recovery without the field", func() (core.WorkOrder, error) { return RecoverWorkOrder(w.person, st, order.ID, request, time.Hour) })
		requireOK(t, err)

		t.Run("RecoveryReceiptAlone", func(t *testing.T) {
			order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
			_, err := RecoverWorkOrderWithDirection(w.person, st, order.ID, "half-"+order.ID, "Needs the fix.", time.Hour)
			requireOK(t, err)
			before := w.state(t, order.TaskID, target.ID)
			_, err = w.wait(w.person, order, target.ID, "half-"+order.ID, "Needs the fix.")
			requireWaitRefusal(t, "recovery receipt alone", err, store.RecoveryWaitRequestConflictCode, conflict)
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatal("the refused wait changed the tasks")
			}
		})
		t.Run("DependencyReceiptAlone", func(t *testing.T) {
			order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, x)
			_, err := st.AddTaskDependency(w.person, store.DependencyAdditionRequest{TaskID: order.TaskID, DependsOnTaskID: target.ID, Reason: "Needs the fix.", RequestID: "half-" + order.ID})
			requireOK(t, err)
			before := w.state(t, order.TaskID, target.ID)
			_, err = w.wait(w.person, order, target.ID, "half-"+order.ID, "Needs the fix.")
			requireWaitRefusal(t, "dependency receipt alone", err, store.RecoveryWaitRequestConflictCode, conflict)
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatal("the refused wait changed the tasks")
			}
			_, err = w.wait(w.person, order, target.ID, "whole-"+order.ID, "Needs the fix.")
			requireOK(t, err)
		})
	})

	t.Run("fault", func(t *testing.T) {
		injected := errors.New("the recovery failed after the dependency")
		for _, stage := range []core.Stage{core.StageImplement, core.StageVerify} {
			order, target := w.stoppedAt(t, stage), newAggregateTask(t, x)
			request := "fault-" + order.ID
			before := w.state(t, order.TaskID, target.ID)
			collected, outcome := store.WithMutationOutcome(w.person)
			reached := 0
			failing := store.WithVerificationFault(collected, func(step string) error {
				if step != "wait_recovery" {
					return nil
				}
				reached++
				return injected
			})
			if _, err := w.wait(failing, order, target.ID, request, "Needs the fix."); !errors.Is(err, injected) || reached != 1 {
				t.Fatalf("faulted wait = %v after %d hits, want the injected failure once", err, reached)
			}
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("the failed wait left a change:\nbefore %+v\nafter  %+v", before, after)
			}
			if outcome.Committed() {
				t.Fatal("the failed wait reported a commit")
			}
			_, err := w.wait(w.person, order, target.ID, request, "Needs the fix.")
			requireOK(t, err)
			after := w.state(t, order.TaskID, target.ID)
			fresh := after.Events[0][len(before.Events[0]):]
			if len(kinds(fresh, "task.dependency_added")) != 1 || len(kinds(fresh, "work_order.redispatched")) != 1 || !slices.Equal(after.Blocking[0], []string{target.ID}) {
				t.Fatalf("retry of the same request recorded %+v on %v, want both acts once", fresh, after.Blocking[0])
			}
		}
	})
}
