package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runTaskStartOver(t *testing.T, factory Factory) {
	t.Run("pull_request_close", func(t *testing.T) { runPullRequestClose(t, factory) })
	t.Run("open_branch_unique", func(t *testing.T) { runOpenBranchUnique(t, factory.fresh(t, nil)) })
	for _, withPlan := range []bool{false, true} {
		t.Run(map[bool]string{false: "without_plan", true: "with_plan"}[withPlan], func(t *testing.T) {
			x := factory.fresh(t, nil)
			st, ctx := x.Backend, store.WithActor(x.Context, store.Actor{ID: "restart-operator", Role: core.ActorHuman})
			newTask := func() core.Task {
				return core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Source: "test", Title: "Restart fixture", Body: "Preserve this task body", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, SpecApproval: true, PolicyVersion: 7, SetupContract: x.Config.FreezePolicy(), CreatedAt: time.Now().UTC()}
			}
			old := newTask()
			old.Branch = "conveyor/task-" + old.ID
			open, merged := newTask(), newTask()
			open.Branch = "conveyor/task-" + open.ID
			merged.Branch = "conveyor/task-" + merged.ID
			for _, task := range []core.Task{open, merged} {
				if err := st.CreateTask(ctx, task); err != nil {
					t.Fatal(err)
				}
			}
			req, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Restart requirement"}, core.RequirementVersion{Content: "# Baseline", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep context."}}})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = st.ConfirmRequirementVersion(ctx, req.ID, 1); err != nil {
				t.Fatal(err)
			}
			design, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-" + core.NewTaskID(), Title: "Restart design", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Baseline\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, 1); err != nil {
				t.Fatal(err)
			}
			if err = st.CreateTaskWithDependenciesAndContext(ctx, old, []string{open.ID, merged.ID}, store.TaskContextInput{RequirementIDs: []string{req.ID}, DesignIDs: []string{design.ID}}); err != nil {
				t.Fatal(err)
			}
			// The retired task was stored with hold before the retirement; its
			// successor carries none and the stored value stays (DEC-125(3)).
			requireStoredTaskHoldSeed(t, x.SeedStoredTaskHold)(t, ctx, old.ID)
			if _, err = taskops.New(st).Perform(ctx, merged.ID, taskops.Command{Kind: core.TaskMergeRecover}); err != nil {
				t.Fatal(err)
			}
			updated, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: req.ID, Content: "# Current", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep current context."}}})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = st.ConfirmRequirementVersion(ctx, req.ID, updated.Version); err != nil {
				t.Fatal(err)
			}
			newer, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: "# Newer design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, newer.Version); err != nil {
				t.Fatal(err)
			}
			ownReq, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: req.ID, Content: "# Task proposal", Origin: core.RequirementOriginImplementation, OriginTaskID: old.ID, Statements: updated.Statements})
			if err != nil {
				t.Fatal(err)
			}
			ownDesign, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: "# Task design proposal\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: old.ID})
			if err != nil {
				t.Fatal(err)
			}
			otherReq, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: req.ID, Content: "# Other task proposal", Origin: core.RequirementOriginImplementation, OriginTaskID: open.ID, Statements: updated.Statements})
			if err != nil {
				t.Fatal(err)
			}
			job := core.Job{ID: old.ID + "-spec-1", TaskID: old.ID, Stage: core.StageSpec, State: core.JobPending}
			order := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: old.ID, Stage: job.Stage}
			if _, err := For(st).CreateStageWorkOrder(ctx, job, order); err != nil {
				t.Fatal(err)
			}
			if withPlan {
				spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: old.ID, Content: "## Approved previous approach", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`)})
				if err != nil {
					t.Fatal(err)
				}
				if err = st.ApproveSpecVersion(ctx, old.ID, spec.Version); err != nil {
					t.Fatal(err)
				}
			}
			request := core.TaskStartOverRequest{TaskID: old.ID, RequestID: "restart-1", Reason: "Try a fresh approach", Note: "Keep the API small."}
			got, err := taskops.New(st).StartOver(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Created || got.Task.State != core.TaskClosed || got.Task.SupersededBy != got.Successor.ID || got.Successor.Supersedes != old.ID || got.Successor.Branch == old.Branch || got.Successor.State != core.TaskQueued || got.Successor.NextStage != core.StageTriage {
				t.Fatalf("result=%+v", got)
			}
			if got.Successor.Body != old.Body || got.Successor.Source != old.Source || got.Successor.Repo != old.Repo || got.Successor.BaseBranch != old.BaseBranch || got.Successor.SpecApproval != old.SpecApproval || got.Successor.PolicyVersion != old.PolicyVersion || !reflect.DeepEqual(got.Successor.SetupContract, old.SetupContract) {
				t.Fatal("intake contract was not preserved")
			}
			retired, err := st.GetTask(ctx, old.ID)
			if err != nil || retired.SupersededBy != got.Successor.ID || retired.Branch != old.Branch || !retired.Hold {
				t.Fatalf("retired=%+v err=%v", retired, err)
			}
			successor, err := st.GetTask(ctx, got.Successor.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Successor.Hold || successor.Hold {
				t.Fatalf("successor inherited the retired task's stored hold: %+v", successor)
			}
			// The retired task required a plan, so the successor needs one; a
			// retired approved plan is reference context, never a plan version
			// (component-task-lifecycle invariant 36; AC-7.3).
			if got.Successor.PlanState != core.PlanNeeded || successor.PlanState != core.PlanNeeded {
				t.Fatalf("successor plan_state=%q stored %q, want needed", got.Successor.PlanState, successor.PlanState)
			}
			if _, found, err := st.GetLatestSpecVersion(ctx, successor.ID); err != nil || found {
				t.Fatalf("successor carries a plan version: found=%t err=%v", found, err)
			}
			if len(successor.Dependencies) != 1 || successor.Dependencies[0].ID != open.ID {
				t.Fatalf("dependencies=%+v", successor.Dependencies)
			}
			context, err := store.TaskContextForTask(ctx, st, successor.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(context.Requirements) != 1 || context.Requirements[0].Version != updated.Version || len(context.Designs) != 1 || context.Designs[0].Version != 1 {
				t.Fatalf("context=%+v", context)
			}
			// Starting over decides no proposal: each stays pending with its
			// origin and no dismissal record, and stays decidable
			// (req-260810-23b69f REQ-3, REQ-4; req-task-authority-boundary AC-1.4).
			pendingReq, err := st.GetRequirementVersion(ctx, req.ID, ownReq.Version)
			if err != nil || pendingReq.Retired || pendingReq.Confirmed || pendingReq.DismissalNote != "" || pendingReq.OriginTaskID != old.ID {
				t.Fatalf("requirement=%+v err=%v", pendingReq, err)
			}
			pendingDesign, err := st.GetSystemDesignVersion(ctx, design.ID, ownDesign.Version)
			if err != nil || pendingDesign.Dismissed || pendingDesign.Confirmed || pendingDesign.DismissalNote != "" || pendingDesign.OriginTaskID != old.ID {
				t.Fatalf("design=%+v err=%v", pendingDesign, err)
			}
			other, err := st.GetRequirementVersion(ctx, req.ID, otherReq.Version)
			if err != nil || other.Retired {
				t.Fatal("another task's proposal was dismissed")
			}
			retiredEvents, err := st.ListEvents(ctx, old.ID)
			requireOK(t, err)
			for _, event := range retiredEvents {
				if strings.Contains(event.Kind, "dismissed") || strings.Contains(event.Kind, "retired") {
					t.Fatalf("start over recorded a proposal decision: %+v", event)
				}
			}
			pending, err := st.ListPendingProposals(ctx)
			requireOK(t, err)
			listed := map[string]bool{}
			for _, proposal := range pending {
				if proposal.OriginType == "task" && proposal.OriginID == old.ID {
					listed[proposal.Tier] = true
				}
			}
			if !listed["requirement"] || !listed["system_design"] {
				t.Fatalf("pending list after start over=%+v", pending)
			}
			if _, _, err = st.DismissSystemDesignVersion(ctx, design.ID, ownDesign.Version); err != nil {
				t.Fatalf("pending design not decidable after start over: %v", err)
			}
			cancelled, err := st.GetWorkOrder(ctx, order.ID)
			if err != nil || cancelled.State != core.WorkOrderCancelled {
				t.Fatalf("cancelled=%+v err=%v", cancelled, err)
			}
			artifacts, err := st.ListArtifactsForLineage(ctx, []core.LineageNode{{Type: core.LineageTask, ID: successor.ID}})
			if err != nil {
				t.Fatal(err)
			}
			if withPlan {
				if len(artifacts) != 1 {
					t.Fatalf("artifacts=%+v", artifacts)
				}
				_, content, err := st.GetArtifact(ctx, artifacts[0].ID)
				if err != nil || !strings.Contains(string(content), "reference only") || !strings.Contains(string(content), "Approved previous approach") {
					t.Fatalf("plan=%s err=%v", content, err)
				}
			} else if len(artifacts) != 0 {
				t.Fatal("invented a plan")
			}
			job = core.Job{ID: successor.ID + "-spec-1", TaskID: successor.ID, Stage: core.StageSpec, State: core.JobPending}
			order = core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: successor.ID, Stage: job.Stage}
			if _, err = For(st).CreateStageWorkOrder(ctx, job, order); err != nil {
				t.Fatal(err)
			}
			first, err := st.GetWorkOrder(ctx, order.ID)
			if err != nil || !strings.Contains(first.OperatorDirection, request.Reason) || !strings.Contains(first.OperatorDirection, request.Note) {
				t.Fatalf("first direction=%q err=%v", first.OperatorDirection, err)
			}
			before, err := st.ListEvents(ctx, old.ID)
			requireOK(t, err)
			replay, err := taskops.New(st).StartOver(ctx, request)
			if err != nil || replay.Created || replay.Successor.ID != successor.ID {
				t.Fatalf("replay=%+v err=%v", replay, err)
			}
			after, err := st.ListEvents(ctx, old.ID)
			requireOK(t, err)
			if len(before) != len(after) {
				t.Fatal("replay appended events")
			}
			if stillPending, err := st.GetRequirementVersion(ctx, req.ID, ownReq.Version); err != nil || stillPending.Retired || stillPending.Confirmed {
				t.Fatalf("replay decided a pending proposal: %+v err=%v", stillPending, err)
			}
			request.Note = "changed"
			if _, err = taskops.New(st).StartOver(ctx, request); !errors.Is(err, store.ErrStartOverRequestConflict) {
				t.Fatalf("conflicting replay=%v", err)
			}
			request.RequestID = "RESTART-1"
			if _, err = taskops.New(st).StartOver(ctx, request); !errors.Is(err, store.ErrTaskTerminal) {
				t.Fatalf("terminal=%v", err)
			}
		})
	}
	t.Run("concurrent_retries", func(t *testing.T) {
		x := factory.fresh(t, nil)
		old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Concurrent restart", Title: "Concurrent", State: core.TaskQueued}
		old.Branch = "conveyor/task-" + old.ID
		if err := x.Backend.CreateTask(x.Context, old); err != nil {
			t.Fatal(err)
		}
		results := make([]core.TaskStartOverResult, 4)
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = taskops.New(x.Backend).StartOver(x.Context, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "same", Reason: "retry"})
			}()
		}
		wg.Wait()
		created := 0
		for i, result := range results {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			if result.Successor.ID != results[0].Successor.ID {
				t.Fatal("duplicate successors")
			}
			if result.Created {
				created++
			}
		}
		if created != 1 {
			t.Fatalf("created=%d", created)
		}
	})
	t.Run("different_requests_race", func(t *testing.T) {
		x := factory.fresh(t, nil)
		old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Race", Title: "Race", State: core.TaskRunning}
		old.Branch = "conveyor/task-" + old.ID
		if err := x.Backend.CreateTask(x.Context, old); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = taskops.New(x.Backend).StartOver(x.Context, core.TaskStartOverRequest{TaskID: old.ID, RequestID: fmt.Sprintf("request-%d", i), Reason: "retry"})
			}()
		}
		wg.Wait()
		if !((errs[0] == nil && errors.Is(errs[1], store.ErrTaskTerminal)) || (errs[1] == nil && errors.Is(errs[0], store.ErrTaskTerminal))) {
			t.Fatalf("race errors=%v", errs)
		}
	})
	t.Run("concurrent_dependency_addition", func(t *testing.T) {
		x := factory.fresh(t, nil)
		for range 8 {
			old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Dependency race", State: core.TaskRunning}
			old.Branch = "conveyor/task-" + old.ID
			dependency := old
			dependency.ID = core.NewTaskID()
			dependency.Branch = "conveyor/task-" + dependency.ID
			for _, task := range []core.Task{old, dependency} {
				if err := x.Backend.CreateTask(x.Context, task); err != nil {
					t.Fatal(err)
				}
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var result core.TaskStartOverResult
			var restartErr, addErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				result, restartErr = taskops.New(x.Backend).StartOver(x.Context, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "restart", Reason: "fresh"})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, addErr = x.Backend.AddTaskDependency(x.Context, store.DependencyAdditionRequest{TaskID: old.ID, DependsOnTaskID: dependency.ID, RequestID: "add-" + old.ID, Reason: "required"})
			}()
			close(start)
			wg.Wait()
			if restartErr != nil || (addErr != nil && !errors.Is(addErr, store.ErrTaskTerminal)) {
				t.Fatalf("restart=%v dependency=%v", restartErr, addErr)
			}
			successor, err := x.Backend.GetTask(x.Context, result.Successor.ID)
			if err != nil {
				t.Fatal(err)
			}
			if addErr == nil && (len(successor.Dependencies) != 1 || successor.Dependencies[0].ID != dependency.ID) {
				t.Fatalf("lost committed dependency: %+v", successor.Dependencies)
			}
			if addErr != nil && len(successor.Dependencies) != 0 {
				t.Fatal("copied refused dependency")
			}
		}
	})

	t.Run("already_decided_and_workspace_isolation", func(t *testing.T) {
		x := factory.fresh(t, nil)
		old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Decided", Title: "Decided", State: core.TaskRunning}
		old.Branch = "conveyor/task-" + old.ID
		if err := x.Backend.CreateTask(x.Context, old); err != nil {
			t.Fatal(err)
		}
		req, pending, err := x.Backend.CreateRequirement(x.Context, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Decided"}, core.RequirementVersion{Content: "# Decided", Origin: core.RequirementOriginImplementation, OriginTaskID: old.ID, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Decided requirement."}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = x.Backend.ConfirmRequirementVersion(x.Context, req.ID, pending.Version); err != nil {
			t.Fatal(err)
		}
		request := core.TaskStartOverRequest{TaskID: old.ID, RequestID: "decided", Reason: "retry"}
		if _, err = taskops.New(x.Backend).StartOver(store.WithWorkspace(x.Context, x.Workspace+"-foreign"), request); err == nil {
			t.Fatal("foreign task restarted")
		}
		if _, err = taskops.New(x.Backend).StartOver(x.Context, request); err != nil {
			t.Fatalf("decided proposal blocked restart: %v", err)
		}
	})

	t.Run("successor_plan_state", func(t *testing.T) {
		x := factory.fresh(t, nil)
		for _, test := range []struct {
			retired core.PlanState
			want    core.PlanState
		}{
			{core.PlanNotRequired, core.PlanNotRequired},
			{core.PlanNeeded, core.PlanNeeded},
			{core.PlanAwaitingApproval, core.PlanNeeded},
			{core.PlanCompleted, core.PlanNeeded},
		} {
			old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Plan state", Title: "Plan state", State: core.TaskRunning, PlanState: test.retired, PolicyVersion: 1}
			old.Branch = "conveyor/task-" + old.ID
			if err := x.Backend.CreateTask(x.Context, old); err != nil {
				t.Fatal(err)
			}
			got, err := taskops.New(x.Backend).StartOver(x.Context, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "plan-state-" + old.ID, Reason: "retry"})
			if err != nil {
				t.Fatal(err)
			}
			successor, err := x.Backend.GetTask(x.Context, got.Successor.ID)
			if err != nil || successor.PlanState != test.want || got.Successor.PlanState != test.want {
				t.Fatalf("retired %s: successor plan_state=%q stored %q err=%v, want %s", test.retired, got.Successor.PlanState, successor.PlanState, err, test.want)
			}
			events, err := x.Backend.ListEvents(x.Context, successor.ID)
			if err != nil {
				t.Fatal(err)
			}
			moves := 0
			for _, event := range events {
				if event.Kind == core.EventTaskPlanStateChanged {
					moves++
				}
			}
			if moves != 1 {
				t.Fatalf("retired %s: successor recorded %d plan-state moves, want the intake move", test.retired, moves)
			}
		}
	})

	t.Run("rollback_after_cancellation", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, store.WithActor(x.Context, store.Actor{ID: "restart-operator", Role: core.ActorHuman})
		old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Rollback", Title: "Rollback", State: core.TaskRunning}
		old.Branch = "conveyor/task-" + old.ID
		if err := st.CreateTask(ctx, old); err != nil {
			t.Fatal(err)
		}
		req, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Rollback proposal"}, core.RequirementVersion{Content: "# Confirmed", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep pending."}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, req.ID, 1); err != nil {
			t.Fatal(err)
		}
		pending, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: req.ID, Content: "# Pending", Origin: core.RequirementOriginImplementation, OriginTaskID: old.ID, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep pending."}}})
		if err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: old.ID + "-implement-1", TaskID: old.ID, Stage: core.StageImplement, State: core.JobPending}
		order := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: old.ID, Stage: job.Stage}
		if _, err = For(st).CreateStageWorkOrder(ctx, job, order); err != nil {
			t.Fatal(err)
		}
		beforeOrder, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil || beforeOrder.State == core.WorkOrderCancelled {
			t.Fatalf("work order=%+v err=%v", beforeOrder, err)
		}
		beforeProposal, err := st.GetRequirementVersion(ctx, req.ID, pending.Version)
		if err != nil || beforeProposal.Retired {
			t.Fatalf("proposal=%+v err=%v", beforeProposal, err)
		}
		before, err := st.ListEvents(ctx, old.ID)
		requireOK(t, err)
		faultCtx := store.WithTaskStartOverFault(ctx, func(step string) error {
			if step == "successor" {
				return fmt.Errorf("injected successor failure")
			}
			return nil
		})
		if _, err = taskops.New(st).StartOver(faultCtx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "rollback", Reason: "retry"}); err == nil {
			t.Fatal("injected successor failure accepted")
		}
		after, err := st.ListEvents(ctx, old.ID)
		requireOK(t, err)
		got, err := st.GetTask(ctx, old.ID)
		if err != nil || got.State != old.State || got.SupersededBy != "" || len(before) != len(after) {
			t.Fatalf("partial cancellation task=%+v err=%v", got, err)
		}
		afterOrder, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil || afterOrder.State != beforeOrder.State {
			t.Fatalf("work order after rollback=%+v err=%v", afterOrder, err)
		}
		afterProposal, err := st.GetRequirementVersion(ctx, req.ID, pending.Version)
		if err != nil || afterProposal.Retired || afterProposal.DismissalNote != beforeProposal.DismissalNote {
			t.Fatalf("proposal after rollback=%+v err=%v", afterProposal, err)
		}
		tasks, err := st.ListTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.Supersedes == old.ID {
				t.Fatalf("successor persisted=%+v", task)
			}
		}
	})

	t.Run("unavailable_context_dropped", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, store.WithActor(x.Context, store.Actor{ID: "restart-operator", Role: core.ActorHuman})
		old := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Drop", Title: "Drop", State: core.TaskRunning}
		old.Branch = "conveyor/task-" + old.ID
		keepReq, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-keep-restart", Title: "Keep"}, core.RequirementVersion{Content: "# Keep", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep confirmed."}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, keepReq.ID, 1); err != nil {
			t.Fatal(err)
		}
		unconfirmed, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-unconfirmed-restart", Title: "Unconfirmed"}, core.RequirementVersion{Content: "# Unconfirmed", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Stay unconfirmed."}}})
		if err != nil {
			t.Fatal(err)
		}
		keepDesign, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-keep-restart", Title: "Keep design", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Keep\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, keepDesign.ID, 1); err != nil {
			t.Fatal(err)
		}
		archived, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-archived-restart", Title: "Archived design", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Archived\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - cmd/**\n```", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, archived.ID, 1); err != nil {
			t.Fatal(err)
		}
		if err = st.ArchiveSystemDesign(ctx, archived.ID, "operator", nil); err != nil {
			t.Fatal(err)
		}
		if err = st.CreateTaskWithDependenciesAndContext(ctx, old, nil, store.TaskContextInput{RequirementIDs: []string{keepReq.ID}, DesignIDs: []string{keepDesign.ID}}); err != nil {
			t.Fatal(err)
		}
		for _, event := range []core.Event{
			{TaskID: old.ID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{"id": "missing-restart-requirement"})},
			{TaskID: old.ID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{"id": unconfirmed.ID})},
			{TaskID: old.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": archived.ID, "version": 1})},
		} {
			if err = st.AppendEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
		result, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "drop", Reason: "retry"})
		if err != nil {
			t.Fatalf("start over: %v", err)
		}
		wantDrops := []core.TaskStartOverDroppedContext{
			{Kind: "requirement", ID: "missing-restart-requirement", Reason: "missing"},
			{Kind: "requirement", ID: unconfirmed.ID, Reason: "unconfirmed"},
			{Kind: "system design", ID: archived.ID, Reason: "archived"},
		}
		if !result.Created || !reflect.DeepEqual(result.DroppedContext, wantDrops) {
			t.Fatalf("result=%+v want=%+v", result, wantDrops)
		}
		inherited, err := store.TaskContextForTask(ctx, st, result.Successor.ID)
		if err != nil || len(inherited.Requirements) != 1 || inherited.Requirements[0].ID != keepReq.ID || inherited.Requirements[0].Version != 1 || len(inherited.Designs) != 1 || inherited.Designs[0].ID != keepDesign.ID || inherited.Designs[0].Version != 1 {
			t.Fatalf("successor context=%+v err=%v", inherited, err)
		}
		retiredEvents, err := st.ListEvents(ctx, old.ID)
		requireOK(t, err)
		for _, event := range retiredEvents {
			if event.Kind == store.TaskStartOverContextDropped {
				t.Fatalf("drop event on retired task: %+v", event)
			}
		}
		successorEvents, err := st.ListEvents(ctx, result.Successor.ID)
		requireOK(t, err)
		drops := store.StartOverDroppedContextFromEvents(successorEvents)
		if !reflect.DeepEqual(drops, result.DroppedContext) {
			t.Fatalf("successor drops=%+v", drops)
		}
		dropEvents := 0
		for _, event := range successorEvents {
			if event.Kind == store.TaskStartOverContextDropped {
				dropEvents++
			}
		}
		if dropEvents != 1 {
			t.Fatalf("successor drop events=%d", dropEvents)
		}
		replay, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "drop", Reason: "retry"})
		if err != nil || replay.Created || !reflect.DeepEqual(replay.DroppedContext, result.DroppedContext) {
			t.Fatalf("replay=%+v err=%v", replay, err)
		}
		replayEvents, err := st.ListEvents(ctx, result.Successor.ID)
		requireOK(t, err)
		replayDrops := 0
		for _, event := range replayEvents {
			if event.Kind == store.TaskStartOverContextDropped {
				replayDrops++
			}
		}
		if replayDrops != 1 || len(replayEvents) != len(successorEvents) {
			t.Fatalf("replay drop events=%d events=%d want 1 and %d", replayDrops, len(replayEvents), len(successorEvents))
		}
	})

	t.Run("RestartCopyFields", func(t *testing.T) { runRestartCopyFields(t, factory.fresh(t, nil)) })
	t.Run("RestartBase", func(t *testing.T) { runRestartBase(t, factory.fresh(t, nil)) })
	t.Run("RestartDesignPinTwo", func(t *testing.T) { runRestartDesignPinTwo(t, factory.fresh(t, nil)) })
}

