package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// cratePlanBody is every field a batch plan approval answers, on success and
// on failure.
type cratePlanBody struct {
	ApprovedTaskIDs []string `json:"approved_task_ids"`
	SkippedCount    *int     `json:"skipped_count"`
	Error           string   `json:"error"`
	Message         string   `json:"message"`
	TaskID          string   `json:"task_id"`
	RiskWorkOrderID string   `json:"risk_work_order_id"`
	PlanVersion     int      `json:"plan_version"`
}

type cratePlanFixture struct {
	*crateFixture
	operator string
	filed    int
}

func newCratePlanFixture(t *testing.T) *cratePlanFixture {
	t.Helper()
	f := &cratePlanFixture{crateFixture: newCrateFixture(t), operator: humanIntakeToken(core.WorkspaceRoleOperator)}
	f.server.OnApproveCratePlan = dispatch.New(f.store, &config.Config{Workspace: "alpha", Repos: f.cfg.Repos}, nil).ApproveCratePlan
	return f
}

// plannedTask files a task with an unapproved inline plan, one second after
// the task before it. gated takes it through triage to the plan gate.
func (f *cratePlanFixture) plannedTask(t *testing.T, crateID string, gated bool, mode riskpolicy.Mode) core.Task {
	t.Helper()
	f.filed++
	task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: "api", Title: "Planned task", Body: "Planned task.", State: core.TaskQueued, NextStage: core.StageTriage,
		CreatedAt: time.Now().UTC().Add(time.Duration(f.filed) * time.Second), PolicyVersion: 1, IntakePlan: &core.IntakePlan{Content: intakeTestPlan}, Crate: &core.TaskCrate{ID: crateID}}
	task.Branch = "conveyor/task-" + task.ID
	if mode != "" {
		task.SetupContract.Risk = &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
	}
	if err := f.store.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	if gated {
		for _, command := range []taskops.Command{{Kind: core.TaskDispatchStart}, {Kind: core.TaskStageAdvance, ProjectStages: true, TriageProceed: true}} {
			if _, err := taskops.New(f.store).Perform(f.ctx, task.ID, command); err != nil {
				t.Fatal(err)
			}
		}
	}
	return task
}

func (f *cratePlanFixture) approvePlans(t *testing.T, token, crateID string, body any) (int, cratePlanBody, string) {
	t.Helper()
	status, raw := f.do(t, token, http.MethodPost, "/v1/crates/"+crateID+"/approve-plans", body)
	var decoded cratePlanBody
	_ = json.Unmarshal(raw, &decoded)
	return status, decoded, string(raw)
}

