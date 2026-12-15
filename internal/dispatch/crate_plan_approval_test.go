package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type cratePlanDispatch struct {
	ctx   context.Context
	store store.Store
	cfg   *config.Config
	d     *Dispatcher
	crate string
}

func newCratePlanDispatch(t *testing.T) *cratePlanDispatch {
	t.Helper()
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "api", Base: "main"}}}
	st := store.NewMemoryWithConfig(cfg)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID("usr_operator"), Role: core.ActorUser}), "demo")
	crate, err := st.(store.CrateStore).CreateCrate(ctx, store.CrateInput{Name: "Planned crate"})
	if err != nil {
		t.Fatal(err)
	}
	return &cratePlanDispatch{ctx: ctx, store: st, cfg: cfg, d: New(st, cfg, nil), crate: crate.ID}
}

func (f *cratePlanDispatch) task(t *testing.T, id string, seats *int, gated bool) core.Task {
	t.Helper()
	task := core.Task{ID: id, Workspace: "demo", Repo: "api", State: core.TaskRunning, NextStage: core.StageTriage, PolicyVersion: 1, CreatedAt: time.Now(),
		IntakePlan: &core.IntakePlan{Content: planReviewSeatsMarkdown, ReviewSeats: seats}, Crate: &core.TaskCrate{ID: f.crate}}
	if err := f.store.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	if gated {
		if err := f.d.proceedFromTriage(f.ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	return task
}

// queued drains the memory queue.
func (f *cratePlanDispatch) queued() []string {
	ids := []string{}
	for {
		select {
		case item := <-f.d.memoryQueue:
			ids = append(ids, item.TaskID)
		default:
			return ids
		}
	}
}

// TestApproveCratePlanDispatch proves an approval at the plan gate queues the
// task once, an approval before triage finishes queues nothing and triage then
// opens no gate, and a skipped task stays as it was (req-task-plan-state
// AC-1.1, AC-3.6).
func TestApproveCratePlanDispatch(t *testing.T) {
	f := newCratePlanDispatch(t)
	gated := f.task(t, "gated", nil, true)
	early := f.task(t, "early", nil, false)
	f.queued()
	for _, tc := range []struct {
		task     core.Task
		crate    string
		approved bool
		queued   int
	}{
		{gated, "crate-of-another-batch", false, 0},
		{gated, f.crate, true, 1},
		{gated, f.crate, false, 0},
		{early, f.crate, true, 0},
		{early, f.crate, false, 0},
	} {
		approved, err := f.d.ApproveCratePlan(f.ctx, tc.crate, tc.task.ID, "Batch.")
		if queued := f.queued(); err != nil || approved != tc.approved || len(queued) != tc.queued {
			t.Fatalf("%s through %s: approved=%t queued=%v err=%v", tc.task.ID, tc.crate, approved, queued, err)
		}
	}
	current, err := f.store.GetTask(f.ctx, early.ID)
	if err != nil || current.State != core.TaskRunning || current.NextStage != core.StageTriage {
		t.Fatalf("early task=%+v err=%v", current, err)
	}
	if err := f.d.proceedFromTriage(f.ctx, early); err != nil {
		t.Fatal(err)
	}
	if current, err = f.store.GetTask(f.ctx, early.ID); err != nil || current.State != core.TaskQueued || current.NextStage != core.StageImplement || current.GateKind != "" {
		t.Fatalf("after triage task=%+v err=%v", current, err)
	}
}

// TestApproveCratePlanSeatFloor proves the review seat count of an intake plan
// counts toward the seat floor once the batch approves the plan, and not
// before (req-task-plan-state AC-2.7; req-review-gates-evidence AC-2.3,
// AC-2.8).
func TestApproveCratePlanSeatFloor(t *testing.T) {
	f := newCratePlanDispatch(t)
	seats := 3
	task := f.task(t, "seated", &seats, true)
	floor := func() int {
		t.Helper()
		plan, approved, err := f.store.GetApprovedSpecVersion(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var planned *int
		if approved {
			planned = plan.ReviewSeats
		}
		return store.ReviewSeatFloor(store.ReviewSeatMinimum(task.SetupContract, len(f.cfg.Review.Seats)), planned, 0)
	}
	if got := floor(); got != 1 {
		t.Fatalf("floor before the approval = %d, want 1", got)
	}
	if approved, err := f.d.ApproveCratePlan(f.ctx, f.crate, task.ID, ""); err != nil || !approved {
		t.Fatalf("approved=%t err=%v", approved, err)
	}
	if got := floor(); got != seats {
		t.Fatalf("floor after the approval = %d, want %d", got, seats)
	}
}

// TestApproveCratePlanReportsACommittedApproval proves a failure after the
// approval committed still reports the approval, and the task is queued.
func TestApproveCratePlanReportsACommittedApproval(t *testing.T) {
	f := newCratePlanDispatch(t)
	task := f.task(t, "committed", nil, true)
	failure := errors.New("configuration unavailable")
	f.d.ConfigProvider = func(context.Context) (*config.Config, error) { return nil, failure }
	f.queued()
	approved, err := f.d.ApproveCratePlan(f.ctx, f.crate, task.ID, "")
	if !approved || !errors.Is(err, failure) {
		t.Fatalf("approved=%t err=%v, want the committed approval and the failure", approved, err)
	}
	current, getErr := f.store.GetTask(f.ctx, task.ID)
	if getErr != nil || current.PlanState != core.PlanCompleted || current.State != core.TaskQueued || len(f.queued()) != 1 {
		t.Fatalf("task=%+v err=%v", current, getErr)
	}
}

// TestApproveCratePlanMaterializesALegacyVersion proves a legacy materializing
// version at the gate is approved through the path that creates its child
// tasks, and records one intervention.
func TestApproveCratePlanMaterializesALegacyVersion(t *testing.T) {
	f := newCratePlanDispatch(t)
	task := core.Task{ID: "legacy", Workspace: "demo", Repo: "api", State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded, PolicyVersion: 1, CreatedAt: time.Now(), Crate: &core.TaskCrate{ID: f.crate}}
	if err := f.store.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: task.ID, Content: "## Intent\n\nLegacy.\n\n## Non-goals\n\nNone.", LegacyGate: true, AcceptanceCount: 1,
		Acceptance:    core.JSONPayload([]pipeline.AcceptanceCriterion{{ID: "AC-1", Criterion: "Legacy promise completes", Verify: "test"}}),
		Decomposition: core.JSONPayload([]core.BlueprintDecompositionItem{{ID: "SUB-1", Repo: "api", Summary: "Finish the promised child"}})}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(f.store).Perform(f.ctx, task.ID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
		PlanState: &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		if approved, err := f.d.ApproveCratePlan(f.ctx, f.crate, task.ID, "Batch."); err != nil || approved != want {
			t.Fatalf("approved=%t err=%v, want %t", approved, err, want)
		}
	}
	current, err := f.store.GetTask(f.ctx, task.ID)
	if err != nil || len(current.Children) != 1 || current.PlanState != core.PlanCompleted {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	if interventions, err := f.store.ListInterventions(f.ctx, task.ID); err != nil || len(interventions) != 1 || interventions[0].ReasonCode != core.CratePlanApprovalReasonCode || interventions[0].Comment != "Batch." {
		t.Fatalf("interventions=%+v err=%v", interventions, err)
	}
}