// runOpenBranchUnique keeps the open-branch refusal of the retired
// TaskBranchUniqueness suite on every backend (DEC-42; DEC-70): a create or an
// attach of a branch that another open task of the repository holds fails
// with that task named and changes nothing, and closing the holder frees it.
func runOpenBranchUnique(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	branchTask := func(title string) core.Task {
		return core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", Title: title, BaseBranch: "main", Branch: "feature/open-" + x.Workspace, State: core.TaskQueued, NextStage: core.StageImplement}
	}
	holder, duplicate := branchTask("holder"), branchTask("duplicate")
	requireOK(t, st.CreateTask(ctx, holder))
	if err := st.CreateTask(ctx, duplicate); !errors.Is(err, store.ErrTaskBranchConflict) || !strings.Contains(err.Error(), holder.ID) {
		t.Fatalf("create on an open branch: %v", err)
	}
	if _, err := st.GetTask(ctx, duplicate.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused create stored the task: %v", err)
	}
	sibling := newAggregateTask(t, x)
	if _, err := st.AttachTaskBranch(ctx, sibling.ID, holder.Branch); !errors.Is(err, store.ErrTaskBranchConflict) || !strings.Contains(err.Error(), holder.ID) {
		t.Fatalf("attach of an open branch: %v", err)
	}
	if current, err := st.GetTask(ctx, sibling.ID); err != nil || current.Branch != sibling.Branch {
		t.Fatalf("refused attach changed the branch to %q: %v", current.Branch, err)
	}
	if _, err := taskops.New(st).Cancel(ctx, core.Intervention{TaskID: holder.ID, Action: core.InterventionCancel, ReasonCode: "operator_cancel", Comment: "release branch"}); err != nil {
		t.Fatal(err)
	}
	requireOK(t, st.CreateTask(ctx, duplicate))
}

