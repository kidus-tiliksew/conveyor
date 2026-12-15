package storetest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runCratePlanApproval proves the guarded approval of one crate member on
// every backend: both eligible places, every skipped one, the recorded
// history, a repeat, two approvals at once, and the enforce refusal
// (req-task-plan-state AC-3.6; req-risk-based-review AC-4.8;
// component-plan-state invariants 3 and 10).
func runCratePlanApproval(t *testing.T, x Fixture) {
	st := x.Backend
	person := core.AuthenticatedCredential{ID: "pat_crate_plans", OwnerUserID: "usr_crate_plans", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	actor := store.Actor{ID: store.UserActorID(person.OwnerUserID), Role: core.ActorUser}
	ctx := store.WithActor(store.WithCredential(x.Context, person), actor)
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Plan approvals " + core.NewTaskID()})
	requireOK(t, err)
	other, err := st.CreateCrate(ctx, store.CrateInput{Name: "Other plans " + core.NewTaskID()})
	requireOK(t, err)

	plan := planRiskPlan(riskpolicy.TierHigh, "Kept as plan text.")
	// member files a task of crateID with an unapproved inline plan at state
	// and triage next, the shape intake leaves.
	member := func(t *testing.T, crateID string, state core.TaskState, mode riskpolicy.Mode) core.Task {
		t.Helper()
		id := fixtureTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Source: "api", Repo: "conveyor", Title: id, Body: "Crate plan " + id, BaseBranch: "main",
			Branch: "conveyor/task-" + id, State: state, NextStage: core.StageTriage, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
			IntakePlan: &core.IntakePlan{Content: plan}, SetupContract: config.PolicyContract{MaxBounces: 3}}
		if crateID != "" {
			task.Crate = &core.TaskCrate{ID: crateID}
		}
		if mode != "" {
			task.SetupContract.Risk = &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
		}
		requireOK(t, st.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{}))
		return task
	}
	perform := func(t *testing.T, id string, command taskops.Command) {
		t.Helper()
		_, err := taskops.New(st).Perform(ctx, id, command)
		requireOK(t, err)
	}
	toGate := func(t *testing.T, id string) {
		t.Helper()
		perform(t, id, taskops.Command{TriageProceed: true, Kind: core.TaskStageAdvance, ProjectStages: true})
	}
	approve := func(ctx context.Context, taskID, crateID string) (store.CratePlanApprovalResult, error) {
		return taskops.ExecutePlanApproval(ctx, st, taskID, func(ctx context.Context, lease taskops.TaskLease) (store.CratePlanApprovalResult, error) {
			return st.ApproveCratePlanCommand(ctx, lease, store.CratePlanApprovalRequest{TaskID: taskID, CrateID: crateID,
				Intervention: core.Intervention{Action: core.InterventionApprove, ReasonCode: core.CratePlanApprovalReasonCode, Comment: "Batch approval."}})
		})
	}
	kinds := func(t *testing.T, id string) []string {
		t.Helper()
		events, err := st.ListEvents(ctx, id)
		requireOK(t, err)
		out := make([]string, len(events))
		for i, event := range events {
			out[i] = event.Kind
		}
		return out
	}
	// requireUntouched runs act and fails when it changed the task, its
	// events, its interventions, or the approval of its plan.
	requireUntouched := func(t *testing.T, label, id string, act func()) {
		t.Helper()
		before, err := st.GetTask(ctx, id)
		requireOK(t, err)
		events := kinds(t, id)
		interventions, err := st.ListInterventions(ctx, id)
		requireOK(t, err)
		_, approved, err := st.GetApprovedSpecVersion(ctx, id)
		requireOK(t, err)
		act()
		after, err := st.GetTask(ctx, id)
		requireOK(t, err)
		later, err := st.ListInterventions(ctx, id)
		requireOK(t, err)
		_, nowApproved, err := st.GetApprovedSpecVersion(ctx, id)
		requireOK(t, err)
		if after.State != before.State || after.GateKind != before.GateKind || after.NextStage != before.NextStage || after.PlanState != before.PlanState ||
			nowApproved != approved || !reflect.DeepEqual(kinds(t, id), events) || len(later) != len(interventions) {
			t.Fatalf("%s changed the task: %s/%s/%s plan %s, was %s/%s/%s plan %s", label, after.State, after.GateKind, after.NextStage, after.PlanState, before.State, before.GateKind, before.NextStage, before.PlanState)
		}
	}
	requireSkipped := func(t *testing.T, label, id, crateID string) {
		t.Helper()
		requireUntouched(t, label, id, func() {
			result, err := approve(ctx, id, crateID)
			if err != nil || result.Approved || len(result.CreatedChildIDs) != 0 {
				t.Fatalf("%s: result=%+v err=%v, want skipped", label, result, err)
			}
		})
	}
	requireApproval := func(t *testing.T, id string, count int) {
		t.Helper()
		spec, approved, err := st.GetApprovedSpecVersion(ctx, id)
		requireOK(t, err)
		if !approved || spec.Version != 1 || spec.ApprovedAt.IsZero() {
			t.Fatalf("approved plan=%+v found=%t", spec, approved)
		}
		interventions, err := st.ListInterventions(ctx, id)
		requireOK(t, err)
		if len(interventions) != count {
			t.Fatalf("interventions=%+v, want %d", interventions, count)
		}
		got := interventions[len(interventions)-1]
		if got.Action != core.InterventionApprove || got.ReasonCode != core.CratePlanApprovalReasonCode || got.Comment != "Batch approval." || got.ActorID != actor.ID || got.ActorRole != actor.Role || got.At.IsZero() {
			t.Fatalf("intervention=%+v", got)
		}
	}

	t.Run("AtThePlanGate", func(t *testing.T) {
		task := member(t, crate.ID, core.TaskRunning, "")
		toGate(t, task.ID)
		before := len(kinds(t, task.ID))
		result, err := approve(ctx, task.ID, crate.ID)
		requireOK(t, err)
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if !result.Approved || !result.AtGate || result.Version != 1 || result.Task.State != core.TaskQueued ||
			current.State != core.TaskQueued || current.GateKind != "" || current.NextStage != core.StageImplement || current.PlanState != core.PlanCompleted || current.TaskCrateID() != crate.ID {
			t.Fatalf("result=%+v task=%+v", result, current)
		}
		requireApproval(t, task.ID, 1)
		want := []string{"spec.version_approved", core.EventTaskPlanStateChanged, "task.state_changed", "pipeline.transition_decided", "intervention.approve"}
		if got := kinds(t, task.ID)[before:]; !reflect.DeepEqual(got, want) {
			t.Fatalf("events=%v, want %v", got, want)
		}
		requirePlanStateMove(t, st, ctx, task.ID, core.PlanAwaitingApproval, core.PlanCompleted, core.PlanCausePlanApproved)
		requireSkipped(t, "a repeat", task.ID, crate.ID)
	})

	t.Run("BeforeTriageFinishes", func(t *testing.T) {
		for _, state := range []core.TaskState{core.TaskQueued, core.TaskRunning} {
			task := member(t, crate.ID, state, "")
			before := len(kinds(t, task.ID))
			result, err := approve(ctx, task.ID, crate.ID)
			requireOK(t, err)
			current, err := st.GetTask(ctx, task.ID)
			requireOK(t, err)
			if !result.Approved || result.AtGate || current.State != state || current.NextStage != core.StageTriage || current.PlanState != core.PlanCompleted {
				t.Fatalf("%s: result=%+v task=%+v", state, result, current)
			}
			requireApproval(t, task.ID, 1)
			want := []string{"spec.version_approved", core.EventTaskPlanStateChanged, "intervention.approve"}
			if got := kinds(t, task.ID)[before:]; !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: events=%v, want %v", state, got, want)
			}
			requireSkipped(t, "a repeat", task.ID, crate.ID)
			if state == core.TaskQueued {
				perform(t, task.ID, taskops.Command{Kind: core.TaskDispatchStart})
			}
			// Triage's proceed reads the completed plan state and opens no gate.
			toGate(t, task.ID)
			current, err = st.GetTask(ctx, task.ID)
			requireOK(t, err)
			if current.State != core.TaskQueued || current.NextStage != core.StageImplement || current.GateKind != "" {
				t.Fatalf("%s: after triage task=%+v", state, current)
			}
		}
	})

	t.Run("ParkedByTriage", func(t *testing.T) {
		task := member(t, crate.ID, core.TaskRunning, "")
		perform(t, task.ID, taskops.Command{Kind: core.TaskTriagePark, RecoveryStage: core.StageTriage, ProjectStages: true})
		result, err := approve(ctx, task.ID, crate.ID)
		requireOK(t, err)
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if !result.Approved || current.State != core.TaskParked || current.RecoveryStage != core.StageTriage || current.PlanState != core.PlanCompleted {
			t.Fatalf("result=%+v task=%+v", result, current)
		}
	})

	t.Run("SkipsEveryOtherTask", func(t *testing.T) {
		foreign := member(t, other.ID, core.TaskQueued, "")
		requireSkipped(t, "a member of another crate", foreign.ID, crate.ID)
		loose := member(t, "", core.TaskQueued, "")
		requireSkipped(t, "a task in no crate", loose.ID, crate.ID)
		left := member(t, crate.ID, core.TaskRunning, "")
		toGate(t, left.ID)
		_, err := st.ClearTaskCrate(ctx, left.ID)
		requireOK(t, err)
		requireSkipped(t, "a task that left the crate", left.ID, crate.ID)

		redirected := member(t, crate.ID, core.TaskRunning, "")
		toGate(t, redirected.ID)
		perform(t, redirected.ID, taskops.Command{Kind: core.TaskInterventionRedirect, NextStage: core.StageSpec, ProjectStages: true,
			PlanState: &taskops.PlanStateMove{To: core.PlanNeeded, Cause: core.PlanCausePlanRedirected}})
		requireSkipped(t, "a redirected plan", redirected.ID, crate.ID)

		failed := member(t, crate.ID, core.TaskRunning, "")
		perform(t, failed.ID, taskops.Command{Kind: core.TaskJobFail, RecoveryStage: core.StageTriage, ProjectStages: true})
		requireSkipped(t, "a plan behind the job failure gate", failed.ID, crate.ID)

		merge := member(t, crate.ID, core.TaskRunning, "")
		perform(t, merge.ID, taskops.Command{Kind: core.TaskGateMerge, ProjectStages: true})
		requireSkipped(t, "a plan behind the merge gate", merge.ID, crate.ID)
		revision := member(t, crate.ID, core.TaskRunning, "")
		perform(t, revision.ID, taskops.Command{Kind: core.TaskGatePlanRevision, RecoveryStage: core.StageImplement, ProjectStages: true})
		requireSkipped(t, "a plan behind the plan-revision gate", revision.ID, crate.ID)

		closed := member(t, crate.ID, core.TaskQueued, "")
		_, err = taskops.New(st).Cancel(ctx, core.Intervention{TaskID: closed.ID, Action: core.InterventionCancel, ReasonCode: "not-needed"})
		requireOK(t, err)
		requireSkipped(t, "a closed task", closed.ID, crate.ID)

		if _, err := approve(ctx, fixtureTaskID(), crate.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a missing task: %v, want not found", err)
		}
	})

	t.Run("ForeignWorkspace", func(t *testing.T) {
		task := member(t, crate.ID, core.TaskQueued, "")
		requireUntouched(t, "a foreign workspace", task.ID, func() {
			if _, err := approve(store.WithWorkspace(ctx, x.Workspace+"-foreign"), task.ID, crate.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("foreign approval: %v, want not found", err)
			}
		})
	})

	t.Run("TwoAtOnce", func(t *testing.T) {
		task := member(t, crate.ID, core.TaskRunning, "")
		toGate(t, task.ID)
		results := make([]store.CratePlanApprovalResult, 2)
		errs := make([]error, 2)
		var wait sync.WaitGroup
		for i := range results {
			wait.Add(1)
			go func() {
				defer wait.Done()
				results[i], errs[i] = approve(ctx, task.ID, crate.ID)
			}()
		}
		wait.Wait()
		requireOK(t, errors.Join(errs...))
		if results[0].Approved == results[1].Approved {
			t.Fatalf("two approvals at once: %+v, want one", results)
		}
		requireApproval(t, task.ID, 1)
	})

	t.Run("EnforceWaitsForTheRiskOrder", func(t *testing.T) {
		for _, gated := range []bool{true, false} {
			task := member(t, crate.ID, core.TaskRunning, riskpolicy.ModeEnforce)
			if gated {
				toGate(t, task.ID)
			}
			orders, err := st.ListTaskRiskOrders(ctx, task.ID)
			requireOK(t, err)
			if len(orders) != 1 {
				t.Fatalf("risk orders=%+v, want one", orders)
			}
			requireUntouched(t, "an open risk order", task.ID, func() {
				result, err := approve(ctx, task.ID, crate.ID)
				var refusal *store.PlanRiskRatingOpenError
				if !errors.As(err, &refusal) || refusal.WorkOrderID != orders[0].Order.ID || refusal.PlanVersion != 1 || result.Approved {
					t.Fatalf("gated=%t: result=%+v err=%v", gated, result, err)
				}
			})
			_, err = taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				order, _, cancelErr := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: orders[0].Order.ID, Reason: "operator ended the wait"})
				return order, cancelErr
			})
			requireOK(t, err)
			result, err := approve(ctx, task.ID, crate.ID)
			requireOK(t, err)
			if !result.Approved || result.AtGate != gated {
				t.Fatalf("gated=%t: approval after the wait=%+v", gated, result)
			}
		}
	})

	t.Run("RecordNeverWaits", func(t *testing.T) {
		task := member(t, crate.ID, core.TaskQueued, riskpolicy.ModeRecord)
		result, err := approve(ctx, task.ID, crate.ID)
		requireOK(t, err)
		orders, err := st.ListTaskRiskOrders(ctx, task.ID)
		requireOK(t, err)
		if !result.Approved || len(orders) != 1 || orders[0].Order.State != core.WorkOrderQueued {
			t.Fatalf("result=%+v risk orders=%+v", result, orders)
		}
	})

	// The batch route selects members and reads their plan state through this
	// list, so a member or a plan state missing from it would be skipped.
	t.Run("MemberListCarriesThePlanState", func(t *testing.T) {
		want := map[string]core.PlanState{}
		for _, state := range []core.TaskState{core.TaskQueued, core.TaskRunning} {
			task := member(t, other.ID, state, "")
			if state == core.TaskRunning {
				toGate(t, task.ID)
			}
			want[task.ID] = core.PlanAwaitingApproval
		}
		done := member(t, other.ID, core.TaskQueued, "")
		_, err := approve(ctx, done.ID, other.ID)
		requireOK(t, err)
		want[done.ID] = core.PlanCompleted
		listed, err := st.ListTasksFilteredWithoutBody(ctx, store.TaskFilter{Crate: other.ID})
		requireOK(t, err)
		got := map[string]core.PlanState{}
		for _, task := range listed {
			if _, filed := want[task.ID]; filed {
				got[task.ID] = task.PlanState
			}
			if task.CreatedAt.IsZero() || task.Workspace != x.Workspace {
				t.Fatalf("listed member=%+v", task)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("listed plan states=%v, want %v", got, want)
		}
	})

	t.Run("Refusals", func(t *testing.T) {
		task := member(t, crate.ID, core.TaskQueued, "")
		request := store.CratePlanApprovalRequest{TaskID: task.ID, CrateID: crate.ID, Intervention: core.Intervention{Action: core.InterventionApprove, ReasonCode: core.CratePlanApprovalReasonCode}}
		requireUntouched(t, "a refused request", task.ID, func() {
			if _, err := st.ApproveCratePlanCommand(ctx, taskops.TaskLease{}, request); err == nil {
				t.Fatal("an approval without a lease was accepted")
			}
			for name, change := range map[string]func(*store.CratePlanApprovalRequest){
				"no crate":       func(r *store.CratePlanApprovalRequest) { r.CrateID = " " },
				"another action": func(r *store.CratePlanApprovalRequest) { r.Intervention.Action = core.InterventionRedirect },
				"no reason code": func(r *store.CratePlanApprovalRequest) { r.Intervention.ReasonCode = "" },
				"a foreign job":  func(r *store.CratePlanApprovalRequest) { r.Intervention.JobID = "missing-job" },
			} {
				changed := request
				change(&changed)
				if _, err := taskops.ExecutePlanApproval(ctx, st, task.ID, func(ctx context.Context, lease taskops.TaskLease) (store.CratePlanApprovalResult, error) {
					return st.ApproveCratePlanCommand(ctx, lease, changed)
				}); err == nil {
					t.Fatalf("%s was accepted", name)
				}
			}
		})
	})
}

