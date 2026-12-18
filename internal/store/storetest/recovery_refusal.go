package storetest

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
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
	if core.RefusalCodeOf(err) != core.OrderSupersededCode || !strings.Contains(RefusalDiagnostic(err), "was superseded by same-stage successor") || refusalUnchanged(err) != core.RecoveryOpClaim.Unchanged() {
		t.Fatalf("claim err=%v", err)
	}
	_, err = ClaimWorkOrder(ctx, st, newer.ID, core.WorkOrderClaim{
		SessionID: "plain-queued-next", ClientToken: "plain-queued-next", ClaimantID: "worker", Lease: time.Minute,
	})
	if core.RefusalCodeOf(err) != core.VerifyStageChangedCode || !strings.Contains(RefusalDiagnostic(err), "next_stage is implement, not verify") {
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
	if core.RefusalCodeOf(err) != core.OrderAdvancedReviewCode || !strings.Contains(RefusalDiagnostic(err), "has advanced to review") || refusalUnchanged(err) != core.RecoveryOpClaim.Unchanged() {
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
	if core.RefusalCodeOf(err) != core.PlanRevisionUnreadableCode || !strings.Contains(RefusalDiagnostic(err), "unreadable plan-revision request") || refusalUnchanged(err) != core.RecoveryOpClaim.Unchanged() {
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