// runRestartCopyFields proves that a successor keeps the title, the merge gate,
// and the workspace of the task that it replaces (component-task-lifecycle
// rule 8; req-task-lifecycle-and-queue REQ-5 and REQ-7).
func runRestartCopyFields(t *testing.T, x Fixture) {
	old := core.Task{ID: fixtureTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Body: "Restart with a merge gate.", State: core.TaskRunning, NextStage: core.StageImplement, MergeApproval: true, CreatedAt: time.Now().UTC()}
	old.Title = "Restart title " + old.ID
	old.Branch = "conveyor/task-" + old.ID
	requireOK(t, x.Backend.CreateTask(x.Context, old))
	source, err := x.Backend.GetTask(x.Context, old.ID)
	requireOK(t, err)
	if source.Title != old.Title || !source.MergeApproval || source.Workspace != x.Workspace {
		t.Fatalf("source title=%q merge gate=%v workspace=%q, want %q, true, %q", source.Title, source.MergeApproval, source.Workspace, old.Title, x.Workspace)
	}
	got, err := taskops.New(x.Backend).StartOver(x.Context, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "restart-copy", Reason: "Try again"})
	requireOK(t, err)
	stored, err := x.Backend.GetTask(x.Context, got.Successor.ID)
	if err != nil {
		t.Fatalf("read successor %s in workspace %s: %v", got.Successor.ID, x.Workspace, err)
	}
	for _, c := range []struct {
		name string
		task core.Task
	}{{"returned", got.Successor}, {"stored", stored}} {
		if c.task.ID == old.ID || c.task.ID != got.Successor.ID {
			t.Fatalf("%s successor ID = %q, want a new ID", c.name, c.task.ID)
		}
		if c.task.Title != old.Title {
			t.Fatalf("%s successor title = %q, want %q", c.name, c.task.Title, old.Title)
		}
		if !c.task.MergeApproval {
			t.Fatalf("%s successor has its merge gate off, want it on", c.name)
		}
		if c.task.Workspace != x.Workspace {
			t.Fatalf("%s successor workspace = %q, want %q", c.name, c.task.Workspace, x.Workspace)
		}
	}
}