func (f *cratePlanFixture) requireTask(t *testing.T, label, id string, state core.TaskState, next core.Stage, plan core.PlanState) {
	t.Helper()
	task, err := f.store.GetTask(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != state || task.NextStage != next || task.PlanState != plan {
		t.Fatalf("%s is %s/%s plan %s, want %s/%s plan %s", label, task.State, task.NextStage, task.PlanState, state, next, plan)
	}
}

// TestCrateApprovePlans proves the batch approves each member that awaits plan
// approval, at the gate and before triage finishes, in creation order, records
// the person and the reason on each, starts no work, leaves every other task
// alone, and approves nothing twice (req-task-plan-state AC-3.6).
func TestCrateApprovePlans(t *testing.T) {
	f := newCratePlanFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Planned crate"})
	other := f.createCrate(t, f.editor, map[string]any{"name": "Other crate"})
	gated := f.plannedTask(t, crate.ID, true, "")
	unplanned := f.task(t, crate.ID)
	queued := f.plannedTask(t, crate.ID, false, "")
	outside := f.plannedTask(t, other.ID, true, "")
	notified := f.notified.Load()

	status, body, raw := f.approvePlans(t, f.operator, crate.ID, map[string]any{"reason": "  Reviewed together.  "})
	if status != http.StatusOK || !reflect.DeepEqual(body.ApprovedTaskIDs, []string{gated.ID, queued.ID}) || body.SkippedCount == nil || *body.SkippedCount != 1 || body.Error != "" {
		t.Fatalf("status=%d body=%s", status, raw)
	}
	f.requireTask(t, "the gated member", gated.ID, core.TaskQueued, core.StageImplement, core.PlanCompleted)
	f.requireTask(t, "the queued member", queued.ID, core.TaskQueued, core.StageTriage, core.PlanCompleted)
	f.requireTask(t, "the member with no plan", unplanned.ID, core.TaskQueued, core.StageImplement, core.PlanNotRequired)
	f.requireTask(t, "the task of another crate", outside.ID, core.TaskAwaiting, "", core.PlanAwaitingApproval)
	if f.notified.Load() != notified {
		t.Fatal("the batch sent a task to triage again")
	}
	for _, id := range []string{gated.ID, queued.ID} {
		interventions, err := f.store.ListInterventions(f.ctx, id)
		if err != nil || len(interventions) != 1 {
			t.Fatalf("interventions of %s = %+v err=%v", id, interventions, err)
		}
		got := interventions[0]
		if got.Action != core.InterventionApprove || got.ReasonCode != core.CratePlanApprovalReasonCode || got.Comment != "Reviewed together." || got.ActorID != store.UserActorID(intakeOwner(core.WorkspaceRoleOperator)) || got.ActorRole != core.ActorUser {
			t.Fatalf("intervention of %s = %+v", id, got)
		}
		if orders, err := f.store.ListTaskWorkOrders(f.ctx, id); err != nil || len(orders) != 0 {
			t.Fatalf("the batch created work orders %+v err=%v", orders, err)
		}
	}

	before := f.recorded(t)
	for _, repeat := range []any{nil, "", map[string]any{}} {
		status, body, raw = f.approvePlans(t, f.operator, crate.ID, repeat)
		if status != http.StatusOK || len(body.ApprovedTaskIDs) != 0 || !strings.Contains(raw, `"approved_task_ids":[]`) || body.SkippedCount == nil || *body.SkippedCount != 3 {
			t.Fatalf("repeat: status=%d body=%s", status, raw)
		}
	}
	if f.recorded(t) != before {
		t.Fatal("a repeat recorded something")
	}
	// The read selects members of a closed crate too, and the batch changes no
	// crate.
	if status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+other.ID, map[string]any{"state": "closed"}); status != http.StatusOK {
		t.Fatalf("close: %d %s", status, raw)
	}
	if status, body, raw = f.approvePlans(t, f.operator, other.ID, nil); status != http.StatusOK || !reflect.DeepEqual(body.ApprovedTaskIDs, []string{outside.ID}) {
		t.Fatalf("closed crate: status=%d body=%s", status, raw)
	}
	if row := f.crateRow(t, other.ID); row.State != store.CrateClosed {
		t.Fatalf("the batch changed the crate: %+v", row)
	}
}

// TestCrateApprovePlansStopsAtAnOpenRiskOrder proves an enforce refusal after
// an earlier approval answers the refusal's own status, code, and order beside
// the committed IDs and the skip count, changes nothing on the refused member
// or after it, and lets a later call finish. Under record nothing waits
// (req-task-plan-state AC-3.6; req-risk-based-review AC-1.6, AC-4.8).
func TestCrateApprovePlansStopsAtAnOpenRiskOrder(t *testing.T) {
	for _, gated := range []bool{true, false} {
		t.Run(fmt.Sprintf("gated=%t", gated), func(t *testing.T) {
			f := newCratePlanFixture(t)
			crate := f.createCrate(t, f.editor, map[string]any{"name": "Risky crate"})
			recorded := f.plannedTask(t, crate.ID, gated, riskpolicy.ModeRecord)
			f.task(t, crate.ID)
			waiting := f.plannedTask(t, crate.ID, gated, riskpolicy.ModeEnforce)
			last := f.plannedTask(t, crate.ID, gated, "")
			orders := planRiskOrders(t, f.store, f.ctx, waiting.ID)
			if len(orders) != 1 {
				t.Fatalf("risk orders=%+v", orders)
			}
			eventsOf := func(id string) int {
				events, err := f.store.ListEvents(f.ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return len(events)
			}
			before := [2]int{eventsOf(waiting.ID), eventsOf(last.ID)}
			status, body, raw := f.approvePlans(t, f.operator, crate.ID, nil)
			if status != http.StatusConflict || body.Error != store.PlanRiskRatingOpenCode || body.Message == "" || body.RiskWorkOrderID != orders[0].Order.ID || body.PlanVersion != 1 || body.TaskID != waiting.ID ||
				!reflect.DeepEqual(body.ApprovedTaskIDs, []string{recorded.ID}) || body.SkippedCount == nil || *body.SkippedCount != 1 {
				t.Fatalf("status=%d body=%s", status, raw)
			}
			if after := [2]int{eventsOf(waiting.ID), eventsOf(last.ID)}; after != before {
				t.Fatalf("the refused batch appended events: %v -> %v", before, after)
			}
			for _, id := range []string{waiting.ID, last.ID} {
				task, err := f.store.GetTask(f.ctx, id)
				if err != nil || task.PlanState != core.PlanAwaitingApproval {
					t.Fatalf("task %s = %+v err=%v", id, task, err)
				}
			}
			if _, err := taskops.ExecuteWorkOrder(f.ctx, f.store, waiting.ID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				order, _, cancelErr := f.store.CancelRiskOrderCommand(f.ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: orders[0].Order.ID, Reason: "operator ended the wait"})
				return order, cancelErr
			}); err != nil {
				t.Fatal(err)
			}
			status, body, raw = f.approvePlans(t, f.operator, crate.ID, nil)
			if status != http.StatusOK || !reflect.DeepEqual(body.ApprovedTaskIDs, []string{waiting.ID, last.ID}) || *body.SkippedCount != 2 {
				t.Fatalf("after the wait: status=%d body=%s", status, raw)
			}
		})
	}
}

