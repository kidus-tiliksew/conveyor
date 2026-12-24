package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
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

// planApprover is the person who approves plans in this file.
var planApprover = store.Actor{ID: store.UserActorID("usr-plan-approver"), Role: core.ActorUser}

// planGateContexts returns the dispatcher's system context and a person's.
func planGateContexts(t *testing.T) (system, person context.Context) {
	t.Helper()
	system = store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("dispatcher")), "demo")
	return system, store.WithActor(system, planApprover)
}

func planGatePolicy(mode riskpolicy.Mode) config.PolicyContract {
	return config.PolicyContract{Risk: &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}}
}

// setupPlanApprovalTask files a task and attaches a plan, so the task waits at
// the plan gate. The risk order is empty when the policy rates nothing.
func setupPlanApprovalTask(t *testing.T, st store.Store, ctx context.Context, contract config.PolicyContract, planContent string) (core.Task, core.SpecVersion, core.RiskOrder) {
	t.Helper()
	task := core.Task{
		ID:            core.NewTaskID(),
		Workspace:     "demo",
		Repo:          "app",
		BaseBranch:    "main",
		Branch:        "conveyor/task-" + core.NewTaskID(),
		Title:         "Plan approval task",
		State:         core.TaskQueued,
		PlanState:     core.PlanNeeded,
		NextStage:     core.StageSpec,
		SetupContract: contract,
		CreatedAt:     time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := attachPlanVersion(ctx, st, task.ID, planContent); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != core.TaskAwaiting || updated.GateKind != core.GateKindPlanApproval || updated.PlanState != core.PlanAwaitingApproval {
		t.Fatalf("task is not at the plan gate: %+v", updated)
	}
	spec, found, err := st.GetLatestSpecVersion(ctx, task.ID)
	if err != nil || !found || spec.Approved {
		t.Fatalf("latest plan=%+v found=%v err=%v", spec, found, err)
	}
	if !contract.Risk.Enabled() {
		return updated, spec, core.RiskOrder{}
	}
	return updated, spec, planRiskOrder(t, st, ctx, task.ID, spec.Version)
}

func attachPlanVersion(ctx context.Context, st store.Store, taskID, plan string) error {
	_, err := taskops.ExecuteSetupChange(ctx, st, taskID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
		return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{TaskID: taskID, RequestID: core.NewTaskID(), Reason: "attach plan", Plan: plan})
	})
	return err
}

