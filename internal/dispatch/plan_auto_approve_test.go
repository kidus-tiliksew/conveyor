package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func optInLowAutoApprovePolicy() *riskpolicy.Policy {
	return &riskpolicy.Policy{
		Mode: riskpolicy.ModeEnforce,
		Tiers: riskpolicy.Table{
			Low:    riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 0, AutoApprovePlan: true},
			Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1, AutoApprovePlan: false},
			High:   riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 2, AutoApprovePlan: false},
		},
	}
}

func setupPlanApprovalTask(t *testing.T, st store.Store, ctx context.Context, policy *riskpolicy.Policy, planContent string) (core.Task, core.SpecVersion, core.RiskOrder) {
	t.Helper()
	task := core.Task{
		ID:         core.NewTaskID(),
		Workspace:  "demo",
		Repo:       "app",
		BaseBranch: "main",
		Branch:     "conveyor/task-" + core.NewTaskID(),
		Title:      "Auto-approve plan task",
		State:      core.TaskQueued,
		PlanState:  core.PlanNeeded,
		NextStage:  core.StageSpec,
		SetupContract: config.PolicyContract{
			Risk: policy,
		},
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	_, err := taskops.ExecuteSetupChange(ctx, st, task.ID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
		return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{Pause: true,
			TaskID:    task.ID,
			RequestID: core.NewTaskID(),
			Reason:    "attach plan",
			Plan:      planContent,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	orders, err := st.ListTaskRiskOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 1 {
		t.Fatalf("expected 1 plan risk order, got %d", len(orders))
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	spec, found, err := st.GetLatestSpecVersion(ctx, task.ID)
	if err != nil || !found {
		t.Fatalf("latest spec version found=%v err=%v", found, err)
	}
	return updated, spec, orders[0]
}

func completePlanRiskOrder(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string, tier riskpolicy.Tier) {
	t.Helper()
	if _, err := storetest.ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{
		ClaimantID:       "run:plan-risk",
		SessionID:        "sess-" + orderID,
		ClientToken:      "tok-" + orderID,
		Agent:            "claude-code",
		Model:            "risk-model",
		Lease:            time.Hour,
		ExecutionTimeout: time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
		return st.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{
			WorkOrderID: orderID,
			Claim:       core.WorkOrderClaimIdentity{ClaimantID: "run:plan-risk", SessionID: "sess-" + orderID},
			Tier:        tier,
			Reason:      "Rated plan",
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func newAutoApproveTestDispatcher(st store.Store) *Dispatcher {
	cfg := &config.Config{
		Workspace: "demo",
		Repos:     []config.Repo{{Name: "app", Base: "main"}},
		Routing: config.Routing{
			Stages: map[string]config.StageRoute{
				string(core.StageImplement): {Execution: config.ExecutionMCP},
			},
		},
	}
	d := New(st, cfg, nil)
	d.DisableMemoryQueueForTest()
	return d
}

func TestAutoApprovePlan_LowAdvancesAndDispatchesImplement(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
	st := store.NewMemory()
	task, spec, riskOrder := setupPlanApprovalTask(t, st, ctx, optInLowAutoApprovePolicy(), "# Plan\n\n## Acceptance Criteria\n\n- AC-1: ship it.")
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval || task.NextStage != "" {
		t.Fatalf("unexpected initial gate state: %+v", task)
	}

	completePlanRiskOrder(t, st, ctx, task.ID, riskOrder.Order.ID, riskpolicy.TierLow)

	// Confirm the rating is PlanPending before approval so we verify eligibility
	// does not rely on core.RiskTierOf (which skips PlanPending).
	ratings, err := st.ListTaskRiskRatings(ctx, task.ID)
	if err != nil || len(ratings) != 1 || !ratings[0].PlanPending {
		t.Fatalf("expected 1 PlanPending rating, got=%+v err=%v", ratings, err)
	}

	d := newAutoApproveTestDispatcher(st)
	if err := d.dispatchSnapshot(ctx, task, false); err != nil {
		t.Fatal(err)
	}

	after, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != core.TaskQueued || after.NextStage != core.StageImplement || after.PlanState != core.PlanCompleted {
		t.Fatalf("expected queued implement after auto-approve, got=%+v", after)
	}
	approvedSpec, found, err := st.GetLatestSpecVersion(ctx, task.ID)
	if err != nil || !found || !approvedSpec.Approved || approvedSpec.Version != spec.Version {
		t.Fatalf("expected spec approved, got=%+v found=%v err=%v", approvedSpec, found, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var implementCount int
	for _, wo := range orders {
		if wo.Stage == core.StageImplement {
			implementCount++
		}
	}
	if implementCount != 1 {
		t.Fatalf("expected 1 implement work order, got %d (%+v)", implementCount, orders)
	}

	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var autoApprovedPayload map[string]any
	for _, ev := range events {
		if ev.Kind == "plan.auto_approved" {
			_ = json.Unmarshal(ev.Payload, &autoApprovedPayload)
		}
	}
	if autoApprovedPayload == nil || autoApprovedPayload["policy"] != "auto_approve_plan" || autoApprovedPayload["tier"] != "low" {
		t.Fatalf("missing or unexpected plan.auto_approved payload: %+v", autoApprovedPayload)
	}
}

func TestAutoApprovePlan_HoldCases(t *testing.T) {
	defaultFalsePolicy := &riskpolicy.Policy{
		Mode: riskpolicy.ModeEnforce,
		Tiers: riskpolicy.Table{
			Low:    riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 0, AutoApprovePlan: false},
			Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1, AutoApprovePlan: false},
			High:   riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 2, AutoApprovePlan: false},
		},
	}

	cases := []struct {
		name   string
		policy *riskpolicy.Policy
		setup  func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string)
	}{
		{
			name:   "medium tier holds under opt-in low config",
			policy: optInLowAutoApprovePolicy(),
			setup: func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {
				completePlanRiskOrder(t, st, ctx, taskID, orderID, riskpolicy.TierMedium)
			},
		},
		{
			name:   "high tier holds under opt-in low config",
			policy: optInLowAutoApprovePolicy(),
			setup: func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {
				completePlanRiskOrder(t, st, ctx, taskID, orderID, riskpolicy.TierHigh)
			},
		},
		{
			name:   "default auto_approve_plan false holds even for low",
			policy: defaultFalsePolicy,
			setup: func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {
				completePlanRiskOrder(t, st, ctx, taskID, orderID, riskpolicy.TierLow)
			},
		},
		{
			name:   "unrated open risk order holds",
			policy: optInLowAutoApprovePolicy(),
			setup:  func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {},
		},
		{
			name:   "cancelled risk order holds",
			policy: optInLowAutoApprovePolicy(),
			setup: func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {
				if _, err := taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
					order, _, err := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: orderID, Reason: "cancelled"})
					return order, err
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
			st := store.NewMemory()
			task, _, riskOrder := setupPlanApprovalTask(t, st, ctx, tc.policy, "# Plan\n\n- AC-1: hold.")
			tc.setup(t, st, ctx, task.ID, riskOrder.Order.ID)

			d := newAutoApproveTestDispatcher(st)
			if err := d.dispatchSnapshot(ctx, task, false); err != nil {
				t.Fatal(err)
			}

			after, err := st.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.State != core.TaskAwaiting || after.GateKind != core.GateKindPlanApproval {
				t.Fatalf("expected task to remain at plan_approval, got=%+v", after)
			}
			orders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, wo := range orders {
				if wo.Stage == core.StageImplement {
					t.Fatalf("unexpected implement order minted on hold: %+v", wo)
				}
			}
		})
	}
}

func TestAutoApprovePlan_ConcurrentOperatorApprovalAndRedirect(t *testing.T) {
	t.Run("operator already approved spec before dispatch transitions without plan.auto_approved", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
		st := store.NewMemory()
		task, spec, riskOrder := setupPlanApprovalTask(t, st, ctx, optInLowAutoApprovePolicy(), "# Plan\n\n- AC-1: operator wins.")
		completePlanRiskOrder(t, st, ctx, task.ID, riskOrder.Order.ID, riskpolicy.TierLow)

		if err := st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
			t.Fatal(err)
		}

		d := newAutoApproveTestDispatcher(st)
		if err := d.dispatchSnapshot(ctx, task, false); err != nil {
			t.Fatal(err)
		}

		after, err := st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.State != core.TaskQueued || after.NextStage != core.StageImplement {
			t.Fatalf("expected task to advance to implement, got=%+v", after)
		}
		events, err := st.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Kind == "plan.auto_approved" {
				t.Fatalf("unexpected plan.auto_approved when operator won: %+v", ev)
			}
		}
	})

	t.Run("operator redirected task before dispatch runs", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
		st := store.NewMemory()
		task, _, riskOrder := setupPlanApprovalTask(t, st, ctx, optInLowAutoApprovePolicy(), "# Plan\n\n- AC-1: redirected.")
		completePlanRiskOrder(t, st, ctx, task.ID, riskOrder.Order.ID, riskpolicy.TierLow)

		d := newAutoApproveTestDispatcher(st)
		if err := d.transitionPlan(ctx, task.ID, core.TaskInterventionRedirect, core.StageSpec, "", &taskops.PlanStateMove{To: core.PlanNeeded, Cause: core.PlanCausePlanRedirected}); err != nil {
			t.Fatal(err)
		}

		// Stale snapshot still says TaskAwaiting/GateKindPlanApproval; AutoApproveSpecVersionIfUnapproved must return committed=false and no error.
		if err := d.dispatchSnapshot(ctx, task, false); err != nil {
			t.Fatal(err)
		}
		after, err := st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.State != core.TaskQueued || after.NextStage != core.StageSpec {
			t.Fatalf("expected redirected task to remain at spec, got=%+v", after)
		}
	})
}