// TestCrateApprovePlansRefusals proves the route needs operate_gates in the
// crate's workspace, hides a foreign crate, and records nothing for a request
// it refuses (req-task-plan-state AC-3.6; component-crates invariant 3).
func TestCrateApprovePlansRefusals(t *testing.T) {
	f := newCratePlanFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Guarded crate"})
	f.plannedTask(t, crate.ID, true, "")
	// The maintainer keeps create_tasks and every other capability here.
	f.server.Memberships = withheldCapability{f.members, intakeOwner(core.WorkspaceRoleMaintainer), core.CapabilityOperateGates}
	before := f.recorded(t)
	for name, tc := range map[string]struct {
		token, crate string
		body         any
		status       int
		code         string
	}{
		"create_tasks alone": {f.editor, crate.ID, nil, http.StatusNotFound, "workspace_not_found"},
		"a viewer":           {f.viewer, crate.ID, nil, http.StatusNotFound, "workspace_not_found"},
		"another workspace":  {f.foreign, crate.ID, nil, http.StatusNotFound, "crate_not_found"},
		"no membership":      {"pat-unbound", crate.ID, nil, http.StatusNotFound, ""},
		"no credential":      {"", crate.ID, nil, http.StatusUnauthorized, ""},
		"a missing crate":    {f.operator, "crate-261215-ffffff", nil, http.StatusNotFound, "crate_not_found"},
		"a malformed body":   {f.operator, crate.ID, "{", http.StatusBadRequest, ""},
		"a numeric reason":   {f.operator, crate.ID, map[string]any{"reason": 7}, http.StatusBadRequest, ""},
	} {
		status, body, raw := f.approvePlans(t, tc.token, tc.crate, tc.body)
		if status != tc.status || (tc.code != "" && body.Error != tc.code) || body.ApprovedTaskIDs != nil {
			t.Fatalf("%s: status=%d body=%s", name, status, raw)
		}
	}
	f.server.OnApproveCratePlan = nil
	if status, _, raw := f.approvePlans(t, f.operator, crate.ID, nil); status != http.StatusNotImplemented {
		t.Fatalf("unconfigured: status=%d body=%s", status, raw)
	}
	if f.recorded(t) != before {
		t.Fatal("a refused batch recorded something")
	}
}

