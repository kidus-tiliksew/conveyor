package storetest

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// RunPlanRiskOrderConformance proves on every backend that a plan version
// entering plan awaiting approval gets one risk order when the need decision
// calls for one, in the transaction of its entry: plan submission, intake
// with a plan for approval, and an attached plan; that a plan approved at
// intake, an off task, and a task at high get none; that a redirect, a later
// version, and an operator exit cancel the open order and approval does not;
// that under enforce approval waits for the order and changes nothing; and
// that a risk agent rating counts once its version is approved, in either
// order (req-risk-based-review AC-4.3, AC-4.7 to AC-4.9, AC-12.3, AC-1.6;
// req-task-plan-state AC-1.2, AC-1.3, AC-3.1, AC-3.2;
// component-plan-state invariants 9 and 10; component-risk-review invariants 12 and
// 13).
func RunPlanRiskOrderConformance(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	person := core.AuthenticatedCredential{ID: "pat_plan_risk_orders", OwnerUserID: "usr_plan_risk_orders", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	personCtx := store.WithActor(store.WithCredential(ctx, person), store.Actor{ID: store.UserActorID(person.OwnerUserID), Role: core.ActorUser})
	repo := "conveyor"
	if x.Config != nil && len(x.Config.Repos) > 0 {
		repo = x.Config.Repos[0].Name
	}
	policy := func(mode riskpolicy.Mode) *riskpolicy.Policy {
		return &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
	}
	newTask := func(mode riskpolicy.Mode, state core.TaskState, next core.Stage) core.Task {
		id := core.NewTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Source: "api", Repo: repo, Title: id, Body: "Plan risk orders " + id, BaseBranch: "main",
			Branch: "conveyor/task-" + id, State: state, NextStage: next, PlanState: core.PlanNeeded, PolicyVersion: 1,
			CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		task.SetupContract = config.PolicyContract{MaxBounces: 3}
		if mode != "" {
			task.SetupContract.Risk = policy(mode)
		}
		return task
	}
	// planningTask files a task whose plan order is running, so a plan
	// submission can take it to the plan approval gate.
	planningTask := func(t *testing.T, mode riskpolicy.Mode) core.Task {
		t.Helper()
		task := newTask(mode, core.TaskRunning, core.StageSpec)
		requireOK(t, st.CreateTask(ctx, task))
		return task
	}
	plan := planRiskPlan(riskpolicy.TierHigh, "Kept as plan text.")
	submit := func(taskID string) (core.Task, error) {
		outcome, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{
			Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
			PlanState:   &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
			PlanVersion: &core.SpecVersion{Content: plan, Acceptance: []byte(`[]`), Decomposition: []byte(`[]`), Agent: "codex", Model: "planner"},
		})
		return outcome.Task, err
	}
	mustSubmit := func(t *testing.T, taskID string) {
		t.Helper()
		task, err := submit(taskID)
		requireOK(t, err)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval || task.PlanState != core.PlanAwaitingApproval {
			t.Fatalf("submitted task=%s/%s plan %s", task.State, task.GateKind, task.PlanState)
		}
	}
	planOrders := func(t *testing.T, taskID string) []core.RiskOrder {
		t.Helper()
		orders, err := st.ListTaskRiskOrders(ctx, taskID)
		requireOK(t, err)
		var plans []core.RiskOrder
		for _, order := range orders {
			if order.Subject.PlanVersion > 0 {
				plans = append(plans, order)
			}
		}
		return plans
	}
	requireOrders := func(t *testing.T, taskID string, versions ...int) []core.RiskOrder {
		t.Helper()
		orders := planOrders(t, taskID)
		if len(orders) != len(versions) {
			t.Fatalf("plan risk orders=%+v, want versions %v", orders, versions)
		}
		for i, version := range versions {
			if orders[i].Subject.PlanVersion != version || orders[i].Order.Stage != core.StageRisk || orders[i].Order.TaskID != taskID {
				t.Fatalf("risk order %d=%+v, want plan version %d", i, orders[i], version)
			}
		}
		return orders
	}
	orderState := func(t *testing.T, id string) core.WorkOrder {
		t.Helper()
		order, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		return order
	}
	requireCancelled := func(t *testing.T, id, reason string) {
		t.Helper()
		if order := orderState(t, id); order.State != core.WorkOrderCancelled || order.RetrySuppressionReason != reason {
			t.Fatalf("risk order %s=%s/%q, want cancelled for %q", id, order.State, order.RetrySuppressionReason, reason)
		}
	}
	setPlanState := func(t *testing.T, taskID string, to core.PlanState) {
		t.Helper()
		_, err := taskops.ExecuteSetupChange(ctx, st, taskID, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
			return st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: taskID, RequestID: core.NewTaskID(), Reason: "operator plan act", Policy: &store.TaskPolicyChange{PlanState: &to}})
		})
		requireOK(t, err)
	}
	attach := func(t *testing.T, taskID, requestID string) store.AttachPlanResult {
		t.Helper()
		result, err := taskops.ExecuteSetupChange(ctx, st, taskID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{Pause: true, TaskID: taskID, RequestID: requestID, Reason: "operator plan", Plan: plan})
		})
		requireOK(t, err)
		return result
	}
	rate := func(t *testing.T, taskID, orderID, session string, tier riskpolicy.Tier) {
		t.Helper()
		_, err := ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{ClaimantID: "run:plan-risk", SessionID: session, ClientToken: session + "-token",
			Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		_, err = taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
			return st.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: orderID,
				Claim: core.WorkOrderClaimIdentity{ClaimantID: "run:plan-risk", SessionID: session}, Tier: tier, Reason: "Rated from the plan."})
		})
		requireOK(t, err)
	}
	tier := func(t *testing.T, taskID string) riskpolicy.Tier {
		t.Helper()
		ratings, err := st.ListTaskRiskRatings(ctx, taskID)
		requireOK(t, err)
		if setter, ok := core.RiskTierOf(ratings); ok {
			return setter.Tier
		}
		return ""
	}

	t.Run("SubmissionCreatesOneOrderPerVersion", func(t *testing.T) {
		for _, mode := range []riskpolicy.Mode{riskpolicy.ModeRecord, riskpolicy.ModeEnforce} {
			task := planningTask(t, mode)
			mustSubmit(t, task.ID)
			orders := requireOrders(t, task.ID, 1)
			if orders[0].Order.State != core.WorkOrderQueued || !orders[0].Order.Claimable {
				t.Fatalf("%s: risk order=%+v, want queued and claimable", mode, orders[0])
			}
			latest, ok, err := st.GetLatestSpecVersion(ctx, task.ID)
			requireOK(t, err)
			if !ok || latest.Version != 1 || latest.Content != plan || latest.Origin != core.PlanOriginPlanOrder || latest.Approved {
				t.Fatalf("%s: plan version=%+v ok=%t", mode, latest, ok)
			}
			if ratings, err := st.ListTaskRiskRatings(ctx, task.ID); err != nil || len(ratings) != 0 {
				t.Fatalf("%s: plan text recorded ratings %+v err=%v", mode, ratings, err)
			}
			// A replayed submission is refused by the lifecycle and records
			// no second version and no second order.
			if _, err := submit(task.ID); err == nil {
				t.Fatalf("%s: a second submission at the gate was accepted", mode)
			}
			requireOrders(t, task.ID, 1)
			if latest, _, _ := st.GetLatestSpecVersion(ctx, task.ID); latest.Version != 1 {
				t.Fatalf("%s: a refused submission recorded version %d", mode, latest.Version)
			}
		}
	})

	t.Run("RefusedSubmissionRecordsNothing", func(t *testing.T) {
		// The lifecycle refuses gate.spec from a parked task, so the
		// command's transaction must roll back the version and the order.
		if _, err := core.TransitionTask(core.TaskParked, core.TaskGateSpec); err == nil {
			t.Fatal("the lifecycle admits gate.spec from parked; choose another refused state")
		}
		task := newTask(riskpolicy.ModeEnforce, core.TaskParked, core.StageSpec)
		requireOK(t, st.CreateTask(ctx, task))
		before, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		if _, err := submit(task.ID); err == nil {
			t.Fatal("a submission from a parked task was accepted")
		}
		if _, ok, err := st.GetLatestSpecVersion(ctx, task.ID); err != nil || ok {
			t.Fatalf("a refused submission recorded a plan version: ok=%t err=%v", ok, err)
		}
		requireOrders(t, task.ID)
		after, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		if len(after) != len(before) {
			t.Fatalf("a refused submission appended events: %d -> %d", len(before), len(after))
		}
	})

	t.Run("OffAndHighCreateNone", func(t *testing.T) {
		off := planningTask(t, "")
		mustSubmit(t, off.ID)
		requireOrders(t, off.ID)
		offMode := planningTask(t, riskpolicy.ModeOff)
		mustSubmit(t, offMode.ID)
		requireOrders(t, offMode.ID)
		high := planningTask(t, riskpolicy.ModeEnforce)
		_, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: high.ID, Source: core.RiskSourcePerson, Tier: riskpolicy.TierHigh, Reason: "Operator raised it.", ActorID: "user:operator"}, store.RiskSeatSettings{})
		requireOK(t, err)
		mustSubmit(t, high.ID)
		requireOrders(t, high.ID)
		// With no order, enforce approval does not wait.
		requireOK(t, st.ApproveSpecVersion(ctx, high.ID, 1))
	})

	t.Run("IntakeCreatesOrderUnlessApproved", func(t *testing.T) {
		for _, mode := range []riskpolicy.Mode{riskpolicy.ModeRecord, riskpolicy.ModeEnforce} {
			pending := newTask(mode, core.TaskQueued, core.StageTriage)
			pending.PlanState = ""
			pending.IntakePlan = &core.IntakePlan{Content: plan}
			requireOK(t, st.CreateTaskWithDependenciesAndContext(personCtx, pending, nil, store.TaskContextInput{}))
			if orders := requireOrders(t, pending.ID, core.IntakePlanVersion); orders[0].Order.State != core.WorkOrderQueued {
				t.Fatalf("%s: intake risk order=%+v", mode, orders[0])
			}
			approved := newTask(mode, core.TaskQueued, core.StageTriage)
			approved.PlanState = ""
			approved.IntakePlan = &core.IntakePlan{Content: plan, Approved: true}
			requireOK(t, st.CreateTaskWithDependenciesAndContext(personCtx, approved, nil, store.TaskContextInput{}))
			requireOrders(t, approved.ID)
		}
		off := newTask(riskpolicy.ModeOff, core.TaskQueued, core.StageTriage)
		off.PlanState = ""
		off.IntakePlan = &core.IntakePlan{Content: plan}
		requireOK(t, st.CreateTaskWithDependenciesAndContext(personCtx, off, nil, store.TaskContextInput{}))
		requireOrders(t, off.ID)
	})

	t.Run("AttachCreatesOrderAndReplaysWithoutDuplicate", func(t *testing.T) {
		for _, next := range []core.Stage{core.StageTriage, core.StageSpec} {
			task := newTask(riskpolicy.ModeEnforce, core.TaskQueued, next)
			requireOK(t, st.CreateTask(ctx, task))
			first := attach(t, task.ID, "attach-"+task.ID)
			if first.PlanVersion != 1 || first.Task.PlanState != core.PlanAwaitingApproval {
				t.Fatalf("attach from %s=%+v", next, first)
			}
			requireOrders(t, task.ID, 1)
			replay := attach(t, task.ID, "attach-"+task.ID)
			if replay.PlanVersion != 1 {
				t.Fatalf("attach replay=%+v", replay)
			}
			requireOrders(t, task.ID, 1)
		}
	})

	t.Run("RedirectCancelsTheOpenOrder", func(t *testing.T) {
		task := planningTask(t, riskpolicy.ModeRecord)
		mustSubmit(t, task.ID)
		order := requireOrders(t, task.ID, 1)[0]
		// A claimed order is cancelled too, and its claim ends.
		_, err := ClaimWorkOrder(ctx, st, order.Order.ID, core.WorkOrderClaim{ClaimantID: "run:plan-risk", SessionID: "redirect-risk", ClientToken: "redirect-risk-token",
			Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		_, err = taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskInterventionRedirect, NextStage: core.StageSpec, ProjectStages: true,
			PlanState: &taskops.PlanStateMove{To: core.PlanNeeded, Cause: core.PlanCausePlanRedirected}})
		requireOK(t, err)
		requireCancelled(t, order.Order.ID, store.PlanRiskRedirectedReason)
		if cancelled := orderState(t, order.Order.ID); cancelled.SessionID != "" {
			t.Fatalf("cancelled risk order kept its claim: %+v", cancelled)
		}
	})

	t.Run("OperatorExitCancelsTheOpenOrder", func(t *testing.T) {
		for _, to := range []core.PlanState{core.PlanNeeded, core.PlanNotRequired} {
			task := planningTask(t, riskpolicy.ModeEnforce)
			mustSubmit(t, task.ID)
			order := requireOrders(t, task.ID, 1)[0]
			setPlanState(t, task.ID, to)
			requireCancelled(t, order.Order.ID, store.PlanRiskOperatorExitReason)
		}
	})

	t.Run("RecordApprovalKeepsTheOrderAndALaterVersionReplacesIt", func(t *testing.T) {
		task := planningTask(t, riskpolicy.ModeRecord)
		mustSubmit(t, task.ID)
		first := requireOrders(t, task.ID, 1)[0]
		requireOK(t, st.ApproveSpecVersion(ctx, task.ID, 1))
		if order := orderState(t, first.Order.ID); order.State != core.WorkOrderQueued {
			t.Fatalf("record approval ended the risk order: %+v", order)
		}
		// Leaving planning completed cancels nothing; the later version that
		// enters plan awaiting approval replaces the earlier one.
		setPlanState(t, task.ID, core.PlanNeeded)
		if order := orderState(t, first.Order.ID); order.State != core.WorkOrderQueued {
			t.Fatalf("leaving planning completed ended the risk order: %+v", order)
		}
		attach(t, task.ID, "replace-"+task.ID)
		orders := requireOrders(t, task.ID, 1, 2)
		requireCancelled(t, first.Order.ID, store.PlanRiskReplacedReason)
		if orders[1].Order.State != core.WorkOrderQueued {
			t.Fatalf("version 2 risk order=%+v", orders[1])
		}
	})

	t.Run("EnforceApprovalWaitsForTheOrder", func(t *testing.T) {
		task := planningTask(t, riskpolicy.ModeEnforce)
		mustSubmit(t, task.ID)
		order := requireOrders(t, task.ID, 1)[0]
		refuse := func(t *testing.T, state core.WorkOrderState) {
			t.Helper()
			before, err := st.ListEvents(ctx, task.ID)
			requireOK(t, err)
			err = st.ApproveSpecVersion(ctx, task.ID, 1)
			var refusal *store.PlanRiskRatingOpenError
			if !errors.As(err, &refusal) || refusal.WorkOrderID != order.Order.ID || refusal.PlanVersion != 1 || refusal.State != state || !errors.Is(err, store.ErrPlanRiskRatingOpen) {
				t.Fatalf("approval with a %s risk order: %v", state, err)
			}
			after, err := st.ListEvents(ctx, task.ID)
			requireOK(t, err)
			current, err := st.GetTask(ctx, task.ID)
			requireOK(t, err)
			if _, approved, _ := st.GetApprovedSpecVersion(ctx, task.ID); approved || len(after) != len(before) || current.PlanState != core.PlanAwaitingApproval {
				t.Fatalf("refused approval changed the task: approved=%t events %d -> %d plan %s", approved, len(before), len(after), current.PlanState)
			}
		}
		refuse(t, core.WorkOrderQueued)
		session := "enforce-risk"
		_, err := ClaimWorkOrder(ctx, st, order.Order.ID, core.WorkOrderClaim{ClaimantID: "run:plan-risk", SessionID: session, ClientToken: session + "-token",
			Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		refuse(t, core.WorkOrderClaimed)
		_, err = taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
			return st.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: order.Order.ID,
				Claim: core.WorkOrderClaimIdentity{ClaimantID: "run:plan-risk", SessionID: session}, Tier: riskpolicy.TierMedium, Reason: "Rated from the plan."})
		})
		requireOK(t, err)
		// Rated before approval: the rating waits for the approval to count.
		if got := tier(t, task.ID); got != "" {
			t.Fatalf("an unapproved version set the tier %s", got)
		}
		requireOK(t, st.ApproveSpecVersion(ctx, task.ID, 1))
		if got := tier(t, task.ID); got != riskpolicy.TierMedium {
			t.Fatalf("tier after approval=%q, want medium", got)
		}

		// Cancellation also ends the wait.
		cancelled := planningTask(t, riskpolicy.ModeEnforce)
		mustSubmit(t, cancelled.ID)
		open := requireOrders(t, cancelled.ID, 1)[0]
		_, err = taskops.ExecuteWorkOrder(ctx, st, cancelled.ID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			order, _, cancelErr := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: open.Order.ID, Reason: "operator ended the wait"})
			return order, cancelErr
		})
		requireOK(t, err)
		requireOK(t, st.ApproveSpecVersion(ctx, cancelled.ID, 1))
	})

	// A risk agent's release with no decision request at the plan approval
	// gate of an enforcing task is recovered as a plain release is: the clock
	// schedules it, recovers it once, and leaves the gate, the plan state, and
	// the ratings as they are. Under record, the clock leaves the gated
	// task's released risk order alone (feature-stops-clear-themselves
	// change 1; component-work-orders invariant 46; DEC-185(1);
	// req-bounded-automatic-recovery AC-1.1, AC-2.3).
	t.Run("ClockRecoversAReleasedPlanGateRiskOrder", func(t *testing.T) {
		releaseRisk := func(t *testing.T, taskID, orderID string) {
			t.Helper()
			session := "release-" + orderID
			claimed, err := ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{ClaimantID: "run:plan-risk", SessionID: session, ClientToken: session + "-token",
				Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
			requireOK(t, err)
			_, err = ReleaseWorkerClaim(ctx, st, orderID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: session, Reason: "model at capacity",
				Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
			requireOK(t, err)
			if released := orderState(t, orderID); released.State != core.WorkOrderQueued || !released.RetrySuppressed || released.LastAttemptOutcome != core.WorkOrderOutcomeReleased {
				t.Fatalf("released risk order=%+v", released)
			}
		}
		discovered := func(t *testing.T, taskID string, at time.Time) bool {
			t.Helper()
			ids, err := st.ListElapsedWorkOrderTaskIDs(ctx, at)
			requireOK(t, err)
			return slices.Contains(ids, taskID)
		}
		requireGate := func(t *testing.T, taskID string) {
			t.Helper()
			gated, err := st.GetTask(ctx, taskID)
			requireOK(t, err)
			if gated.State != core.TaskAwaiting || gated.GateKind != core.GateKindPlanApproval || gated.PlanState != core.PlanAwaitingApproval {
				t.Fatalf("task after the clock=%s/%s plan %s, want it still at the plan approval gate", gated.State, gated.GateKind, gated.PlanState)
			}
			ratings, err := st.ListTaskRiskRatings(ctx, taskID)
			requireOK(t, err)
			if len(ratings) != 0 {
				t.Fatalf("the clock recorded ratings %+v", ratings)
			}
		}

		task := planningTask(t, riskpolicy.ModeEnforce)
		mustSubmit(t, task.ID)
		order := requireOrders(t, task.ID, 1)[0].Order
		releaseRisk(t, task.ID, order.ID)
		at := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
		if !discovered(t, task.ID, at) {
			t.Fatal("discovery missed the released plan gate risk order")
		}
		tickTask(t, x, task.ID, at)
		scheduled := orderState(t, order.ID)
		if !scheduled.NextAutomaticRecoveryAt.Equal(at.Add(time.Minute)) || !scheduled.RetrySuppressed || scheduled.AutomaticRecoveryCount != 0 {
			t.Fatalf("scheduled risk order next=%s suppressed=%v count=%d", scheduled.NextAutomaticRecoveryAt, scheduled.RetrySuppressed, scheduled.AutomaticRecoveryCount)
		}
		requireGate(t, task.ID)
		if acted := tickTask(t, x, task.ID, scheduled.NextAutomaticRecoveryAt); acted != 1 {
			t.Fatalf("the due tick acted %d times, want 1", acted)
		}
		recovered := orderState(t, order.ID)
		if recovered.State != core.WorkOrderQueued || recovered.RetrySuppressed || recovered.AutomaticRecoveryCount != 1 || recovered.LastAttemptOutcome != "" {
			t.Fatalf("recovered risk order=%+v, want it claimable and counted once", recovered)
		}
		requireGate(t, task.ID)
		if open := requireOrders(t, task.ID, 1)[0]; !open.Open() {
			t.Fatalf("recovered risk order is not open: %+v", open)
		}

		// The rating agent stops with a question. The clock leaves the order to
		// a person, and after the answer it recovers the order's next stop. The
		// gate and the ratings stay as they are throughout.
		asked := planningTask(t, riskpolicy.ModeEnforce)
		mustSubmit(t, asked.ID)
		question := requireOrders(t, asked.ID, 1)[0].Order
		claimRisk := func(t *testing.T, session, claimant string, lease time.Duration) core.WorkOrder {
			t.Helper()
			claimed, err := ClaimWorkOrder(ctx, st, question.ID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: session + question.ID, ClientToken: session + question.ID,
				Agent: "claude-code", Model: "risk-model", Lease: lease, ExecutionTimeout: time.Hour})
			requireOK(t, err)
			return claimed
		}
		stopped := claimRisk(t, "question-", "run:plan-risk", time.Hour)
		_, err := ReleaseWorkerClaim(ctx, st, question.ID, stopped.ClaimantID, core.WorkOrderRelease{SessionID: stopped.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached,
			Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased, Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Which clause sets the tier?"}})
		requireOK(t, err)
		nextKind := func(t *testing.T, now time.Time) string {
			t.Helper()
			action, err := store.ReadNextAction(ctx, st, asked.ID, store.NextActionOptions{Now: now})
			requireOK(t, err)
			return action.Kind
		}
		gateBefore, err := st.GetTask(ctx, asked.ID)
		requireOK(t, err)
		waiting := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
		if discovered(t, asked.ID, waiting) || tickTask(t, x, asked.ID, waiting) != 0 || nextKind(t, waiting) != nextaction.KindAgentQuestion {
			t.Fatal("the clock or the next action passed over the risk order's question")
		}
		if got := orderState(t, question.ID); !got.NextAutomaticRecoveryAt.IsZero() || !got.Checkpoint.Open() {
			t.Fatalf("the unanswered risk order=%+v, want it left alone", got)
		}
		person := store.Actor{ID: "user:risk-answer", Role: core.ActorHuman}
		_, err = RecoverWorkOrder(store.WithActor(ctx, person), st, question.ID, "answer-"+question.ID, time.Hour)
		requireOK(t, err)
		if got := orderState(t, question.ID); got.Checkpoint.Open() || got.Checkpoint.Answer.ActorID != person.ID || got.Checkpoint.DecisionRequest != "Which clause sets the tier?" {
			t.Fatalf("answered risk order=%+v, want the question with the person's answer", got)
		}
		// A claimant that is not a task run loses its claim into the held
		// stop that the recovery clock owns.
		expiry := claimRisk(t, "again-", "worker", time.Minute).LeaseExpiresAt.Truncate(time.Microsecond).Add(time.Second)
		tickTask(t, x, asked.ID, expiry)
		due := orderState(t, question.ID).NextAutomaticRecoveryAt
		if !due.Equal(expiry.Add(time.Minute)) || nextKind(t, expiry) != nextaction.KindRetrying {
			t.Fatalf("the expired risk order has next recovery %s, want one minute after %s and a scheduled retry", due, expiry)
		}
		if discovered(t, asked.ID, due.Add(-time.Microsecond)) {
			t.Fatal("discovery selected the risk order before its recovery time")
		}
		if !discovered(t, asked.ID, due) {
			t.Fatal("discovery missed the due risk order whose question was answered")
		}
		if acted := tickTask(t, x, asked.ID, due); acted != 1 {
			t.Fatalf("the due tick acted %d times on the answered risk order, want 1", acted)
		}
		if acts := automaticOrderActs(t, x, question); len(acts) != 1 || acts[0].kind != "work_order.redispatched" || acts[0].number != 1 {
			t.Fatalf("automatic acts on the answered risk order=%+v, want one recovery", acts)
		}
		requireGate(t, asked.ID)
		gateAfter, err := st.GetTask(ctx, asked.ID)
		requireOK(t, err)
		if !reflect.DeepEqual(gateAfter, gateBefore) {
			t.Fatalf("the clock changed the gated task to %+v, want %+v", gateAfter, gateBefore)
		}
		// The rating read that requireGate finds empty does show a rating.
		rate(t, asked.ID, question.ID, "after-answer", riskpolicy.TierLow)
		if ratings, err := st.ListTaskRiskRatings(ctx, asked.ID); err != nil || len(ratings) != 1 {
			t.Fatalf("ratings after the rating=%+v err=%v, want 1", ratings, err)
		}

		recorded := planningTask(t, riskpolicy.ModeRecord)
		mustSubmit(t, recorded.ID)
		held := requireOrders(t, recorded.ID, 1)[0].Order
		releaseRisk(t, recorded.ID, held.ID)
		later := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
		if discovered(t, recorded.ID, later) {
			t.Fatal("discovery selected a released risk order of a gated record task")
		}
		if acted := tickTask(t, x, recorded.ID, later); acted != 0 {
			t.Fatalf("the clock acted %d times on a gated record task", acted)
		}
		if got := orderState(t, held.ID); !got.NextAutomaticRecoveryAt.IsZero() || !got.RetrySuppressed {
			t.Fatalf("record risk order next=%s suppressed=%v, want it left alone", got.NextAutomaticRecoveryAt, got.RetrySuppressed)
		}
	})

	t.Run("RatingCountsWhenApprovedInEitherOrder", func(t *testing.T) {
		// Approval before rating, under record.
		task := planningTask(t, riskpolicy.ModeRecord)
		mustSubmit(t, task.ID)
		order := requireOrders(t, task.ID, 1)[0]
		requireOK(t, st.ApproveSpecVersion(ctx, task.ID, 1))
		if got := tier(t, task.ID); got != "" {
			t.Fatalf("tier before the rating=%q", got)
		}
		rate(t, task.ID, order.Order.ID, "after-approval", riskpolicy.TierMedium)
		if got := tier(t, task.ID); got != riskpolicy.TierMedium {
			t.Fatalf("tier after a rating of an approved version=%q, want medium", got)
		}
		// A later version rated lower and approved never lowers it.
		setPlanState(t, task.ID, core.PlanNeeded)
		attach(t, task.ID, "lower-"+task.ID)
		second := requireOrders(t, task.ID, 1, 2)[1]
		t.Run("BatchMatchesPerTask", func(t *testing.T) {
			none := planningTask(t, "")
			one := planningTask(t, riskpolicy.ModeRecord)
			mustSubmit(t, one.ID)
			ids := []string{none.ID, one.ID, task.ID}
			batch, err := st.ListRiskOrdersForTasks(ctx, x.Workspace, ids)
			requireOK(t, err)
			for _, id := range ids {
				want, err := st.ListTaskRiskOrders(ctx, id)
				requireOK(t, err)
				if !reflect.DeepEqual(batch[id], want) {
					t.Fatalf("task %s: batch=%+v, per-task=%+v", id, batch[id], want)
				}
			}
		})
		rate(t, task.ID, second.Order.ID, "lower-version", riskpolicy.TierLow)
		requireOK(t, st.ApproveSpecVersion(ctx, task.ID, 2))
		if got := tier(t, task.ID); got != riskpolicy.TierMedium {
			t.Fatalf("tier after a lower later version=%q, want medium", got)
		}
		// An unapproved version's rating never sets the minimum.
		unapproved := planningTask(t, riskpolicy.ModeRecord)
		mustSubmit(t, unapproved.ID)
		rate(t, unapproved.ID, requireOrders(t, unapproved.ID, 1)[0].Order.ID, "unapproved", riskpolicy.TierHigh)
		if got := tier(t, unapproved.ID); got != "" {
			t.Fatalf("an unapproved version set the tier %s", got)
		}
	})

	t.Run("AutoApproveSpecVersionIfUnapproved", func(t *testing.T) {
		task := newTask(riskpolicy.ModeEnforce, core.TaskRunning, core.StageSpec)
		task.SetupContract.Risk.Tiers.Low.AutoApprovePlan = true
		requireOK(t, st.CreateTask(ctx, task))
		mustSubmit(t, task.ID)
		order := requireOrders(t, task.ID, 1)[0]
		rate(t, task.ID, order.Order.ID, "auto-approve", riskpolicy.TierLow)

		committed, err := st.AutoApproveSpecVersionIfUnapproved(ctx, task.ID, 1, map[string]any{
			"plan_version": 1,
			"tier":         "low",
			"policy":       "auto_approve_plan",
		})
		requireOK(t, err)
		if !committed {
			t.Fatal("expected AutoApproveSpecVersionIfUnapproved to commit on unapproved plan_approval task")
		}
		committedAgain, err := st.AutoApproveSpecVersionIfUnapproved(ctx, task.ID, 1, map[string]any{
			"plan_version": 1,
			"tier":         "low",
			"policy":       "auto_approve_plan",
		})
		requireOK(t, err)
		if committedAgain {
			t.Fatal("expected repeated AutoApproveSpecVersionIfUnapproved to return committed=false")
		}
	})

	t.Run("ConditionalPlanApprovalCompletion", func(t *testing.T) {
		task := newTask(riskpolicy.ModeEnforce, core.TaskRunning, core.StageSpec)
		task.SetupContract.Risk.Tiers.Low.AutoApprovePlan = true
		requireOK(t, st.CreateTask(ctx, task))
		mustSubmit(t, task.ID)
		order := requireOrders(t, task.ID, 1)[0]
		rate(t, task.ID, order.Order.ID, "auto-approve-v1", riskpolicy.TierLow)

		// Before approval, MaterializeApprovedSpecVersionAtGate is a no-op.
		children, materialized, err := st.MaterializeApprovedSpecVersionAtGate(ctx, task.ID, 1)
		requireOK(t, err)
		if materialized || len(children) != 0 {
			t.Fatalf("expected no-op before approval, materialized=%v children=%d", materialized, len(children))
		}

		committed, err := st.AutoApproveSpecVersionIfUnapproved(ctx, task.ID, 1, map[string]any{
			"plan_version": 1,
			"tier":         "low",
			"policy":       "auto_approve_plan",
		})
		requireOK(t, err)
		if !committed {
			t.Fatal("expected v1 auto-approval to commit")
		}

		// Redirect and attach replacement plan v2 before completion runs.
		_, err = taskops.New(st).Perform(ctx, task.ID, taskops.Command{
			Kind:          core.TaskInterventionRedirect,
			NextStage:     core.StageSpec,
			ProjectStages: true,
			PlanState:     &taskops.PlanStateMove{To: core.PlanNeeded, Cause: core.PlanCausePlanRedirected},
		})
		requireOK(t, err)
		_, err = taskops.ExecuteSetupChange(ctx, st, task.ID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{Pause: true,
				TaskID:    task.ID,
				RequestID: core.NewTaskID(),
				Reason:    "replacement plan",
				Plan:      "# Replacement plan v2\n\n- AC-2: replacement.",
			})
		})
		requireOK(t, err)

		// Both conditional materialization and conditional transition for v1 must no-op.
		children, materialized, err = st.MaterializeApprovedSpecVersionAtGate(ctx, task.ID, 1)
		requireOK(t, err)
		if materialized || len(children) != 0 {
			t.Fatalf("expected no-op after replacement, materialized=%v children=%d", materialized, len(children))
		}
		outcome, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{
			Kind:                core.TaskInterventionApproveSpec,
			NextStage:           core.StageImplement,
			ProjectStages:       true,
			PlanState:           &taskops.PlanStateMove{To: core.PlanCompleted, Cause: core.PlanCausePlanApproved},
			ApprovedPlanVersion: 1,
		})
		requireOK(t, err)
		if !outcome.NoOp {
			t.Fatalf("expected conditional transition for superseded v1 to be a no-op, got=%+v", outcome)
		}
		after, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if after.State != core.TaskAwaiting || after.GateKind != core.GateKindPlanApproval || after.PlanState != core.PlanAwaitingApproval {
			t.Fatalf("expected task to remain awaiting v2 approval, got=%+v", after)
		}
	})

	if !st.IsDurable() {
		return
	}

	t.Run("ReconcileQueuedTasksPicksUpPlanApprovalWithCompletedLowRating", func(t *testing.T) {
		dispatchJob := func(t *testing.T, taskID string) (logqueue.Job, eventlog.StreamID) {
			t.Helper()
			stream := logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), taskID)
			job, err := logqueue.Load(ctx, st.Log(), x.Workspace, stream)
			requireOK(t, err)
			return job, stream
		}
		finishDispatch := func(t *testing.T, taskID string) {
			t.Helper()
			job, stream := dispatchJob(t, taskID)
			if !job.Active() {
				return
			}
			_, err := st.Log().Append(ctx, x.Workspace, stream, job.Head, []eventlog.NewEvent{{Kind: logqueue.KindCompleted, Payload: []byte(`{}`), At: time.Now().UTC()}})
			requireOK(t, err)
		}

		eligible := newTask(riskpolicy.ModeEnforce, core.TaskRunning, core.StageSpec)
		eligible.SetupContract.Risk.Tiers.Low.AutoApprovePlan = true
		requireOK(t, st.CreateTask(ctx, eligible))
		mustSubmit(t, eligible.ID)
		eligibleOrder := requireOrders(t, eligible.ID, 1)[0]
		rate(t, eligible.ID, eligibleOrder.Order.ID, "reconcile-low", riskpolicy.TierLow)
		finishDispatch(t, eligible.ID)
		if job, _ := dispatchJob(t, eligible.ID); job.Active() {
			t.Fatalf("expected no active dispatch job before reconcile, got %+v", job)
		}

		held := newTask(riskpolicy.ModeEnforce, core.TaskRunning, core.StageSpec)
		held.SetupContract.Risk.Tiers.Low.AutoApprovePlan = false
		requireOK(t, st.CreateTask(ctx, held))
		mustSubmit(t, held.ID)
		heldOrder := requireOrders(t, held.ID, 1)[0]
		rate(t, held.ID, heldOrder.Order.ID, "reconcile-held", riskpolicy.TierLow)
		finishDispatch(t, held.ID)

		reconcileCtx, repairs := countReconciled(ctx, st)
		_, err := st.ReconcileQueuedTasks(reconcileCtx)
		requireOK(t, err)

		gotEligible, err := repairs(eligible.ID)
		requireOK(t, err)
		if gotEligible != 1 {
			t.Fatalf("eligible task %s repairs=%d, want 1", eligible.ID, gotEligible)
		}
		if job, _ := dispatchJob(t, eligible.ID); !job.Active() {
			t.Fatalf("expected active dispatch job after reconcile for %s, got %+v", eligible.ID, job)
		}
		gotHeld, err := repairs(held.ID)
		requireOK(t, err)
		if gotHeld != 0 {
			t.Fatalf("held task %s repairs=%d, want 0", held.ID, gotHeld)
		}
		if job, _ := dispatchJob(t, held.ID); job.Active() {
			t.Fatalf("expected no active dispatch job for held task %s, got %+v", held.ID, job)
		}

		// Reconciling again must not report a second repair.
		_, err = st.ReconcileQueuedTasks(reconcileCtx)
		requireOK(t, err)
		if gotAfter, err := repairs(eligible.ID); err != nil || gotAfter != 1 {
			t.Fatalf("eligible task %s repairs after second reconcile=%d err=%v, want 1", eligible.ID, gotAfter, err)
		}
	})
}