type failOnceApplyStore struct {
	store.Store
	failTransition atomic.Bool
}

func (s *failOnceApplyStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, cmd taskops.Command) (core.Task, error) {
	if cmd.Kind == core.TaskInterventionApproveSpec && s.failTransition.CompareAndSwap(true, false) {
		return core.Task{}, errors.New("injected transition failure")
	}
	return s.Store.ApplyTaskCommand(ctx, lease, id, cmd)
}

func TestAutoApprovePlan_LegacyDecompositionAndPartialFailureRecovery(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
	base := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo",
		Repos:     []config.Repo{{Name: "app", Base: "main"}},
	})
	st := &failOnceApplyStore{Store: base}
	st.failTransition.Store(true)

	task := core.Task{
		ID:         core.NewTaskID(),
		Workspace:  "demo",
		Repo:       "app",
		BaseBranch: "main",
		Branch:     "conveyor/task-" + core.NewTaskID(),
		Title:      "Legacy decomposed plan",
		State:      core.TaskQueued,
		PlanState:  core.PlanNeeded,
		NextStage:  core.StageSpec,
		SetupContract: config.PolicyContract{
			Risk: optInLowAutoApprovePolicy(),
		},
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID:     task.ID,
		Content:    "# Blueprint\n\n## Acceptance Criteria\n\n- AC-1: child 1.\n- AC-2: child 2.",
		LegacyGate: true,
		Decomposition: json.RawMessage(`[
			{"id":"SUB-1","repo":"app","summary":"First child"},
			{"id":"SUB-2","repo":"app","summary":"Second child"}
		]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	d := newAutoApproveTestDispatcher(st)
	if err := d.transitionPlan(ctx, task.ID, core.TaskGateSpec, "", core.StageImplement, &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}); err != nil {
		t.Fatal(err)
	}
	// Create and complete the plan risk order for this legacy spec version.
	riskOrder, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		order, _, err := st.CreateRiskOrderCommand(ctx, lease, store.RiskOrderCreateRequest{TaskID: task.ID, Subject: core.RiskOrderSubject{PlanVersion: spec.Version}})
		return order, err
	})
	if err != nil {
		t.Fatal(err)
	}
	completePlanRiskOrder(t, st, ctx, task.ID, riskOrder.ID, riskpolicy.TierLow)

	awaiting, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}

	// First attempt: AutoApproveSpecVersionIfUnapproved commits and ApproveSpecVersionAndMaterialize
	// materializes children, then ApplyTaskCommand fails once.
	if err := d.dispatchSnapshot(ctx, awaiting, false); err == nil {
		t.Fatal("expected injected transition failure on first attempt")
	}

	// Second attempt (retry): must recover cleanly, NOT re-emit plan.auto_approved,
	// transition parent, enqueue children, and NOT dispatch an implement order for parent.
	awaitingRetry, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.dispatchSnapshot(ctx, awaitingRetry, false); err != nil {
		t.Fatalf("retry failed: %v", err)
	}

	parentAfter, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parentAfter.State != core.TaskQueued || parentAfter.NextStage != core.StageImplement || len(parentAfter.Children) != 2 {
		t.Fatalf("expected parent queued with 2 children, got=%+v", parentAfter)
	}
	parentOrders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, wo := range parentOrders {
		if wo.Stage == core.StageImplement {
			t.Fatalf("parent blueprint anchor must not receive implement order: %+v", wo)
		}
	}

	// Verify plan.auto_approved and spec.version_approved were each emitted exactly once.
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var autoCount, specApprovedCount int
	for _, ev := range events {
		if ev.Kind == "plan.auto_approved" {
			autoCount++
		}
		if ev.Kind == "spec.version_approved" {
			specApprovedCount++
		}
	}
	if autoCount != 1 || specApprovedCount != 1 {
		t.Fatalf("expected 1 plan.auto_approved and 1 spec.version_approved, got auto=%d spec=%d", autoCount, specApprovedCount)
	}
}

func TestAutoApprovePlan_EffectiveTierMaxWithRiskTierOf(t *testing.T) {
	t.Run("holds when prior path rating raises effective tier above auto-approve policy", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
		st := store.NewMemory()
		task, _, riskOrder := setupPlanApprovalTask(t, st, ctx, optInLowAutoApprovePolicy(), "# Plan\n\n- AC-1: path-raised tier.")
		if _, _, err := st.RecordRiskRating(ctx, core.RiskRating{
			TaskID: task.ID, HeadSHA: "h1", Key: core.PathRiskKey("h1"), Source: core.RiskSourcePathRule, Tier: riskpolicy.TierMedium, Reason: "medium path",
		}); err != nil {
			t.Fatal(err)
		}
		completePlanRiskOrder(t, st, ctx, task.ID, riskOrder.Order.ID, riskpolicy.TierLow)

		d := newAutoApproveTestDispatcher(st)
		if err := d.dispatchSnapshot(ctx, task, false); err != nil {
			t.Fatal(err)
		}
		after, err := st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.State != core.TaskAwaiting || after.GateKind != core.GateKindPlanApproval {
			t.Fatalf("expected task to remain at plan_approval, got=%+v", after)
		}
	})

	t.Run("records effective max tier in plan.auto_approved payload", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
		st := store.NewMemory()
		policy := &riskpolicy.Policy{
			Mode: riskpolicy.ModeEnforce,
			Tiers: riskpolicy.Table{
				Low:    riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 0, AutoApprovePlan: true},
				Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1, AutoApprovePlan: true},
				High:   riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 2, AutoApprovePlan: false},
			},
		}
		task, _, riskOrder := setupPlanApprovalTask(t, st, ctx, policy, "# Plan\n\n- AC-1: medium effective tier.")
		if _, _, err := st.RecordRiskRating(ctx, core.RiskRating{
			TaskID: task.ID, HeadSHA: "h1", Key: core.PathRiskKey("h1"), Source: core.RiskSourcePathRule, Tier: riskpolicy.TierMedium, Reason: "medium path",
		}); err != nil {
			t.Fatal(err)
		}
		completePlanRiskOrder(t, st, ctx, task.ID, riskOrder.Order.ID, riskpolicy.TierLow)

		d := newAutoApproveTestDispatcher(st)
		if err := d.dispatchSnapshot(ctx, task, false); err != nil {
			t.Fatal(err)
		}
		events, err := st.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		for _, ev := range events {
			if ev.Kind == "plan.auto_approved" {
				_ = json.Unmarshal(ev.Payload, &payload)
			}
		}
		if payload == nil || payload["tier"] != "medium" {
			t.Fatalf("expected plan.auto_approved tier=medium, got=%+v", payload)
		}
	})
}

type approvalRaceStore struct {
	store.Store
	afterApproval     func() error
	beforeMaterialize func() error
}

func (s *approvalRaceStore) AutoApproveSpecVersionIfUnapproved(ctx context.Context, taskID string, version int, payload map[string]any) (bool, error) {
	committed, err := s.Store.AutoApproveSpecVersionIfUnapproved(ctx, taskID, version, payload)
	if err == nil && committed && s.afterApproval != nil {
		err = s.afterApproval()
	}
	return committed, err
}

func (s *approvalRaceStore) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	if s.beforeMaterialize != nil {
		if err := s.beforeMaterialize(); err != nil {
			return nil, false, err
		}
	}
	return s.Store.MaterializeApprovedSpecVersionAtGate(ctx, taskID, version)
}

func redirectAndAttachReplacementPlan(ctx context.Context, st store.Store, taskID string) error {
	if _, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{
		Kind:          core.TaskInterventionRedirect,
		NextStage:     core.StageSpec,
		ProjectStages: true,
		PlanState:     &taskops.PlanStateMove{To: core.PlanNeeded, Cause: core.PlanCausePlanRedirected},
	}); err != nil {
		return err
	}
	_, err := taskops.ExecuteSetupChange(ctx, st, taskID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
		return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{Pause: true,
			TaskID:    taskID,
			RequestID: core.NewTaskID(),
			Reason:    "replacement plan",
			Plan:      "# Replacement plan\n\n- AC-2: requires a separate approval.",
		})
	})
	return err
}

func TestAutoApprovePlan_RedirectAndReplacementInterleaving(t *testing.T) {
	t.Run("fresh approval does not advance replacement plan", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("review")), "demo")
		base := store.NewMemory()
		task, _, riskOrder := setupPlanApprovalTask(t, base, ctx, optInLowAutoApprovePolicy(), "# First plan\n\n- AC-1: first.")
		completePlanRiskOrder(t, base, ctx, task.ID, riskOrder.Order.ID, riskpolicy.TierLow)

		wrapped := &approvalRaceStore{
			Store: base,
			afterApproval: func() error {
				return redirectAndAttachReplacementPlan(ctx, base, task.ID)
			},
		}
		d := newAutoApproveTestDispatcher(wrapped)
		if err := d.DispatchNow(ctx, task.ID); err != nil {
			t.Fatalf("DispatchNow: %v", err)
		}

		after, err := base.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		latest, _, err := base.GetLatestSpecVersion(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		orders, err := base.ListTaskWorkOrders(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		implement := 0
		for _, order := range orders {
			if order.Stage == core.StageImplement {
				implement++
			}
		}
		if latest.Version != 2 {
			t.Fatalf("replacement setup failed: %+v", latest)
		}
		if after.State != core.TaskAwaiting || after.GateKind != core.GateKindPlanApproval || after.PlanState != core.PlanAwaitingApproval || latest.Approved || implement != 0 {
			t.Fatalf("automatic approval of plan 1 advanced replacement plan 2 without its approval or risk rating: state=%s gate=%s plan=%s latest=%+v implement=%d",
				after.State, after.GateKind, after.PlanState, latest, implement)
		}
	})

	t.Run("already-approved recovery with legacy gate does not materialize or advance replacement plan", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("review")), "demo")
		base := store.NewMemoryWithConfig(&config.Config{
			Workspace: "demo",
			Repos:     []config.Repo{{Name: "app", Base: "main"}},
		})
		task := core.Task{
			ID:            core.NewTaskID(),
			Workspace:     "demo",
			Repo:          "app",
			BaseBranch:    "main",
			Branch:        "conveyor/task-" + core.NewTaskID(),
			Title:         "Legacy decomposed plan",
			State:         core.TaskQueued,
			PlanState:     core.PlanNeeded,
			NextStage:     core.StageSpec,
			SetupContract: config.PolicyContract{Risk: optInLowAutoApprovePolicy()},
			CreatedAt:     time.Now().UTC(),
		}
		if err := base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		spec, err := base.CreateSpecVersion(ctx, core.SpecVersion{
			TaskID:        task.ID,
			Content:       "# Blueprint\n\n- AC-1: child 1.",
			LegacyGate:    true,
			Decomposition: json.RawMessage(`[{"id":"SUB-1","repo":"app","summary":"First child"}]`),
		})
		if err != nil {
			t.Fatal(err)
		}
		dSetup := newAutoApproveTestDispatcher(base)
		if err := dSetup.transitionPlan(ctx, task.ID, core.TaskGateSpec, "", core.StageImplement, &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}); err != nil {
			t.Fatal(err)
		}
		riskOrder, err := taskops.ExecuteWorkOrder(ctx, base, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			order, _, err := base.CreateRiskOrderCommand(ctx, lease, store.RiskOrderCreateRequest{TaskID: task.ID, Subject: core.RiskOrderSubject{PlanVersion: spec.Version}})
			return order, err
		})
		if err != nil {
			t.Fatal(err)
		}
		completePlanRiskOrder(t, base, ctx, task.ID, riskOrder.ID, riskpolicy.TierLow)
		committed, err := base.AutoApproveSpecVersionIfUnapproved(ctx, task.ID, spec.Version, map[string]any{"plan_version": spec.Version, "tier": "low", "policy": "auto_approve_plan"})
		if err != nil || !committed {
			t.Fatalf("AutoApproveSpecVersionIfUnapproved: committed=%v err=%v", committed, err)
		}

		wrapped := &approvalRaceStore{
			Store: base,
			beforeMaterialize: func() error {
				return redirectAndAttachReplacementPlan(ctx, base, task.ID)
			},
		}
		d := newAutoApproveTestDispatcher(wrapped)
		awaiting, err := base.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.dispatchSnapshot(ctx, awaiting, false); err != nil {
			t.Fatalf("dispatchSnapshot: %v", err)
		}
		after, err := base.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		latest, _, err := base.GetLatestSpecVersion(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if latest.Version != 2 || latest.Approved {
			t.Fatalf("expected unapproved replacement plan v2, got=%+v", latest)
		}
		if after.State != core.TaskAwaiting || after.GateKind != core.GateKindPlanApproval || after.PlanState != core.PlanAwaitingApproval || len(after.Children) != 0 {
			t.Fatalf("recovery of plan 1 materialized or advanced replacement plan 2: %+v", after)
		}
	})
}