func planRiskOrder(t *testing.T, st store.Store, ctx context.Context, taskID string, version int) core.RiskOrder {
	t.Helper()
	orders, err := st.ListTaskRiskOrders(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range orders {
		if order.Subject.PlanVersion == version {
			return order
		}
	}
	t.Fatalf("no risk order for plan version %d in %+v", version, orders)
	return core.RiskOrder{}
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

func newPersonGateTestDispatcher(st store.Store) *Dispatcher {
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

// planGateHookStore runs a hook at one contested call, and counts the calls
// that move a task out of the plan gate.
type planGateHookStore struct {
	store.Store
	beforeMaterialize func() error
	beforeTransition  func(context.Context) error
	evidenceErr       error
	materializes      atomic.Int32
	transitions       atomic.Int32
}

func (s *planGateHookStore) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	s.materializes.Add(1)
	if s.beforeMaterialize != nil {
		if err := s.beforeMaterialize(); err != nil {
			return nil, false, err
		}
	}
	return s.Store.MaterializeApprovedSpecVersionAtGate(ctx, taskID, version)
}

func (s *planGateHookStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, cmd taskops.Command) (core.Task, error) {
	if cmd.Kind == core.TaskInterventionApproveSpec {
		s.transitions.Add(1)
		if s.beforeTransition != nil {
			if err := s.beforeTransition(ctx); err != nil {
				return core.Task{}, err
			}
		}
	}
	return s.Store.ApplyTaskCommand(ctx, lease, id, cmd)
}

func (s *planGateHookStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	if s.evidenceErr != nil {
		return nil, s.evidenceErr
	}
	return s.Store.ListCompactEvents(ctx, taskID)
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
	return attachPlanVersion(ctx, st, taskID, "# Replacement plan\n\n- AC-2: requires a separate approval.")
}

// planGateRecord is every record an act at the plan gate can change.
type planGateRecord struct {
	Task   core.Task
	Spec   core.SpecVersion
	Orders []core.WorkOrder
	Events []core.Event
}

func readPlanGate(t *testing.T, st store.Store, ctx context.Context, taskID string) planGateRecord {
	t.Helper()
	task, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	spec, found, err := st.GetLatestSpecVersion(ctx, taskID)
	if err != nil || !found {
		t.Fatalf("latest plan found=%v err=%v", found, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return planGateRecord{Task: task, Spec: spec, Orders: orders, Events: events}
}

func (r planGateRecord) implementOrders() (count int) {
	for _, order := range r.Orders {
		if order.Stage == core.StageImplement {
			count++
		}
	}
	return count
}

// approvals counts the approval events of one version, by a person and by
// anyone else.
func (r planGateRecord) approvals(version int) (people, others int) {
	for _, event := range r.Events {
		if event.Kind != store.PlanApprovedEventKind || !store.PlanApprovedPayloadNames(event.Payload, version) {
			continue
		}
		if event.ActorRole == core.ActorUser && event.ActorID == planApprover.ID {
			people++
		} else {
			others++
		}
	}
	return people, others
}

func (r planGateRecord) count(kind string) (count int) {
	for _, event := range r.Events {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

func requireUnchanged(t *testing.T, before, after planGateRecord) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a record changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// requireImplementing requires that the task left the plan gate for
// implementation, with its latest plan approved by a person exactly once.
func requireImplementing(t *testing.T, got planGateRecord, version int) {
	t.Helper()
	people, _ := got.approvals(version)
	if got.Task.State != core.TaskQueued || got.Task.NextStage != core.StageImplement || got.Task.PlanState != core.PlanCompleted ||
		!got.Spec.Approved || got.Spec.Version != version || people != 1 {
		t.Fatalf("task did not move to implementation on the person's approval of version %d: task=%+v plan=%+v people=%d", version, got.Task, got.Spec, people)
	}
}

func approvePlanAsPerson(d *Dispatcher, person context.Context, task core.Task) error {
	return d.HandleIntervention(person, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
}

// seedAutomaticApproval leaves the task as the retired automatic path did when
// it stopped between its approval and the move out of the gate.
func seedAutomaticApproval(t *testing.T, st store.Store, system context.Context, taskID string, version int) {
	t.Helper()
	if err := st.ApproveSpecVersion(system, taskID, version); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(system, core.Event{TaskID: taskID, Kind: "plan.auto_approved", Payload: core.JSONPayload(map[string]any{"plan_version": version, "tier": "low"})}); err != nil {
		t.Fatal(err)
	}
	seeded := readPlanGate(t, st, system, taskID)
	if _, others := seeded.approvals(version); others != 1 || seeded.count("plan.auto_approved") != 1 || !seeded.Spec.Approved || seeded.Task.GateKind != core.GateKindPlanApproval {
		t.Fatalf("automatic approval was not seeded: %+v", seeded)
	}
}

// A task frozen with the retired setting on every tier waits for a person
// after its plan is rated low, while a person's own interrupted approval under
// the same frozen policy still finishes.
func TestPlanApproval_FrozenOptInWaits(t *testing.T) {
	system, person := planGateContexts(t)
	const frozen = `{"max_bounces":3,"stage_timeouts":{"spec":"30m","implement":"4h","review":"1h","verify":"1h"},"review":{"seats":[{}]},
		"risk":{"mode":"enforce","tiers":{
			"low":{"agent_reviews":1,"human_approvals":0,"auto_approve_plan":true},
			"medium":{"agent_reviews":1,"human_approvals":1,"auto_approve_plan":true},
			"high":{"agent_reviews":2,"human_approvals":2,"auto_approve_plan":true}}}}`
	var contract config.PolicyContract
	if err := json.Unmarshal([]byte(frozen), &contract); err != nil {
		t.Fatal(err)
	}
	if !contract.Risk.Enforcing() || contract.Risk.Tiers != riskpolicy.DefaultTable() || contract.StageTimeouts.Implement != "4h" {
		t.Fatalf("frozen policy decoded as %+v", contract)
	}
	for _, personFirst := range []bool{false, true} {
		st := store.NewMemory()
		task, spec, risk := setupPlanApprovalTask(t, st, system, contract, "# Plan\n\n- AC-1: ship it.")
		completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
		if got := planRiskOrder(t, st, system, task.ID, spec.Version); got.Order.State != core.WorkOrderCompleted {
			t.Fatalf("plan risk order=%+v, want completed", got.Order)
		}
		ratings, err := st.ListTaskRiskRatings(system, task.ID)
		if err != nil || len(ratings) != 1 || ratings[0].Tier != riskpolicy.TierLow || ratings[0].PlanVersion != spec.Version {
			t.Fatalf("ratings=%+v err=%v, want one low rating of the plan", ratings, err)
		}
		d := newPersonGateTestDispatcher(st)
		if personFirst {
			if err := st.ApproveSpecVersion(person, task.ID, spec.Version); err != nil {
				t.Fatal(err)
			}
			if err := d.dispatchSnapshot(system, task, false); err != nil {
				t.Fatal(err)
			}
			requireImplementing(t, readPlanGate(t, st, system, task.ID), spec.Version)
			continue
		}
		before := readPlanGate(t, st, system, task.ID)
		if err := d.dispatchSnapshot(system, before.Task, false); err != nil {
			t.Fatal(err)
		}
		after := readPlanGate(t, st, system, task.ID)
		if after.Spec.Approved || after.count("plan.auto_approved") != 0 {
			t.Fatalf("a rating approved the plan: %+v", after)
		}
		requireUnchanged(t, before, after)
		if err := approvePlanAsPerson(d, person, after.Task); err != nil {
			t.Fatal(err)
		}
		requireImplementing(t, readPlanGate(t, st, system, task.ID), spec.Version)
	}
}

// Every outcome of the plan's risk order leaves the task at the gate. Only an
// open order refuses the person's approval.
func TestPlanApproval_RatingHolds(t *testing.T) {
	complete := func(tier riskpolicy.Tier) func(*testing.T, store.Store, context.Context, string, string) {
		return func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {
			completePlanRiskOrder(t, st, ctx, taskID, orderID, tier)
		}
	}
	for _, tc := range []struct {
		name  string
		end   func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string)
		state core.WorkOrderState
	}{
		{name: "low", end: complete(riskpolicy.TierLow), state: core.WorkOrderCompleted},
		{name: "medium", end: complete(riskpolicy.TierMedium), state: core.WorkOrderCompleted},
		{name: "high", end: complete(riskpolicy.TierHigh), state: core.WorkOrderCompleted},
		{name: "cancelled", state: core.WorkOrderCancelled, end: func(t *testing.T, st store.Store, ctx context.Context, taskID, orderID string) {
			if _, err := taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				order, _, err := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: orderID, Reason: "cancelled"})
				return order, err
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			system, person := planGateContexts(t)
			st := store.NewMemory()
			task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: hold.")
			d := newPersonGateTestDispatcher(st)

			open := readPlanGate(t, st, system, task.ID)
			if err := d.dispatchSnapshot(system, task, false); err != nil {
				t.Fatal(err)
			}
			if err := approvePlanAsPerson(d, person, task); !errors.Is(err, store.ErrPlanRiskRatingOpen) {
				t.Fatalf("approval with an open risk order err=%v, want the open-rating refusal", err)
			}
			requireUnchanged(t, open, readPlanGate(t, st, system, task.ID))

			tc.end(t, st, system, task.ID, risk.Order.ID)
			ended := readPlanGate(t, st, system, task.ID)
			if got := planRiskOrder(t, st, system, task.ID, spec.Version); got.Order.State != tc.state {
				t.Fatalf("risk order state=%s, want %s", got.Order.State, tc.state)
			}
			if err := d.dispatchSnapshot(system, ended.Task, false); err != nil {
				t.Fatal(err)
			}
			requireUnchanged(t, ended, readPlanGate(t, st, system, task.ID))
			if err := approvePlanAsPerson(d, person, ended.Task); err != nil {
				t.Fatal(err)
			}
			requireImplementing(t, readPlanGate(t, st, system, task.ID), spec.Version)
		})
	}
}

// Dispatch finishes an interrupted approval only under enforce, as before.
func TestPlanApproval_InterruptedApprovalModes(t *testing.T) {
	for mode, advances := range map[riskpolicy.Mode]bool{riskpolicy.ModeOff: false, riskpolicy.ModeRecord: false, riskpolicy.ModeEnforce: true} {
		t.Run(string(mode), func(t *testing.T) {
			system, person := planGateContexts(t)
			st := store.NewMemory()
			task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(mode), "# Plan\n\n- AC-1: modes.")
			if risk.Order.ID != "" {
				completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
			}
			if err := st.ApproveSpecVersion(person, task.ID, spec.Version); err != nil {
				t.Fatal(err)
			}
			before := readPlanGate(t, st, system, task.ID)
			if people, _ := before.approvals(spec.Version); people != 1 || !before.Spec.Approved || before.Task.GateKind != core.GateKindPlanApproval {
				t.Fatalf("interrupted approval was not seeded: %+v", before)
			}
			if err := newPersonGateTestDispatcher(st).dispatchSnapshot(system, before.Task, false); err != nil {
				t.Fatal(err)
			}
			after := readPlanGate(t, st, system, task.ID)
			if !advances {
				requireUnchanged(t, before, after)
				return
			}
			requireImplementing(t, after, spec.Version)
			if after.implementOrders() != 1 {
				t.Fatalf("implement orders=%d, want 1", after.implementOrders())
			}
		})
	}
}

// setupLegacyPlanApprovalTask files a task whose waiting plan creates one
// child task for each summary when it is approved.
func setupLegacyPlanApprovalTask(t *testing.T, st store.Store, ctx context.Context, summaries ...string) (core.Task, core.SpecVersion) {
	t.Helper()
	task := core.Task{
		ID: core.NewTaskID(), Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + core.NewTaskID(),
		Title: "Legacy decomposed plan", State: core.TaskQueued, PlanState: core.PlanNeeded, NextStage: core.StageSpec,
		SetupContract: planGatePolicy(riskpolicy.ModeEnforce), CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	items := make([]core.BlueprintDecompositionItem, 0, len(summaries))
	for i, summary := range summaries {
		items = append(items, core.BlueprintDecompositionItem{ID: "SUB-" + string(rune('1'+i)), Repo: "app", Summary: summary})
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "# Blueprint\n\n- AC-1: children.", LegacyGate: true, Decomposition: core.JSONPayload(items)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
		PlanState: &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}}); err != nil {
		t.Fatal(err)
	}
	completePlanRiskOrder(t, st, ctx, task.ID, planRiskOrder(t, st, ctx, task.ID, spec.Version).Order.ID, riskpolicy.TierLow)
	awaiting, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return awaiting, spec
}

func newLegacyPlanStore() store.Store {
	return store.NewMemoryWithConfig(&config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}})
}