// runRestartBase proves that a successor of a task without a base branch has
// main, that a stated base is copied, and that the retired task keeps its own.
func runRestartBase(t *testing.T, x Fixture) {
	for i, c := range []struct{ base, want string }{{"", "main"}, {"  ", "main"}, {"release", "release"}} {
		old := core.Task{ID: fixtureTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: c.base, Title: "Restart base", Body: "Restart the base branch.", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		old.Branch = "conveyor/task-" + old.ID
		requireOK(t, x.Backend.CreateTask(x.Context, old))
		got, err := taskops.New(x.Backend).StartOver(x.Context, core.TaskStartOverRequest{TaskID: old.ID, RequestID: fmt.Sprintf("restart-base-%d", i), Reason: "Try again"})
		requireOK(t, err)
		stored, err := x.Backend.GetTask(x.Context, got.Successor.ID)
		requireOK(t, err)
		if stored.ID == old.ID || got.Successor.BaseBranch != c.want || stored.BaseBranch != c.want {
			t.Fatalf("base %q: successor base returned %q, stored %q, want %q", c.base, got.Successor.BaseBranch, stored.BaseBranch, c.want)
		}
		retired, err := x.Backend.GetTask(x.Context, old.ID)
		requireOK(t, err)
		if retired.SupersededBy != stored.ID || retired.BaseBranch != c.base {
			t.Fatalf("base %q: the retired task has base %q and successor %q", c.base, retired.BaseBranch, retired.SupersededBy)
		}
	}
}

// runRestartDesignPinTwo proves that a successor keeps the design version that
// the replaced task pinned, not the version that is current at the restart.
func runRestartDesignPinTwo(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-" + fixtureTaskID(), Title: "Restart pin", Category: "Architecture"}, core.SystemDesignVersion{Content: designContent("one"), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version)
	requireOK(t, err)
	advance := func(label string, want int) {
		t.Helper()
		next, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: designContent(label), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, next.Version)
		requireOK(t, err)
		current, err := st.GetSystemDesign(ctx, design.ID)
		requireOK(t, err)
		if current.CurrentVersion != want {
			t.Fatalf("current version of %s = %d, want %d", design.ID, current.CurrentVersion, want)
		}
	}
	requirePin := func(what, taskID string) {
		t.Helper()
		pinned, err := store.TaskContextForTask(ctx, st, taskID)
		requireOK(t, err)
		if len(pinned.Designs) != 1 || pinned.Designs[0].ID != design.ID || pinned.Designs[0].Version != 2 {
			t.Fatalf("%s designs = %+v, want only %s at version 2", what, pinned.Designs, design.ID)
		}
	}
	advance("two", 2)
	old := core.Task{ID: fixtureTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", Title: "Restart pin", Body: "Keep the pinned design.", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	old.Branch = "conveyor/task-" + old.ID
	requireOK(t, st.CreateTaskWithDependenciesAndContext(ctx, old, nil, store.TaskContextInput{DesignIDs: []string{design.ID}}))
	advance("three", 3)
	requirePin("replaced task", old.ID)
	got, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "restart-pin", Reason: "Try again"})
	requireOK(t, err)
	requirePin("successor", got.Successor.ID)
}
