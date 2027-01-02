package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// gateDenyingMemberships answers operate_gates for one person as missing, or
// as a failed lookup, and passes every other check through.
type gateDenyingMemberships struct {
	store.MembershipStore
	userID string
	fail   bool
}

func (g gateDenyingMemberships) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	if capability == core.CapabilityOperateGates && userID == g.userID {
		if g.fail {
			return false, errors.New("membership lookup failed")
		}
		return false, nil
	}
	return g.MembershipStore.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
}

// TestSuppliedPlanStartsReadyForGateDeciders covers intake of a supplied plan
// over REST and MCP: a person who may decide gates outside a work-order claim
// gets planning completed with their approval recorded, unless they ask for a
// pause; a filer without gate permission, and any request that names a claim,
// gets a waiting plan; an explicit approval from either is refused with
// nothing recorded; a failed permission lookup records nothing; and a retry
// compares the stated choice, not today's permission.
func TestSuppliedPlanStartsReadyForGateDeciders(t *testing.T) {
	f := newSessionIntakeFixture(t)
	operator := humanIntakeToken(core.WorkspaceRoleOperator)
	maintainer := humanIntakeToken(core.WorkspaceRoleMaintainer)
	ctx := store.WithWorkspace(t.Context(), "alpha")
	requireApprovals := func(t *testing.T, label, taskID string, want int) {
		t.Helper()
		acts, err := f.store.ListInterventions(ctx, taskID)
		if err != nil || len(acts) != want {
			t.Fatalf("%s: approvals %+v err=%v, want %d", label, acts, err, want)
		}
	}
	post := func(t *testing.T, token string, fields map[string]any, header string) restIntakeResult {
		t.Helper()
		body, err := json.Marshal(intakeFields(fields))
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks?workspace_id=alpha", bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		if header != "" {
			request.Header.Set("X-Conveyor-Client-Token", header)
		}
		return f.serveIntake(t, request)
	}

	for _, tc := range []struct {
		name   string
		token  string
		fields map[string]any
		header string
		want   core.PlanState
	}{
		{"an operator's plan", operator, map[string]any{"plan": intakeTestPlan}, "", core.PlanCompleted},
		{"an operator's plan with pause_plan false", operator, map[string]any{"plan": intakeTestPlan, "pause_plan": false}, "", core.PlanCompleted},
		{"an operator's paused plan", operator, map[string]any{"plan": intakeTestPlan, "pause_plan": true}, "", core.PlanAwaitingApproval},
		{"an operator's plan with approval false", operator, map[string]any{"plan": intakeTestPlan, "plan_approved": false}, "", core.PlanAwaitingApproval},
		{"a plan with a client token", operator, map[string]any{"plan": intakeTestPlan}, "token", core.PlanAwaitingApproval},
		{"a plan naming a session", operator, map[string]any{"plan": intakeTestPlan, "session_id": "session-1"}, "", core.PlanAwaitingApproval},
		{"a plan naming a work order", operator, map[string]any{"plan": intakeTestPlan, "work_order_id": "order-1"}, "", core.PlanAwaitingApproval},
	} {
		filed := post(t, tc.token, tc.fields, tc.header)
		if filed.status != http.StatusCreated || filed.task.PlanState != tc.want {
			t.Fatalf("%s: status=%d body=%s, want %s", tc.name, filed.status, filed.body, tc.want)
		}
		approvals := 0
		if tc.want == core.PlanCompleted {
			approvals = 1
		}
		requireApprovals(t, tc.name, filed.task.ID, approvals)
	}

	for name, tc := range map[string]struct {
		fields map[string]any
		header string
		status int
		code   string
	}{
		"pause_plan without a plan":      {map[string]any{"pause_plan": true}, "", http.StatusBadRequest, invalidPlanIntake},
		"pause_plan null":                {map[string]any{"plan": intakeTestPlan, "pause_plan": nil}, "", http.StatusBadRequest, invalidPlanIntake},
		"pause_plan text":                {map[string]any{"plan": intakeTestPlan, "pause_plan": "yes"}, "", http.StatusBadRequest, invalidPlanIntake},
		"pause and approval":             {map[string]any{"plan": intakeTestPlan, "pause_plan": true, "plan_approved": true}, "", http.StatusBadRequest, invalidPlanIntake},
		"no pause and no approval":       {map[string]any{"plan": intakeTestPlan, "pause_plan": false, "plan_approved": false}, "", http.StatusBadRequest, invalidPlanIntake},
		"approval with a client token":   {map[string]any{"plan": intakeTestPlan, "plan_approved": true}, "token", http.StatusForbidden, planActPersonRequired},
		"approval naming a work order":   {map[string]any{"plan": intakeTestPlan, "plan_approved": true, "work_order_id": "o-1"}, "", http.StatusForbidden, planActPersonRequired},
		"approval naming a client token": {map[string]any{"plan": intakeTestPlan, "plan_approved": true, "client_token": "t"}, "", http.StatusForbidden, planActPersonRequired},
	} {
		tasks := f.taskCount(t)
		refused := post(t, operator, tc.fields, tc.header)
		if refused.status != tc.status || !strings.Contains(refused.body, tc.code) {
			t.Fatalf("%s: status=%d body=%s, want %d %s", name, refused.status, refused.body, tc.status, tc.code)
		}
		if f.taskCount(t) != tasks {
			t.Fatalf("%s recorded a task", name)
		}
	}

	// A filer without gate permission gets a waiting plan and no approval,
	// and an explicit approval from them is refused.
	original := f.server.Memberships
	f.server.Memberships = gateDenyingMemberships{MembershipStore: original, userID: intakeOwner(core.WorkspaceRoleMaintainer)}
	waiting := post(t, maintainer, map[string]any{"plan": intakeTestPlan}, "")
	if waiting.status != http.StatusCreated || waiting.task.PlanState != core.PlanAwaitingApproval {
		t.Fatalf("a filer without gate permission: status=%d body=%s", waiting.status, waiting.body)
	}
	requireApprovals(t, "a filer without gate permission", waiting.task.ID, 0)
	if refused := post(t, maintainer, map[string]any{"plan": intakeTestPlan, "plan_approved": true}, ""); refused.status != http.StatusForbidden || !strings.Contains(refused.body, planApprovalForbidden) {
		t.Fatalf("an approval without gate permission: status=%d body=%s", refused.status, refused.body)
	}
	mcpWaiting := f.callMCP(t, maintainer, "create_task", intakeArgs("ready-mcp-denied", map[string]any{"plan": intakeTestPlan}))
	if mcpWaiting.errText != "" || mcpWaiting.task.PlanState != core.PlanAwaitingApproval {
		t.Fatalf("MCP filer without gate permission: err=%q task=%+v", mcpWaiting.errText, mcpWaiting.task)
	}
	// A failed permission lookup records nothing.
	f.server.Memberships = gateDenyingMemberships{MembershipStore: original, userID: intakeOwner(core.WorkspaceRoleMaintainer), fail: true}
	tasks := f.taskCount(t)
	if failed := post(t, maintainer, map[string]any{"plan": intakeTestPlan}, ""); failed.status < 500 {
		t.Fatalf("a failed permission lookup: status=%d body=%s", failed.status, failed.body)
	}
	if f.taskCount(t) != tasks {
		t.Fatal("a failed permission lookup recorded a task")
	}
	f.server.Memberships = original

	// MCP: an operator's plan starts ready, pause_plan keeps it waiting, and
	// a call naming a claim waits.
	for _, tc := range []struct {
		key   string
		extra map[string]any
		want  core.PlanState
	}{
		{"ready-mcp", map[string]any{"plan": intakeTestPlan}, core.PlanCompleted},
		{"ready-mcp-paused", map[string]any{"plan": intakeTestPlan, "pause_plan": true}, core.PlanAwaitingApproval},
		{"ready-mcp-claim", map[string]any{"plan": intakeTestPlan, "session_id": "session-1"}, core.PlanAwaitingApproval},
	} {
		result := f.callMCP(t, operator, "create_task", intakeArgs(tc.key, tc.extra))
		if result.errText != "" || result.task.PlanState != tc.want {
			t.Fatalf("%s: err=%q task=%+v, want %s", tc.key, result.errText, result.task, tc.want)
		}
	}
	if refused := f.callMCP(t, operator, "create_task", intakeArgs("ready-mcp-bad-pause", map[string]any{"plan": intakeTestPlan, "pause_plan": "yes"})); !strings.Contains(refused.errText, invalidPlanIntake) {
		t.Fatalf("MCP mistyped pause_plan: err=%q", refused.errText)
	}

	// A retry compares the stated choice. After the operator loses gate
	// permission, the same request still returns the ready task, and a
	// request that now asks for a pause under the same key is refused.
	f.server.Memberships = gateDenyingMemberships{MembershipStore: original, userID: intakeOwner(core.WorkspaceRoleOperator)}
	again := f.callMCP(t, operator, "create_task", intakeArgs("ready-mcp", map[string]any{"plan": intakeTestPlan}))
	if again.errText != "" || again.created || again.task.PlanState != core.PlanCompleted {
		t.Fatalf("retry after a permission change: err=%q created=%t task=%+v", again.errText, again.created, again.task)
	}
	if changed := f.callMCP(t, operator, "create_task", intakeArgs("ready-mcp", map[string]any{"plan": intakeTestPlan, "pause_plan": true})); changed.errText == "" {
		t.Fatalf("a changed choice under the same key was accepted: %+v", changed.task)
	}
	f.server.Memberships = original
}