func TestPlanApproval_LegacyDecompositionAndPartialFailureRecovery(t *testing.T) {
	system, person := planGateContexts(t)
	st := &failOnceApplyStore{Store: newLegacyPlanStore()}
	task, spec := setupLegacyPlanApprovalTask(t, st, system, "First child", "Second child")
	st.failTransition.Store(true)
	d := newPersonGateTestDispatcher(st)

	// The person's approval commits and creates the children, and then the
	// move out of the gate fails once.
	committed := false
	err := d.handleIntervention(person, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"}, &committed)
	if err == nil || !strings.Contains(err.Error(), "injected transition failure") || !committed {
		t.Fatalf("first approval err=%v committed=%t, want the injected failure after the commit", err, committed)
	}
	waiting := readPlanGate(t, st, system, task.ID)
	if waiting.Task.State != core.TaskAwaiting || waiting.Task.GateKind != core.GateKindPlanApproval || len(waiting.Task.Children) != 2 {
		t.Fatalf("task after the failed move=%+v, want the gate and 2 children", waiting.Task)
	}

	if err := d.dispatchSnapshot(system, waiting.Task, false); err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	after := readPlanGate(t, st, system, task.ID)
	requireImplementing(t, after, spec.Version)
	if len(after.Task.Children) != 2 {
		t.Fatalf("children=%+v, want 2", after.Task.Children)
	}
	// The parent's completed risk order is listed, so the absent implement
	// order is a real absence.
	if len(after.Orders) != 1 || after.Orders[0].Stage != core.StageRisk || after.implementOrders() != 0 {
		t.Fatalf("parent orders=%+v, want only its risk order", after.Orders)
	}
	if after.count(store.PlanApprovedEventKind) != 1 || after.count("plan.auto_approved") != 0 {
		t.Fatalf("approval events=%d automatic=%d, want 1 and 0", after.count(store.PlanApprovedEventKind), after.count("plan.auto_approved"))
	}
}

func TestPlanApproval_ConcurrentOperatorApprovalAndRedirect(t *testing.T) {
	setup := func(t *testing.T) (context.Context, context.Context, store.Store, core.Task, core.SpecVersion) {
		system, person := planGateContexts(t)
		st := store.NewMemory()
		task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: race.")
		completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
		return system, person, st, task, spec
	}
	t.Run("the approval commits first", func(t *testing.T) {
		system, person, st, task, spec := setup(t)
		if err := st.ApproveSpecVersion(person, task.ID, spec.Version); err != nil {
			t.Fatal(err)
		}
		d := newPersonGateTestDispatcher(st)
		before := readPlanGate(t, st, system, task.ID)
		// The second dispatch holds the same stale snapshot.
		for range 2 {
			if err := d.dispatchSnapshot(system, task, false); err != nil {
				t.Fatal(err)
			}
		}
		after := readPlanGate(t, st, system, task.ID)
		requireImplementing(t, after, spec.Version)
		if moved := after.count("task.state_changed") - before.count("task.state_changed"); moved != 1 || after.implementOrders() != 1 || after.count("plan.auto_approved") != 0 {
			t.Fatalf("moves=%d implement orders=%d, want one of each", moved, after.implementOrders())
		}
	})
	t.Run("the redirect commits first", func(t *testing.T) {
		system, person, st, task, _ := setup(t)
		d := newPersonGateTestDispatcher(st)
		if err := d.HandleIntervention(person, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionRedirect, ReasonCode: "changes-requested"}); err != nil {
			t.Fatal(err)
		}
		before := readPlanGate(t, st, system, task.ID)
		requirePlanRedirected(t, before)
		// The stale snapshot still names the plan gate.
		if err := d.dispatchSnapshot(system, task, false); err != nil {
			t.Fatal(err)
		}
		requireUnchanged(t, before, readPlanGate(t, st, system, task.ID))
	})
}

