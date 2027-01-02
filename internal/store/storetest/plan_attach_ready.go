package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

const planAttachReadyPlan = "## What changes\nThe plan is replaced in one step.\n\n## Approach\nAttach it ready."

// RunPlanAttachReadyConformance proves on every backend that a person's one
// attach act adds or replaces a plan: a ready plan is approved at once, with
// its base commit and review seat count, under the person's approval record,
// and routes the task to implement; a paused plan waits at the plan approval
// gate with its own risk order. The act refuses a task whose implement work
// was ever claimed, even after the claim was released, and a closed task. A
// retry returns its first result and a changed request under the same ID
// writes nothing.
func RunPlanAttachReadyConformance(t *testing.T, x Fixture) {
	st := x.Backend
	credential := core.AuthenticatedCredential{ID: "pat_plan_attach_ready", OwnerUserID: "usr_plan_attach_ready", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	person := store.Actor{ID: store.UserActorID(credential.OwnerUserID), Role: core.ActorUser}
	ctx := store.WithActor(store.WithCredential(x.Context, credential), person)
	repo := "conveyor"
	if x.Config != nil && len(x.Config.Repos) > 0 {
		repo = x.Config.Repos[0].Name
	}
	base := "0123456789abcdef0123456789abcdef01234567"
	newTask := func(t *testing.T, state core.TaskState, next core.Stage, plan core.PlanState) string {
		t.Helper()
		id := core.NewTaskID()
		requireOK(t, st.CreateTask(x.Context, core.Task{ID: id, Workspace: x.Workspace, Source: "api", Repo: repo, Title: id, Body: "Plan attach " + id,
			BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, NextStage: next, PlanState: plan, PolicyVersion: 1,
			CreatedAt:     time.Now().UTC().Truncate(time.Microsecond),
			SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}}))
		return id
	}
	newOrder := func(t *testing.T, taskID string, stage core.Stage, n int) string {
		t.Helper()
		id, now := taskID+"-"+string(stage)+"-"+string(rune('0'+n)), time.Now().UTC().Truncate(time.Microsecond)
		requireOK(t, st.CreateJob(x.Context, core.Job{ID: id, TaskID: taskID, Stage: stage, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(x.Context, st, core.WorkOrder{ID: id, TaskID: taskID, JobID: id, Stage: stage, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}))
		return id
	}
	attach := func(ctx context.Context, request store.AttachPlanRequest) (store.AttachPlanResult, error) {
		if request.Reason == "" {
			request.Reason = "replace the plan"
		}
		if request.Plan == "" {
			request.Plan = planAttachReadyPlan
		}
		return taskops.ExecuteSetupChange(ctx, st, request.TaskID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return st.AttachTaskPlanCommand(ctx, lease, request)
		})
	}
	versions := func(t *testing.T, taskID string) int {
		t.Helper()
		latest, found, err := st.GetLatestSpecVersion(x.Context, taskID)
		requireOK(t, err)
		if !found {
			return 0
		}
		return latest.Version
	}
	openPlanRiskOrders := func(t *testing.T, taskID string) []int {
		t.Helper()
		orders, err := st.ListTaskRiskOrders(x.Context, taskID)
		requireOK(t, err)
		open := []int{}
		for _, order := range orders {
			if order.Subject.PlanVersion > 0 && order.Open() {
				open = append(open, order.Subject.PlanVersion)
			}
		}
		return open
	}
	requireOrder := func(t *testing.T, id string, state core.WorkOrderState) {
		t.Helper()
		order, err := st.GetWorkOrder(x.Context, id)
		requireOK(t, err)
		if order.State != state {
			t.Fatalf("order %s = %s, want %s", id, order.State, state)
		}
	}
	requireReady := func(t *testing.T, taskID string, result store.AttachPlanResult, seats *int) {
		t.Helper()
		task, err := st.GetTask(x.Context, taskID)
		requireOK(t, err)
		if task.PlanState != core.PlanCompleted || task.NextStage != core.StageImplement || task.State == core.TaskAwaiting || result.Task.PlanState != core.PlanCompleted {
			t.Fatalf("task = %s/%s plan %s, result plan %s; want implement next with planning completed", task.State, task.NextStage, task.PlanState, result.Task.PlanState)
		}
		approved, found, err := st.GetApprovedSpecVersion(x.Context, taskID)
		requireOK(t, err)
		if !found || approved.Version != result.PlanVersion || !approved.Approved || approved.ApprovedAt.IsZero() || approved.Origin != core.PlanOriginOperator ||
			approved.Content != planAttachReadyPlan || approved.BaseCommit == nil || *approved.BaseCommit != base || !sameSeats(approved.ReviewSeats, seats) {
			t.Fatalf("approved version = %+v found %t, want version %d approved with base %s and seats %v", approved, found, result.PlanVersion, base, seats)
		}
		interventions, err := st.ListInterventions(x.Context, taskID)
		requireOK(t, err)
		approvals := 0
		for _, intervention := range interventions {
			if intervention.Action == core.InterventionApprove && intervention.ReasonCode == core.AttachedPlanApprovalReasonCode {
				approvals++
				if intervention.ActorID != person.ID || intervention.ActorRole != core.ActorUser {
					t.Fatalf("approval by %s/%s, want the person %s", intervention.ActorID, intervention.ActorRole, person.ID)
				}
			}
		}
		if approvals != 1 {
			t.Fatalf("attached plan approvals = %d in %+v, want 1", approvals, interventions)
		}
	}
	seats := func(n int) *int { return &n }

	t.Run("ReadyFromPlanningNeeded", func(t *testing.T) {
		id := newTask(t, core.TaskQueued, core.StageSpec, core.PlanNeeded)
		spec := newOrder(t, id, core.StageSpec, 1)
		result, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "ready-" + id, BaseCommit: base, ReviewSeats: seats(3)})
		requireOK(t, err)
		requireReady(t, id, result, seats(3))
		requireOrder(t, spec, core.WorkOrderCancelled)
		if open := openPlanRiskOrders(t, id); len(open) != 0 {
			t.Fatalf("a ready plan opened plan risk orders %v", open)
		}
		again, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "ready-" + id, BaseCommit: base, ReviewSeats: seats(3)})
		requireOK(t, err)
		if again.PlanVersion != result.PlanVersion || versions(t, id) != result.PlanVersion {
			t.Fatalf("retry version %d, latest %d, want the first result %d", again.PlanVersion, versions(t, id), result.PlanVersion)
		}
		requireReady(t, id, again, seats(3))
		if _, err = attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "ready-" + id, BaseCommit: base, Pause: true}); !errors.Is(err, store.ErrSetupChangeConflict) {
			t.Fatalf("changed request under the same ID err = %v, want a conflict", err)
		}
		if versions(t, id) != result.PlanVersion {
			t.Fatalf("a refused retry wrote plan version %d", versions(t, id))
		}
	})

	t.Run("ReadyReplacesCompleted", func(t *testing.T) {
		id := newTask(t, core.TaskQueued, core.StageImplement, core.PlanCompleted)
		implement := newOrder(t, id, core.StageImplement, 1)
		first, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "first-" + id, BaseCommit: base})
		requireOK(t, err)
		requireOrder(t, implement, core.WorkOrderCancelled)
		second, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "second-" + id, BaseCommit: base, ReviewSeats: seats(2)})
		requireOK(t, err)
		if second.PlanVersion != first.PlanVersion+1 {
			t.Fatalf("replacement version %d after %d", second.PlanVersion, first.PlanVersion)
		}
		task, err := st.GetTask(x.Context, id)
		requireOK(t, err)
		if task.PlanState != core.PlanCompleted || task.NextStage != core.StageImplement {
			t.Fatalf("task = %s/%s plan %s", task.State, task.NextStage, task.PlanState)
		}
		approved, _, err := st.GetApprovedSpecVersion(x.Context, id)
		requireOK(t, err)
		if approved.Version != second.PlanVersion || !sameSeats(approved.ReviewSeats, seats(2)) {
			t.Fatalf("delivered plan version %d seats %v, want the replacement %d with 2 seats", approved.Version, approved.ReviewSeats, second.PlanVersion)
		}
	})

	t.Run("PauseThenReplaceWaitingThenReady", func(t *testing.T) {
		id := newTask(t, core.TaskQueued, core.StageImplement, core.PlanCompleted)
		paused, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "pause-" + id, Pause: true})
		requireOK(t, err)
		task, err := st.GetTask(x.Context, id)
		requireOK(t, err)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval || task.PlanState != core.PlanAwaitingApproval {
			t.Fatalf("paused task = %s/%s plan %s, want the plan approval gate", task.State, task.GateKind, task.PlanState)
		}
		if open := openPlanRiskOrders(t, id); len(open) != 1 || open[0] != paused.PlanVersion {
			t.Fatalf("open plan risk orders %v, want one for version %d", open, paused.PlanVersion)
		}
		waiting, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "waiting-" + id, Pause: true})
		requireOK(t, err)
		task, err = st.GetTask(x.Context, id)
		requireOK(t, err)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval || task.PlanState != core.PlanAwaitingApproval {
			t.Fatalf("task after a waiting replacement = %s/%s plan %s", task.State, task.GateKind, task.PlanState)
		}
		if open := openPlanRiskOrders(t, id); len(open) != 1 || open[0] != waiting.PlanVersion {
			t.Fatalf("open plan risk orders %v, want one for the replacement %d", open, waiting.PlanVersion)
		}
		ready, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "ready-" + id, BaseCommit: base})
		requireOK(t, err)
		requireReady(t, id, ready, nil)
		if open := openPlanRiskOrders(t, id); len(open) != 0 {
			t.Fatalf("open plan risk orders %v after a ready replacement, want none", open)
		}
	})

	t.Run("RefusedAfterAReleasedClaim", func(t *testing.T) {
		id := newTask(t, core.TaskQueued, core.StageImplement, core.PlanNotRequired)
		implement := newOrder(t, id, core.StageImplement, 1)
		claimed, err := ClaimWorkOrder(x.Context, st, implement, core.WorkOrderClaim{ClaimantID: "run:plan-attach", SessionID: "session-" + implement, ClientToken: "token-" + implement,
			Agent: "claude-code", Model: "plan-attach-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		if _, err = attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "claimed-" + id}); !errors.Is(err, store.ErrSetupChangeConflict) {
			t.Fatalf("attach during a claim err = %v, want a conflict", err)
		}
		_, err = ReleaseWorkerClaim(x.Context, st, claimed.ID, "", core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "plan attach release",
			Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
		for _, pause := range []bool{false, true} {
			if _, err = attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: core.NewTaskID(), Pause: pause}); !errors.Is(err, store.ErrSetupChangeConflict) {
				t.Fatalf("attach after a released claim (pause %t) err = %v, want a conflict", pause, err)
			}
		}
		if versions(t, id) != 0 {
			t.Fatalf("a refused attach wrote plan version %d", versions(t, id))
		}
	})

	t.Run("RefusedOnAClosedTask", func(t *testing.T) {
		id := newTask(t, core.TaskClosed, core.StageImplement, core.PlanNotRequired)
		if _, err := attach(ctx, store.AttachPlanRequest{TaskID: id, RequestID: "closed-" + id}); !errors.Is(err, store.ErrSetupChangeConflict) {
			t.Fatalf("attach on a closed task err = %v, want a conflict", err)
		}
		if versions(t, id) != 0 {
			t.Fatalf("a refused attach wrote plan version %d", versions(t, id))
		}
	})
}

func sameSeats(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