// TestCrateApprovePlansPartialFailure proves every failure keeps the approvals
// that committed, counts a failed task whose own approval committed exactly
// once, answers the failure's status and code, and never shows the text of a
// store failure (req-task-plan-state AC-3.6; DEC-105(1)).
func TestCrateApprovePlansPartialFailure(t *testing.T) {
	const secretText = "driver detail fixture"
	for name, tc := range map[string]struct {
		committed bool
		err       error
		status    int
		code      string
	}{
		"a store failure before the commit":  {false, errors.New(secretText), http.StatusInternalServerError, "internal_error"},
		"a later step after the commit":      {true, errors.New(secretText), http.StatusInternalServerError, "internal_error"},
		"a retryable conflict":               {false, fmt.Errorf("%w: "+secretText, store.ErrRetryable), http.StatusInternalServerError, "internal_error"},
		"a task that no longer exists":       {false, fmt.Errorf("task x: %w", store.ErrNotFound), http.StatusNotFound, "task_not_found"},
		"a refused transition":               {false, &core.ErrInvalidTransition{Space: core.TaskLifecycle, From: "merged", Command: "x"}, http.StatusConflict, "plan_approval_refused"},
		"an open risk order after a success": {false, &store.PlanRiskRatingOpenError{TaskID: "x", PlanVersion: 1, WorkOrderID: "x-risk-1"}, http.StatusConflict, store.PlanRiskRatingOpenCode},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(previous) })
			f := newCratePlanFixture(t)
			crate := f.createCrate(t, f.editor, map[string]any{"name": "Failing crate"})
			first := f.plannedTask(t, crate.ID, true, "")
			failing := f.plannedTask(t, crate.ID, true, "")
			f.plannedTask(t, crate.ID, true, "")
			approve := f.server.OnApproveCratePlan
			calls := 0
			f.server.OnApproveCratePlan = func(ctx context.Context, crateID, taskID, reason string) (bool, error) {
				calls++
				if taskID == failing.ID {
					return tc.committed, tc.err
				}
				return approve(ctx, crateID, taskID, reason)
			}
			status, body, raw := f.approvePlans(t, f.operator, crate.ID, nil)
			want := []string{first.ID}
			if tc.committed {
				want = append(want, failing.ID)
			}
			if status != tc.status || body.Error != tc.code || body.Message == "" || body.TaskID != failing.ID || !reflect.DeepEqual(body.ApprovedTaskIDs, want) || body.SkippedCount == nil || *body.SkippedCount != 0 {
				t.Fatalf("status=%d body=%s, want %d %s with %v", status, raw, tc.status, tc.code, want)
			}
			if calls != 2 || strings.Contains(raw, secretText) {
				t.Fatalf("calls=%d body=%s", calls, raw)
			}
			if tc.status == http.StatusInternalServerError && !strings.Contains(logged.String(), secretText) {
				t.Fatalf("the cause was not logged: %s", logged.String())
			}
		})
	}
}

// TestCrateApprovePlansLegacyPublicationFailure proves the batch names a
// legacy member once when the publication after its commit fails, and that a
// second call finishes the rest and creates nothing again
// (req-task-plan-state AC-3.6).
func TestCrateApprovePlansLegacyPublicationFailure(t *testing.T) {
	f := newCratePlanFixture(t)
	st := store.NewMemoryWithConfig(&config.Config{Workspace: "alpha", Repos: f.cfg.Repos})
	f.store, f.server.Store = st, st
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Legacy crate"})
	created := time.Now().UTC().Add(-time.Hour)
	legacy := core.Task{ID: "legacy-member", Workspace: "alpha", Repo: "api", Title: "Legacy", Body: "Legacy.", State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded,
		PolicyVersion: 1, CreatedAt: created, Crate: &core.TaskCrate{ID: crate.ID}}
	if err := f.store.CreateTask(f.ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: legacy.ID, Content: "## Intent\n\nLegacy.", LegacyGate: true, Acceptance: []byte(`[]`),
		Decomposition: core.JSONPayload([]core.BlueprintDecompositionItem{{ID: "SUB-1", Repo: "api", Summary: "Finish the child"}})}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(f.store).Perform(f.ctx, legacy.ID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
		PlanState: &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}}); err != nil {
		t.Fatal(err)
	}
	last := f.plannedTask(t, crate.ID, true, "")
	dispatcher := dispatch.New(f.store, &config.Config{Workspace: "alpha", Repos: f.cfg.Repos}, nil)
	dispatcher.ConfigProvider = func(context.Context) (*config.Config, error) { return nil, errors.New("configuration unavailable") }
	f.server.OnApproveCratePlan = dispatcher.ApproveCratePlan

	status, body, raw := f.approvePlans(t, f.operator, crate.ID, nil)
	if status != http.StatusInternalServerError || body.TaskID != legacy.ID || !reflect.DeepEqual(body.ApprovedTaskIDs, []string{legacy.ID}) {
		t.Fatalf("status=%d body=%s", status, raw)
	}
	f.requireTask(t, "the legacy member", legacy.ID, core.TaskQueued, core.StageImplement, core.PlanCompleted)
	dispatcher.ConfigProvider = nil
	status, body, raw = f.approvePlans(t, f.operator, crate.ID, nil)
	if status != http.StatusOK || !reflect.DeepEqual(body.ApprovedTaskIDs, []string{last.ID}) || *body.SkippedCount != 1 {
		t.Fatalf("retry: status=%d body=%s", status, raw)
	}
	parent, err := f.store.GetTask(f.ctx, legacy.ID)
	if err != nil || len(parent.Children) != 1 {
		t.Fatalf("parent=%+v err=%v", parent, err)
	}
}
