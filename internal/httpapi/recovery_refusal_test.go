package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func TestRecoverRefusesUnclaimableVerify(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	now := time.Now().UTC()
	task := core.Task{
		ID: "recover-refusal", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement,
		ReviewedHeadSHA: "head", CreatedAt: now,
	}
	task.SetupContract.VerifyStage = true
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{
		ID: task.ID + "-verify-1", JobID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify,
		State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: now, QueueEnteredAt: now,
		QueueDeadline: now.Add(time.Hour),
	}
	if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{
			Workspace: "demo", WorkOrderQueueTimeout: time.Hour,
			Routing: config.Routing{Stages: map[string]config.StageRoute{string(core.StageVerify): {Timeout: time.Hour}}},
		}, nil
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}
	auth := func(req *http.Request) *http.Request {
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("Content-Type", "application/json")
		return req
	}
	claimCause := "verify order " + order.ID + " cannot be claimed: task recover-refusal next_stage is implement, not verify"
	// The projected refusal of the list and activity reads is the recovery
	// guard's plain message (req-refusal-next-step AC-1.1).
	want := "The task is no longer at the verify stage."
	mcpReq := auth(httptest.NewRequest(http.MethodPost, "/mcp?workspace_id=demo", nil))
	mcpReq = mcpReq.WithContext(withCredentialActor(mcpReq.Context(), core.AuthenticatedCredential{ID: "op", OwnerUserID: "op", Kind: core.CredentialUser}))
	_, mcpErr := server.callMCPTool(mcpReq, "claim_work_order", map[string]any{
		"workspace_id": "demo", "work_order_id": order.ID, "session_id": "mcp-claim",
		"client_token": "mcp-claim", "agent": "test", "model": "test",
	})
	if mcpErr == nil || store.RefusalCode(mcpErr) != store.RefusalVerifyNotNext || store.RefusalCauseText(mcpErr) != claimCause {
		t.Fatalf("mcp claim err=%v want %q", mcpErr, want)
	}
	if _, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdMarkStale, func(lease taskops.TaskLease) (int, error) {
		return st.ApplyWorkOrderClock(ctx, lease, task.ID, now.Add(time.Hour+time.Second))
	}); err != nil {
		t.Fatal(err)
	}
	req := auth(httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+order.ID+"/recover?workspace_id=demo", strings.NewReader(`{"request_id":"http-recover"}`)))
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	// The recovery states that it recovered nothing, where the claim above
	// stated that it gave no claim: one cause, the actual act
	// (req-refusal-next-step AC-1.1).
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"verify_not_next"`) || !strings.Contains(rec.Body.String(), core.RecoveryOpRecover.Unchanged()) {
		t.Fatalf("recover status=%d body=%s", rec.Code, rec.Body.String())
	}

	listReq := auth(httptest.NewRequest(http.MethodGet, "/v1/work-orders?workspace_id=demo", nil))
	listRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listed []core.WorkOrder
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].RecoveryRefusal != want || listed[0].Claimable {
		t.Fatalf("list=%+v want %q", listed, want)
	}

	actReq := auth(httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil))
	actRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(actRec, actReq)
	if actRec.Code != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", actRec.Code, actRec.Body.String())
	}
	if !strings.Contains(actRec.Body.String(), `"recovery_refusal"`) || !strings.Contains(actRec.Body.String(), want) {
		t.Fatalf("activity body=%s", actRec.Body.String())
	}
}

// waitRights answers the capability checks of the server and of the
// work-order service with one set of rights. No workspace role holds only one
// of the two recovery rights, so the routes meet each one alone only here.
type waitRights struct {
	*membershipFixture
	rights map[core.Capability]bool
}

func (w waitRights) allows(capability core.Capability) bool {
	return capability == core.CapabilityViewWorkspace || w.rights[capability]
}

func (w waitRights) AuthorizeWorkspace(_ context.Context, _, workspaceID string, capability core.Capability) (bool, error) {
	return workspaceID == "demo" && w.allows(capability), nil
}

func (w waitRights) AuthorizeWorkspaceCapabilities(_ context.Context, _, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	out := map[core.Capability]bool{}
	for _, capability := range capabilities {
		out[capability] = workspaceID == "demo" && w.allows(capability)
	}
	return out, nil
}

type waitRightsStore struct {
	store.Store
	store.MembershipStore
}

// waitHarness serves one task whose order stopped, beside an open task that it
// can wait for, to a person with the given rights.
type waitHarness struct {
	t      *testing.T
	ctx    context.Context
	st     store.Store
	server *Server
	order  core.WorkOrder
}

func newWaitHarness(t *testing.T, recover, gates bool, order core.WorkOrder, change func(*core.Task)) *waitHarness {
	t.Helper()
	server, st, ctx := newTaskRecoverTestServer(t)
	if err := store.SetMemoryWorkspaceMemberRole(st, "demo", "person", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	rights := waitRights{&membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}}, map[core.Capability]bool{core.CapabilityRecoverWork: recover, core.CapabilityOperateGates: gates}}
	server.BearerToken, server.Workspaces, server.Memberships = "", rights, rights
	server.WorkOrders.Store = waitRightsStore{st, rights}
	now := time.Now().UTC()
	task := core.Task{ID: "stopped", Workspace: "demo", Repo: "app", Branch: "stopped", State: core.TaskQueued, NextStage: order.Stage, CreatedAt: now}
	if order.Stage == core.StageRisk {
		task.State, task.NextStage = core.TaskRunning, core.StageImplement
	}
	if order.Stage == core.StageVerify {
		task.SetupContract.VerifyStage, task.ReviewedHeadSHA, order.HeadSHA = true, "head", "head"
	}
	if change != nil {
		change(&task)
	}
	for _, seed := range []core.Task{task, {ID: "blocker", Workspace: "demo", Repo: "app", Branch: "blocker", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}} {
		if err := st.CreateTask(ctx, seed); err != nil {
			t.Fatal(err)
		}
	}
	h := &waitHarness{t: t, ctx: ctx, st: st, server: server}
	if order.State == "" {
		return h
	}
	order.ID, order.JobID, order.TaskID = "stopped-order-1", "stopped-order-1", task.ID
	order.CreatedAt, order.QueueEnteredAt, order.QueueDeadline = now, now, now.Add(time.Hour)
	if order.Stage == core.StageReview {
		order.ReviewRound, order.ReviewSeat = 1, 1
	}
	if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	h.order = order
	return h
}

func identicalStop(stage core.Stage) core.WorkOrder {
	return core.WorkOrder{Stage: stage, State: core.WorkOrderQueued, RetrySuppressed: true, RetrySuppressionReason: core.IdenticalFailureSuppressionReason,
		LastAttemptOutcome: core.WorkOrderOutcomeChildFailure, LastFailureMessage: "the build failed", LastFailureDetail: "exit status 1", AutomaticRetryCount: 2}
}

func (h *waitHarness) do(method, path, body string, header ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path+"?workspace_id=demo", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Set(header[i], header[i+1])
	}
	request = request.WithContext(withCredentialActor(request.Context(), core.AuthenticatedCredential{ID: "pat", OwnerUserID: "person", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}))
	response := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(response, request)
	return response
}

// written is every record a wait can change on both tasks.
func (h *waitHarness) written() string {
	h.t.Helper()
	var out []any
	for _, id := range []string{"stopped", "blocker"} {
		orders, err := h.st.ListTaskWorkOrdersStored(h.ctx, id)
		if err != nil {
			h.t.Fatal(err)
		}
		events, err := h.st.ListEvents(h.ctx, id)
		if err != nil {
			h.t.Fatal(err)
		}
		blocking, err := h.st.ListBlockingTaskIDs(h.ctx, id)
		if err != nil {
			h.t.Fatal(err)
		}
		jobs, err := h.st.ListJobs(h.ctx, id)
		if err != nil {
			h.t.Fatal(err)
		}
		out = append(out, orders, events, blocking, jobs)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(raw)
}

// The recover route takes an optional task to wait for. It refuses each
// invalid request with its own status and code, states that neither act
// happened, and leaves both tasks as they were; the same harness then accepts
// a valid request (req-bounded-automatic-recovery REQ-2;
// component-task-lifecycle rule 6; DEC-255).
func TestWaitRecovery(t *testing.T) {
	const route = "/v1/work-orders/stopped-order-1/recover"
	const valid = `{"request_id":"wait-1","direction":"Needs the schema.","wait_for_task_id":"blocker"}`
	const unchanged = "Conveyor did not recover the work order or change its dependencies."
	pair := `{"request_id":"wait-1","direction":"Needs the schema.","wait_for_task_id":"blocker","verification":{"reason":"Checked.","dispositions":[{"context_id":"c","run_id":"r","operation_ids":[],"input_digest":"d","disposition":"not_applied"}]}}`
	for _, tc := range []struct {
		name           string
		recover, gates bool
		stage          core.Stage
		path, body     string
		status         int
		code, message  string
		change         func(*core.Task)
		setup          func(*waitHarness)
		// noTask marks a refusal that resolved no task to name.
		noTask bool
	}{
		{name: "null target", body: `{"request_id":"wait-1","direction":"Needs it.","wait_for_task_id":null}`, status: 400, code: store.RecoveryWaitTaskInvalidCode, message: "The recovery request does not name a task to wait for."},
		{name: "blank target", body: `{"request_id":"wait-1","direction":"Needs it.","wait_for_task_id":"  "}`, status: 400, code: store.RecoveryWaitTaskInvalidCode, message: "The recovery request does not name a task to wait for."},
		{name: "target that is no text", body: `{"request_id":"wait-1","direction":"Needs it.","wait_for_task_id":7}`, status: 400, code: store.RecoveryWaitTaskInvalidCode, message: "The recovery request does not name a task to wait for."},
		{name: "no direction", body: `{"request_id":"wait-1","wait_for_task_id":"blocker"}`, status: 400, code: store.RecoveryWaitReasonMissingCode, message: "A wait for another task needs a reason."},
		{name: "blank direction", body: `{"request_id":"wait-1","direction":" \n ","wait_for_task_id":"blocker"}`, status: 400, code: store.RecoveryWaitReasonMissingCode, message: "A wait for another task needs a reason."},
		{name: "recovery rights only", recover: true, body: valid, status: 403, code: store.RecoveryWaitForbiddenCode, message: "You need recover_work and operate_gates to make a task wait for another task."},
		{name: "missing order", path: "/v1/work-orders/no-such-order/recover", body: valid, status: 404, code: store.RecoveryWaitOrderNotFoundCode, message: "Conveyor cannot find this work order.", noTask: true},
		{name: "missing target", body: strings.Replace(valid, `"blocker"`, `"no-such-task"`, 1), status: 404, code: store.RecoveryWaitTaskNotFoundCode, message: "Conveyor cannot find the task that you named."},
		{name: "review order", stage: core.StageReview, body: valid, status: 409, code: store.RecoveryWaitStageCode, message: "Only implementation and verification can wait for another task."},
		{name: "itself", body: strings.Replace(valid, `"blocker"`, `"stopped"`, 1), status: 409, code: store.RecoveryWaitSelfCode, message: "A task cannot wait for itself."},
		{name: "merged target", body: valid, status: 409, code: store.RecoveryWaitTargetClosedCode, message: "The task you named is no longer open.", setup: func(h *waitHarness) { h.merge("blocker") }},
		{name: "merged task", body: valid, status: 409, code: store.RecoveryWaitTaskClosedCode, message: "This task is no longer open.", setup: func(h *waitHarness) { h.merge("stopped") }},
		{name: "cycle", body: valid, status: 409, code: store.RecoveryWaitCycleCode, message: "These tasks would wait for each other.", setup: func(h *waitHarness) {
			if _, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: "blocker", DependsOnTaskID: "stopped", Reason: "reverse", RequestID: "reverse"}); err != nil {
				h.t.Fatal(err)
			}
		}},
		{name: "verification results in the same request", stage: core.StageVerify, body: pair, status: 409, code: store.RecoveryWaitVerificationCode, message: "Record verification results separately from waiting for a task."},
		{name: "used request ID", body: valid, status: 409, code: store.RecoveryWaitRequestConflictCode, message: "This request ID was used for a different request.", setup: func(h *waitHarness) {
			if _, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: "blocker", DependsOnTaskID: "stopped", Reason: "other", RequestID: "wait-1"}); err != nil {
				h.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage, path := tc.stage, tc.path
			if stage == "" {
				stage = core.StageImplement
			}
			if path == "" {
				path = route
			}
			both := !tc.recover && !tc.gates
			h := newWaitHarness(t, tc.recover || both, tc.gates || both, identicalStop(stage), tc.change)
			if tc.setup != nil {
				tc.setup(h)
			}
			before := h.written()
			response := h.do(http.MethodPost, path, tc.body)
			body, ok := core.ParseRefusalBody(response.Body.Bytes())
			if response.Code != tc.status || !ok || body.Error != tc.code || body.Message != tc.message || body.Unchanged != unchanged {
				t.Fatalf("status=%d body=%s, want %d %s %q", response.Code, response.Body.String(), tc.status, tc.code, tc.message)
			}
			command := "conveyor task status stopped"
			if tc.noTask {
				command = ""
			}
			if body.NextStep == nil || body.NextStep.Actor != core.RefusalOperator || body.NextStep.Command != command {
				t.Fatalf("next step = %+v, want the operator's status read %q", body.NextStep, command)
			}
			if after := h.written(); after != before {
				t.Fatalf("the refused wait wrote:\nbefore %s\nafter  %s", before, after)
			}
		})
	}

	t.Run("existing recovery refusals keep their codes", func(t *testing.T) {
		for _, tc := range []struct {
			name, body string
			status     int
			code       string
			order      core.WorkOrder
		}{
			{"no request ID", `{"direction":"Needs it.","wait_for_task_id":"blocker"}`, 409, core.OrderRecoveryRequestIDMissingCode, identicalStop(core.StageImplement)},
			{"unknown field", `{"request_id":"wait-1","wait_for":"blocker"}`, 400, recoveryInvalidRequestCode, identicalStop(core.StageImplement)},
			{"direction too long", `{"request_id":"wait-1","direction":"` + strings.Repeat("x", core.MaxWorkOrderOperatorDirectionRunes+1) + `","wait_for_task_id":"blocker"}`, 400, recoveryInvalidDirectionCode, identicalStop(core.StageImplement)},
			{"order that needs no recovery", valid, 409, core.OrderNotRecoverableCode, core.WorkOrder{Stage: core.StageImplement, State: core.WorkOrderQueued}},
		} {
			h := newWaitHarness(t, true, true, tc.order, nil)
			before := h.written()
			response := h.do(http.MethodPost, route, tc.body)
			body, ok := core.ParseRefusalBody(response.Body.Bytes())
			if response.Code != tc.status || !ok || body.Error != tc.code || h.written() != before {
				t.Fatalf("%s: status=%d body=%s, want %d %s and no write", tc.name, response.Code, response.Body.String(), tc.status, tc.code)
			}
		}
	})

	t.Run("gate rights only", func(t *testing.T) {
		// The route's own capability check answers before the wait is read.
		h := newWaitHarness(t, false, true, identicalStop(core.StageImplement), nil)
		before := h.written()
		if response := h.do(http.MethodPost, route, valid); response.Code != http.StatusNotFound || h.written() != before {
			t.Fatalf("status=%d body=%s, want the route's 404 and no write", response.Code, response.Body.String())
		}
	})

	t.Run("membership that ended after the first check", func(t *testing.T) {
		h := newWaitHarness(t, true, true, identicalStop(core.StageImplement), nil)
		if err := store.SetMemoryWorkspaceMember(h.st, "demo", "person", false); err != nil {
			t.Fatal(err)
		}
		before := h.written()
		response := h.do(http.MethodPost, route, valid)
		if body, ok := core.ParseRefusalBody(response.Body.Bytes()); response.Code != http.StatusForbidden || !ok || body.Error != store.RecoveryWaitForbiddenCode || h.written() != before {
			t.Fatalf("status=%d body=%s, want 403 and no write", response.Code, response.Body.String())
		}
	})

	t.Run("accepted and repeated", func(t *testing.T) {
		for _, stage := range []core.Stage{core.StageImplement, core.StageVerify} {
			h := newWaitHarness(t, true, true, identicalStop(stage), nil)
			// The request ID may come in the header, as on every recovery.
			body := strings.Replace(valid, `"request_id":"wait-1",`, "", 1)
			var answers []core.WorkOrder
			for range 2 {
				response := h.do(http.MethodPost, route, body, "X-Idempotency-Key", "wait-1")
				var order core.WorkOrder
				if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &order) != nil {
					t.Fatalf("%s: status=%d body=%s", stage, response.Code, response.Body.String())
				}
				answers = append(answers, order)
			}
			if answers[0].State != core.WorkOrderQueued || answers[0].Claimable || answers[1].Claimable || answers[1].RedispatchCount != answers[0].RedispatchCount {
				t.Fatalf("%s: answers = %+v", stage, answers)
			}
			if blocking, err := h.st.ListBlockingTaskIDs(h.ctx, "stopped"); err != nil || len(blocking) != 1 || blocking[0] != "blocker" {
				t.Fatalf("%s: blocking = %v (%v)", stage, blocking, err)
			}
		}
	})
}

func (h *waitHarness) merge(taskID string) {
	h.t.Helper()
	if _, err := taskops.New(h.st).Perform(h.ctx, taskID, taskops.Command{Kind: core.TaskMergeRecover}); err != nil {
		h.t.Fatal(err)
	}
}