// runCratePlanApprovalLegacyVersion proves that the approval of a legacy
// materializing version is one transaction on every backend: the approval, the
// gate move, the intervention, the children, and their dispatch intents stand
// or fall together, and membership, gate, and version are judged with the
// write (req-task-plan-state AC-3.6; req-risk-based-review AC-4.8).
func runCratePlanApprovalLegacyVersion(t *testing.T, x Fixture) {
	st := x.Backend
	if x.SeedLegacySpecGate == nil {
		t.Fatal("conformance fixture must provide SeedLegacySpecGate for the legacy crate approval cases")
	}
	person := core.AuthenticatedCredential{ID: "pat_legacy_plans", OwnerUserID: "usr_legacy_plans", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	actor := store.Actor{ID: store.UserActorID(person.OwnerUserID), Role: core.ActorUser}
	ctx := store.WithActor(store.WithCredential(x.Context, person), actor)
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Legacy plans " + core.NewTaskID()})
	requireOK(t, err)
	repo := x.Config.Repos[0].Name
	// member files a parent at the plan gate whose latest version is a legacy
	// version with two children, the second one after the first.
	member := func(t *testing.T, childRepo string, mode riskpolicy.Mode) core.Task {
		t.Helper()
		id := fixtureTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Source: "api", Repo: repo, Title: id, Body: "Legacy plan " + id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
			SetupContract: config.PolicyContract{MaxBounces: 3}, Crate: &core.TaskCrate{ID: crate.ID}}
		if mode != "" {
			task.SetupContract.Risk = &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
		}
		requireOK(t, st.CreateTask(ctx, task))
		_, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
			PlanState: &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
			PlanVersion: &core.SpecVersion{Content: "## Intent\n\nLegacy.", Acceptance: []byte(`[]`), Decomposition: core.JSONPayload([]core.BlueprintDecompositionItem{
				{ID: "SUB-1", Repo: repo, Summary: "First child"}, {ID: "SUB-2", Repo: childRepo, Summary: "Second child", DependsOn: []string{"SUB-1"}}})}})
		requireOK(t, err)
		x.SeedLegacySpecGate(t, ctx, id, 1)
		return task
	}
	approve := func(taskID string) (store.CratePlanApprovalResult, error) {
		return taskops.ExecutePlanApproval(ctx, st, taskID, func(ctx context.Context, lease taskops.TaskLease) (store.CratePlanApprovalResult, error) {
			return st.ApproveCratePlanCommand(ctx, lease, store.CratePlanApprovalRequest{TaskID: taskID, CrateID: crate.ID,
				Intervention: core.Intervention{Action: core.InterventionApprove, ReasonCode: core.CratePlanApprovalReasonCode, Comment: "Batch approval."}})
		})
	}
	childrenOf := func(t *testing.T, parentID string) map[string]core.Task {
		t.Helper()
		tasks, err := st.ListTasks(ctx)
		requireOK(t, err)
		out := map[string]core.Task{}
		for _, task := range tasks {
			if task.ParentTaskID == parentID {
				out[task.OriginSubID] = task
			}
		}
		return out
	}
	kindsOf := func(t *testing.T, id string) []string {
		t.Helper()
		var kinds []string
		for _, event := range listEventsOK(t, st, ctx, id) {
			kinds = append(kinds, event.Kind)
		}
		return kinds
	}
	requirePending := func(t *testing.T, label, id string, events []string) {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		_, approved, err := st.GetApprovedSpecVersion(ctx, id)
		requireOK(t, err)
		interventions, err := st.ListInterventions(ctx, id)
		requireOK(t, err)
		if approved || len(interventions) != 0 || task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval || task.PlanState != core.PlanAwaitingApproval ||
			len(childrenOf(t, id)) != 0 || !reflect.DeepEqual(kindsOf(t, id), events) {
			t.Fatalf("%s wrote something: task=%+v approved=%t interventions=%+v children=%v", label, task, approved, interventions, childrenOf(t, id))
		}
	}

	t.Run("CommitsEverythingTogether", func(t *testing.T) {
		task := member(t, repo, "")
		before := len(kindsOf(t, task.ID))
		result, err := approve(task.ID)
		requireOK(t, err)
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if !result.Approved || !result.AtGate || result.Version != 1 || current.State != core.TaskQueued || current.GateKind != "" || current.NextStage != core.StageImplement || current.PlanState != core.PlanCompleted {
			t.Fatalf("result=%+v task=%+v", result, current)
		}
		children := childrenOf(t, task.ID)
		first, second := children["SUB-1"], children["SUB-2"]
		if len(children) != 2 || !reflect.DeepEqual(result.CreatedChildIDs, []string{first.ID, second.ID}) || first.State != core.TaskQueued || second.State != core.TaskQueued {
			t.Fatalf("created=%v children=%+v", result.CreatedChildIDs, children)
		}
		if blocking, err := st.ListBlockingTaskIDs(ctx, second.ID); err != nil || !reflect.DeepEqual(blocking, []string{first.ID}) {
			t.Fatalf("second child waits for %v err=%v", blocking, err)
		}
		if st.IsDurable() {
			for _, id := range []string{task.ID, first.ID, second.ID} {
				job, err := logqueue.Load(ctx, st.Log(), x.Workspace, logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), id))
				if err != nil || !job.Active() || job.Generation != 1 {
					t.Fatalf("dispatch intent of %s=%+v err=%v", id, job, err)
				}
			}
		}
		interventions, err := st.ListInterventions(ctx, task.ID)
		requireOK(t, err)
		if len(interventions) != 1 || interventions[0].ActorID != actor.ID || interventions[0].ActorRole != actor.Role || interventions[0].ReasonCode != core.CratePlanApprovalReasonCode || interventions[0].Comment != "Batch approval." {
			t.Fatalf("interventions=%+v", interventions)
		}
		counts := map[string]int{}
		for _, kind := range kindsOf(t, task.ID)[before:] {
			counts[kind]++
		}
		if want := map[string]int{"blueprint.materialized": 1, "spec.version_approved": 1, core.EventTaskPlanStateChanged: 1, "task.state_changed": 1, "pipeline.transition_decided": 1, "intervention.approve": 1}; !reflect.DeepEqual(counts, want) {
			t.Fatalf("events=%v, want %v", counts, want)
		}

		events := kindsOf(t, task.ID)
		repeat, err := approve(task.ID)
		requireOK(t, err)
		if repeat.Approved || len(repeat.CreatedChildIDs) != 0 || len(childrenOf(t, task.ID)) != 2 || !reflect.DeepEqual(kindsOf(t, task.ID), events) {
			t.Fatalf("repeat=%+v children=%v events=%v", repeat, childrenOf(t, task.ID), kindsOf(t, task.ID))
		}
	})

	t.Run("SkipsATaskThatLeftTheCrate", func(t *testing.T) {
		task := member(t, repo, "")
		_, err := st.ClearTaskCrate(ctx, task.ID)
		requireOK(t, err)
		events := kindsOf(t, task.ID)
		result, err := approve(task.ID)
		requireOK(t, err)
		if result.Approved {
			t.Fatalf("a task outside the crate was approved: %+v", result)
		}
		requirePending(t, "the skipped approval", task.ID, events)
	})

	// The removal and the approval race. Whichever commits first decides: an
	// approval never follows the removal, and a skipped task has no child.
	t.Run("RemovalRacesTheWrite", func(t *testing.T) {
		for range 8 {
			task := member(t, repo, "")
			var result store.CratePlanApprovalResult
			var approveErr, clearErr error
			start := make(chan struct{})
			var wait sync.WaitGroup
			wait.Add(2)
			go func() { defer wait.Done(); <-start; result, approveErr = approve(task.ID) }()
			go func() { defer wait.Done(); <-start; _, clearErr = st.ClearTaskCrate(ctx, task.ID) }()
			close(start)
			wait.Wait()
			requireOK(t, errors.Join(approveErr, clearErr))
			approvedAt, clearedAt := int64(-1), int64(-1)
			for _, event := range listEventsOK(t, st, ctx, task.ID) {
				switch event.Kind {
				case "spec.version_approved":
					approvedAt = event.ID
				case "task.crate_cleared":
					clearedAt = event.ID
				}
			}
			_, approved, err := st.GetApprovedSpecVersion(ctx, task.ID)
			requireOK(t, err)
			children := len(childrenOf(t, task.ID))
			if approved != result.Approved || (approved && (children != 2 || approvedAt > clearedAt)) || (!approved && (children != 0 || approvedAt != -1)) {
				t.Fatalf("result=%+v approved=%t children=%d approval event %d, removal event %d", result, approved, children, approvedAt, clearedAt)
			}
		}
	})

	t.Run("AFailureWritesNothing", func(t *testing.T) {
		task := member(t, "missing-repository", "")
		events := kindsOf(t, task.ID)
		if result, err := approve(task.ID); err == nil || result.Approved {
			t.Fatalf("result=%+v err=%v, want the unconfigured repository refused", result, err)
		}
		requirePending(t, "the failed approval", task.ID, events)
	})

	t.Run("EnforceWaitsForTheRiskOrder", func(t *testing.T) {
		task := member(t, repo, riskpolicy.ModeEnforce)
		events := kindsOf(t, task.ID)
		var refusal *store.PlanRiskRatingOpenError
		if _, err := approve(task.ID); !errors.As(err, &refusal) {
			t.Fatalf("err=%v, want the open risk order", err)
		}
		requirePending(t, "the refused approval", task.ID, events)
	})
}