// requirePlanRedirected requires the plan gate's own redirect: planning is
// needed again, and the last plan move names the redirect.
func requirePlanRedirected(t *testing.T, got planGateRecord) {
	t.Helper()
	cause := ""
	for _, event := range got.Events {
		if event.Kind == core.EventTaskPlanStateChanged {
			var move struct {
				Cause string `json:"cause"`
			}
			if err := json.Unmarshal(event.Payload, &move); err != nil {
				t.Fatal(err)
			}
			cause = move.Cause
		}
	}
	if got.Task.State != core.TaskQueued || got.Task.NextStage != core.StageSpec || got.Task.PlanState != core.PlanNeeded || cause != string(core.PlanCausePlanRedirected) {
		t.Fatalf("task after the redirect=%+v cause=%q, want planning needed", got.Task, cause)
	}
}

// A person's approval of plan 1 never creates tasks for or advances the plan
// that replaced it before recovery reached the store.
func TestPlanApproval_ReplacementBeforeMaterialization(t *testing.T) {
	for _, replace := range []bool{false, true} {
		system, person := planGateContexts(t)
		base := newLegacyPlanStore()
		task, spec := setupLegacyPlanApprovalTask(t, base, system, "First child")
		if err := base.ApproveSpecVersion(person, task.ID, spec.Version); err != nil {
			t.Fatal(err)
		}
		wrapped := &planGateHookStore{Store: base}
		if replace {
			wrapped.beforeMaterialize = func() error { return redirectAndAttachReplacementPlan(system, base, task.ID) }
		}
		if err := newPersonGateTestDispatcher(wrapped).dispatchSnapshot(system, task, false); err != nil {
			t.Fatal(err)
		}
		if wrapped.materializes.Load() != 1 {
			t.Fatalf("replace=%t: materializer calls=%d, want 1", replace, wrapped.materializes.Load())
		}
		after := readPlanGate(t, base, system, task.ID)
		if !replace {
			requireImplementing(t, after, spec.Version)
			if len(after.Task.Children) != 1 || wrapped.transitions.Load() != 1 {
				t.Fatalf("children=%d moves=%d, want 1 and 1", len(after.Task.Children), wrapped.transitions.Load())
			}
			continue
		}
		requireReplacementWaits(t, after)
		if len(after.Task.Children) != 0 || wrapped.transitions.Load() != 0 {
			t.Fatalf("children=%d move attempts=%d for a replaced plan, want none", len(after.Task.Children), wrapped.transitions.Load())
		}
	}
}