// TestAttachTaskPlanTool covers the MCP attach_task_plan tool: it starts a
// plan ready, keeps a paused one waiting, carries the review seat count, and
// refuses a call that names a work-order claim or an unknown argument with
// nothing recorded.
func TestAttachTaskPlanTool(t *testing.T) {
	f := newSessionIntakeFixture(t)
	operator := humanIntakeToken(core.WorkspaceRoleOperator)
	ctx := store.WithWorkspace(t.Context(), "alpha")
	filed := f.postTaskJSON(t, operator, intakeFields(map[string]any{"plan_state": "needed"}))
	if filed.status != http.StatusCreated {
		t.Fatalf("file: %d %s", filed.status, filed.body)
	}
	args := func(extra map[string]any) map[string]any {
		out := map[string]any{"workspace_id": "alpha", "task_id": filed.task.ID, "request_id": "tool-attach", "reason": "replace the plan", "plan": intakeTestPlan}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	for name, extra := range map[string]map[string]any{
		"a work order":      {"work_order_id": "order-1"},
		"a session":         {"session_id": "session-1"},
		"a client token":    {"client_token": "token"},
		"an unknown field":  {"plan_approved": true},
		"fractional seats":  {"review_seats": 2.5},
		"zero seats":        {"review_seats": 0},
		"a mistyped pause":  {"pause_plan": "yes"},
		"a short base":      {"base_commit": "abc"},
		"a blank reason":    {"reason": " "},
		"an invalid plan":   {"plan": "## Approach\nOnly an approach."},
		"a missing task ID": {"task_id": ""},
	} {
		text := f.callMCP(t, operator, "attach_task_plan", args(extra)).errText
		if text == "" {
			t.Fatalf("%s: accepted", name)
		}
		if strings.Contains(name, "work order") || strings.Contains(name, "session") || strings.Contains(name, "client token") {
			if !strings.Contains(text, planActPersonRequired) {
				t.Fatalf("%s: err=%q, want %s", name, text, planActPersonRequired)
			}
		}
		if _, found, err := f.store.GetLatestSpecVersion(ctx, filed.task.ID); err != nil || found {
			t.Fatalf("%s recorded a plan version: found=%t err=%v", name, found, err)
		}
	}
	text := f.callMCPText(t, operator, "attach_task_plan", args(map[string]any{"review_seats": 2, "base_commit": intakeTestCommit}))
	var result store.AttachPlanResult
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if result.PlanVersion != 1 || result.Task.PlanState != core.PlanCompleted {
		t.Fatalf("ready attach = %+v", result)
	}
	spec, found, err := f.store.GetApprovedSpecVersion(ctx, filed.task.ID)
	if err != nil || !found || spec.ReviewSeats == nil || *spec.ReviewSeats != 2 || spec.BaseCommit == nil || *spec.BaseCommit != intakeTestCommit {
		t.Fatalf("approved version = %+v found=%t err=%v", spec, found, err)
	}
	paused := f.callMCPText(t, operator, "attach_task_plan", args(map[string]any{"request_id": "tool-attach-paused", "pause_plan": true}))
	if err := json.Unmarshal([]byte(paused), &result); err != nil || result.PlanVersion != 2 || result.Task.PlanState != core.PlanAwaitingApproval {
		t.Fatalf("paused attach = %s err=%v", paused, err)
	}
}

// TestPlanApprovalRefusesAClaimedSession covers the plan approval gate and
// the crate batch approval: a request that carries a work-order client token
// is refused before it reads the body.
func TestPlanApprovalRefusesAClaimedSession(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := st.CreateTask(ctx, core.Task{ID: "plan-gate", Workspace: "demo", Repo: "conveyor", Branch: "conveyor/task-plan-gate", PolicyVersion: 1,
		State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, RecoveryStage: core.StageImplement, PlanState: core.PlanAwaitingApproval, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/tasks/plan-gate/review", "/v1/crates/crate-1/approve-plans"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"action":"approve","reason_code":"ok"}`))
		request.Header.Set("Authorization", "Bearer user-token")
		request.Header.Set("X-Conveyor-Client-Token", "token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), planActPersonRequired) {
			t.Fatalf("%s with a client token: %d %s", path, response.Code, response.Body)
		}
	}
}