// runIntakePlanReviewSeats proves that every backend stores the review seat
// count of an intake plan on plan version 1 and reads back the same optional
// value (req-task-plan-state AC-2.7; req-review-gates-evidence REQ-2).
func runIntakePlanReviewSeats(t *testing.T, x Fixture) {
	person := core.AuthenticatedCredential{ID: "pat_plan_seats", OwnerUserID: "usr_plan_seats", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	ctx := store.WithActor(store.WithCredential(x.Context, person), store.Actor{ID: store.UserActorID(person.OwnerUserID), Role: core.ActorUser})
	seats := func(value int) *int { return &value }
	create := func(count *int, approved bool) (core.Task, error) {
		id := fixtureTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Source: "api", Repo: "conveyor", Title: id, Body: "Plan seats " + id, BaseBranch: "main",
			Branch: "conveyor/task-" + id, State: core.TaskQueued, NextStage: core.StageTriage, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
			IntakePlan: &core.IntakePlan{Content: planRiskPlan(riskpolicy.TierHigh, "Kept as plan text."), Approved: approved, ReviewSeats: count}}
		return task, x.Backend.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{})
	}
	for _, count := range []*int{nil, seats(1), seats(3), seats(store.MaxReviewSeatCount)} {
		for _, approved := range []bool{false, true} {
			task, err := create(count, approved)
			requireOK(t, err)
			latest, found, err := x.Backend.GetLatestSpecVersion(ctx, task.ID)
			requireOK(t, err)
			first, firstFound, err := x.Backend.GetSpecVersion(ctx, task.ID, core.IntakePlanVersion)
			requireOK(t, err)
			if !found || !firstFound || latest.Version != core.IntakePlanVersion || latest.Approved != approved ||
				!reflect.DeepEqual(latest.ReviewSeats, count) || !reflect.DeepEqual(first.ReviewSeats, count) {
				t.Fatalf("approved=%t: latest seats=%v version 1 seats=%v, want %v", approved, latest.ReviewSeats, first.ReviewSeats, count)
			}
			plan, hasApproved, err := x.Backend.GetApprovedSpecVersion(ctx, task.ID)
			requireOK(t, err)
			if hasApproved != approved || (approved && !reflect.DeepEqual(plan.ReviewSeats, count)) {
				t.Fatalf("approved=%t: approved plan=%+v found=%t", approved, plan, hasApproved)
			}
		}
	}
	for _, count := range []int{0, -1, store.MaxReviewSeatCount + 1} {
		task, err := create(seats(count), true)
		if err == nil {
			t.Fatalf("an intake plan with %d seats was stored", count)
		}
		if _, err := x.Backend.GetTask(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a refused intake plan recorded its task: %v", err)
		}
	}
}