// requireReplacementWaits requires plan 2 to wait, unapproved, at the gate.
func requireReplacementWaits(t *testing.T, got planGateRecord) {
	t.Helper()
	if got.Spec.Version != 2 || got.Spec.Approved || got.Task.State != core.TaskAwaiting || got.Task.GateKind != core.GateKindPlanApproval ||
		got.Task.PlanState != core.PlanAwaitingApproval || got.implementOrders() != 0 {
		t.Fatalf("plan 1's approval changed replacement plan 2: task=%+v plan=%+v", got.Task, got.Spec)
	}
	if people, others := got.approvals(2); people+others != 0 {
		t.Fatalf("replacement plan 2 has %d approvals", people+others)
	}
}

// A plan that replaces the approved one between the approval and the move
// stays at the gate, and the person's act answers the stale approval refusal.
func TestPlanApproval_ReplacementBeforePersonTransition(t *testing.T) {
	for _, replace := range []bool{false, true} {
		system, person := planGateContexts(t)
		base := store.NewMemory()
		task, spec, risk := setupPlanApprovalTask(t, base, system, planGatePolicy(riskpolicy.ModeEnforce), "# First plan\n\n- AC-1: first.")
		completePlanRiskOrder(t, base, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
		wrapped := &planGateHookStore{Store: base}
		var replaced planGateRecord
		if replace {
			wrapped.beforeTransition = func(ctx context.Context) error {
				wrapped.beforeTransition = nil
				if err := redirectAndAttachReplacementPlan(store.WithActor(ctx, store.SystemActor("redirect")), base, task.ID); err != nil {
					return err
				}
				replaced = readPlanGate(t, base, system, task.ID)
				return nil
			}
		}
		err := approvePlanAsPerson(newPersonGateTestDispatcher(wrapped), person, task)
		if wrapped.transitions.Load() != 1 {
			t.Fatalf("replace=%t: move attempts=%d, want 1", replace, wrapped.transitions.Load())
		}
		after := readPlanGate(t, base, system, task.ID)
		if !replace {
			if err != nil {
				t.Fatal(err)
			}
			requireImplementing(t, after, spec.Version)
			continue
		}
		stale := base.ApproveSpecVersion(system, task.ID, spec.Version)
		var committed *InterventionCommittedError
		if err == nil || stale == nil || err.Error() != stale.Error() || !errors.As(err, &committed) {
			t.Fatalf("overtaken approval err=%v, want the stale approval refusal %v after the commit", err, stale)
		}
		if people, _ := after.approvals(1); people != 1 {
			t.Fatalf("person's approvals of plan 1=%d, want 1", people)
		}
		requireReplacementWaits(t, after)
		requireUnchanged(t, replaced, after)
	}
}

// An approved bit that no person set never advances its version, whether or
// not a person approved an earlier one.
func TestPlanApproval_InterruptedAutomaticApproval(t *testing.T) {
	for _, tc := range []struct {
		name          string
		personEarlier bool
	}{{name: "no person approved any version"}, {name: "a person approved the earlier version", personEarlier: true}} {
		t.Run(tc.name, func(t *testing.T) {
			system, person := planGateContexts(t)
			st := store.NewMemory()
			task, _, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: interrupted.")
			completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
			version := 1
			if tc.personEarlier {
				if err := st.ApproveSpecVersion(person, task.ID, 1); err != nil {
					t.Fatal(err)
				}
				if err := redirectAndAttachReplacementPlan(system, st, task.ID); err != nil {
					t.Fatal(err)
				}
				version = 2
				completePlanRiskOrder(t, st, system, task.ID, planRiskOrder(t, st, system, task.ID, 2).Order.ID, riskpolicy.TierLow)
			}
			seedAutomaticApproval(t, st, system, task.ID, version)
			before := readPlanGate(t, st, system, task.ID)
			if people, _ := before.approvals(1); (people == 1) != tc.personEarlier || before.Spec.Version != version {
				t.Fatalf("seeded people=%d latest=%d", people, before.Spec.Version)
			}

			d := newPersonGateTestDispatcher(st)
			if err := d.dispatchSnapshot(system, before.Task, false); err != nil {
				t.Fatal(err)
			}
			requireUnchanged(t, before, readPlanGate(t, st, system, task.ID))
			pending, waits, err := d.pendingSpecGate(system, task.ID)
			if err != nil || !waits || pending.Version != version {
				t.Fatalf("pending=%+v waits=%t err=%v, want version %d", pending, waits, err, version)
			}
			if err := approvePlanAsPerson(d, person, before.Task); err != nil {
				t.Fatal(err)
			}
			after := readPlanGate(t, st, system, task.ID)
			requireImplementing(t, after, version)
			if _, others := after.approvals(version); others != 1 || !reflect.DeepEqual(after.Events[:len(before.Events)], before.Events) || !after.Spec.ApprovedAt.Equal(before.Spec.ApprovedAt) {
				t.Fatalf("the person's approval changed the earlier history: %+v", after)
			}
		})
	}
	t.Run("a person's interrupted approval finishes", func(t *testing.T) {
		system, person := planGateContexts(t)
		st := &failOnceApplyStore{Store: store.NewMemory()}
		task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: person.")
		completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
		st.failTransition.Store(true)
		d := newPersonGateTestDispatcher(st)
		if err := approvePlanAsPerson(d, person, task); err == nil {
			t.Fatal("the injected failure did not stop the move")
		}
		if err := d.dispatchSnapshot(system, task, false); err != nil {
			t.Fatal(err)
		}
		requireImplementing(t, readPlanGate(t, st, system, task.ID), spec.Version)
	})
}

// A stranded version offers the plan gate's own two acts, and no other gate
// reads as a plan gate.
func TestPlanApproval_StrandedGateActions(t *testing.T) {
	for _, action := range []core.InterventionAction{core.InterventionApprove, core.InterventionRedirect} {
		t.Run(string(action), func(t *testing.T) {
			system, person := planGateContexts(t)
			st := store.NewMemory()
			task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: stranded.")
			completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
			seedAutomaticApproval(t, st, system, task.ID, spec.Version)
			d := newPersonGateTestDispatcher(st)
			if err := d.HandleIntervention(person, task, core.Job{Stage: core.StageSpec}, core.Intervention{TaskID: task.ID, Action: action, ReasonCode: "decided"}); err != nil {
				t.Fatal(err)
			}
			after := readPlanGate(t, st, system, task.ID)
			if action == core.InterventionApprove {
				requireImplementing(t, after, spec.Version)
				return
			}
			requirePlanRedirected(t, after)
			if people, _ := after.approvals(spec.Version); people != 0 {
				t.Fatalf("a redirect recorded %d approvals", people)
			}
		})
	}
	t.Run("merge gate", func(t *testing.T) {
		system, _ := planGateContexts(t)
		st := store.NewMemory()
		task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: merge gate.")
		completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
		seedAutomaticApproval(t, st, system, task.ID, spec.Version)
		d := newPersonGateTestDispatcher(st)
		if _, waits, err := d.pendingSpecGate(system, task.ID); err != nil || !waits {
			t.Fatalf("plan gate waits=%t err=%v, want true", waits, err)
		}
		for _, command := range []taskops.Command{
			{Kind: core.TaskInterventionApproveSpec, NextStage: core.StageImplement, ProjectStages: true},
			{Kind: core.TaskDispatchStart},
			{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true},
		} {
			if _, err := taskops.New(st).Perform(system, task.ID, command); err != nil {
				t.Fatalf("%s: %v", command.Kind, err)
			}
		}
		if _, waits, err := d.pendingSpecGate(system, task.ID); err != nil || waits {
			t.Fatalf("merge gate reads as a plan gate: waits=%t err=%v", waits, err)
		}
	})
}

// A failed read of the approval history stops the act. It is neither an
// approval nor the lack of one.
func TestPlanApproval_EvidenceReadErrorStops(t *testing.T) {
	system, person := planGateContexts(t)
	st := &planGateHookStore{Store: store.NewMemory()}
	task, spec, risk := setupPlanApprovalTask(t, st, system, planGatePolicy(riskpolicy.ModeEnforce), "# Plan\n\n- AC-1: read error.")
	completePlanRiskOrder(t, st, system, task.ID, risk.Order.ID, riskpolicy.TierLow)
	if err := st.ApproveSpecVersion(person, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	d := newPersonGateTestDispatcher(st)
	before := readPlanGate(t, st, system, task.ID)
	injected := errors.New("injected history read failure")
	st.evidenceErr = injected
	if err := d.dispatchSnapshot(system, before.Task, false); !errors.Is(err, injected) {
		t.Fatalf("dispatch err=%v, want the read failure", err)
	}
	if _, waits, err := d.pendingSpecGate(system, task.ID); !errors.Is(err, injected) || waits {
		t.Fatalf("pending waits=%t err=%v, want the read failure", waits, err)
	}
	if err := approvePlanAsPerson(d, person, before.Task); !errors.Is(err, injected) {
		t.Fatalf("approve err=%v, want the read failure", err)
	}
	st.evidenceErr = nil
	requireUnchanged(t, before, readPlanGate(t, st, system, task.ID))
	if err := d.dispatchSnapshot(system, before.Task, false); err != nil {
		t.Fatal(err)
	}
	requireImplementing(t, readPlanGate(t, st, system, task.ID), spec.Version)
}

// Only a person's approval event that names exactly the version is evidence.
func TestPlanApproval_EvidenceNamesPersonAndVersion(t *testing.T) {
	event := func(change func(*core.Event)) core.Event {
		e := store.PlanApprovedEvent("task", 2)
		e.ActorID, e.ActorRole = planApprover.ID, planApprover.Role
		if change != nil {
			change(&e)
		}
		return e
	}
	payload := func(raw string) func(*core.Event) {
		return func(e *core.Event) { e.Payload = json.RawMessage(raw) }
	}
	for _, tc := range []struct {
		name   string
		change func(*core.Event)
		want   bool
	}{
		{name: "person approved this version", want: true},
		{name: "system actor", change: func(e *core.Event) { e.ActorRole = core.ActorSystem }},
		{name: "agent actor", change: func(e *core.Event) { e.ActorRole = core.ActorAgent }},
		{name: "no actor", change: func(e *core.Event) { e.ActorRole = "" }},
		{name: "other task", change: func(e *core.Event) { e.TaskID = "other" }},
		{name: "other event", change: func(e *core.Event) { e.Kind = "plan.auto_approved" }},
		{name: "earlier version", change: payload(`{"version":1}`)},
		{name: "text version", change: payload(`{"version":"2"}`)},
		{name: "no version", change: payload(`{}`)},
		{name: "broken payload", change: payload(`{"version":`)},
	} {
		if got := store.HasPersonPlanApproval([]core.Event{event(tc.change)}, "task", 2); got != tc.want {
			t.Errorf("%s: evidence=%t, want %t", tc.name, got, tc.want)
		}
	}
}
