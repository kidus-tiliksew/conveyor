package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func newTaskRecoverTestServer(t *testing.T) (*Server, store.Store, context.Context) {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{
			Workspace:             "demo",
			WorkOrderQueueTimeout: time.Hour,
			Routing: config.Routing{
				Stages: map[string]config.StageRoute{
					string(core.StageImplement): {Timeout: time.Hour},
					string(core.StageVerify):    {Timeout: time.Hour},
					string(core.StageReview):    {Timeout: time.Hour},
				},
			},
		}, nil
	}
	server := NewServer(st)
	server.BearerToken = "token"
	server.Workspace = "demo"
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}
	return server, st, ctx
}

func doTaskRecoverRequest(server *Server, taskID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/recover?workspace_id=demo", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTaskRecoverHealthyIdempotent(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()

	queuedTask := core.Task{
		ID: "task-queued", Workspace: "demo", State: core.TaskQueued,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, queuedTask); err != nil {
		t.Fatal(err)
	}
	queuedOrder := core.WorkOrder{
		ID: "task-queued-implement-1", JobID: "task-queued-implement-1", TaskID: queuedTask.ID,
		Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: now,
		QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	if err := st.CreateJob(ctx, core.Job{ID: queuedOrder.JobID, TaskID: queuedTask.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, queuedOrder); err != nil {
		t.Fatal(err)
	}

	rec := doTaskRecoverRequest(server, queuedTask.ID, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("queued recover status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["status"] != "healthy" || payload["kind"] != nextaction.KindQueued {
		t.Fatalf("unexpected healthy payload: %#v", payload)
	}

	// Claimed/working task also returns idempotent 200.
	workingTask := core.Task{
		ID: "task-working", Workspace: "demo", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, workingTask); err != nil {
		t.Fatal(err)
	}
	workingOrder := core.WorkOrder{
		ID: "task-working-implement-1", JobID: "task-working-implement-1", TaskID: workingTask.ID,
		Stage: core.StageImplement, State: core.WorkOrderClaimed, CreatedAt: now,
		QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
		LeaseExpiresAt: now.Add(time.Hour), ExecutionDeadline: now.Add(time.Hour),
		SessionID: "sess-1", AttemptID: "att-1",
	}
	if err := st.CreateJob(ctx, core.Job{ID: workingOrder.JobID, TaskID: workingTask.ID, Stage: core.StageImplement, State: core.JobRunning}); err != nil {
		t.Fatal(err)
	}
	createMemoryWorkOrderInState(t, st, ctx, workingOrder)

	recWorking := doTaskRecoverRequest(server, workingTask.ID, `{}`)
	if recWorking.Code != http.StatusOK {
		t.Fatalf("working recover status=%d body=%s", recWorking.Code, recWorking.Body.String())
	}
	var workingPayload map[string]any
	if err := json.Unmarshal(recWorking.Body.Bytes(), &workingPayload); err != nil {
		t.Fatal(err)
	}
	if workingPayload["status"] != "healthy" || workingPayload["kind"] != nextaction.KindWorking {
		t.Fatalf("unexpected working payload: %#v", workingPayload)
	}
}

func TestTaskRecoverStrictValidation(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()
	task := core.Task{
		ID: "task-strict", Workspace: "demo", State: core.TaskQueued,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}

	// Top-level reason must be rejected.
	rec := doTaskRecoverRequest(server, task.ID, `{"request_id":"req-1","reason":"not allowed"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("top-level reason status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// Unknown field must be rejected.
	recUnknown := doTaskRecoverRequest(server, task.ID, `{"request_id":"req-1","unknown_field":true}`)
	if recUnknown.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d want 400 body=%s", recUnknown.Code, recUnknown.Body.String())
	}
}

func TestTaskRecoverCapabilityEnforcement(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()
	task := core.Task{
		ID: "task-cap", Workspace: "demo", State: core.TaskQueued,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}},
		roles:      map[string]map[string]core.WorkspaceRole{"viewer": {"demo": core.WorkspaceRoleViewer}},
	}
	server.BearerToken = ""
	server.Workspaces, server.Memberships = fixture, fixture

	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/recover?workspace_id=demo", strings.NewReader(`{}`))
	req = req.WithContext(withCredentialActor(req.Context(), core.AuthenticatedCredential{
		ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser,
	}))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
		t.Fatalf("viewer status=%d want 403 or 404 body=%s", rec.Code, rec.Body.String())
	}
	if len(fixture.capabilityCalls) == 0 || fixture.capabilityCalls[len(fixture.capabilityCalls)-1] != core.CapabilityRecoverWork {
		t.Fatalf("expected CapabilityRecoverWork check, got %v", fixture.capabilityCalls)
	}
}

func TestTaskRecoverStalledWorkOrder(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()
	task := core.Task{
		ID: "task-stalled", Workspace: "demo", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{
		ID: "task-stalled-implement-1", JobID: "task-stalled-implement-1", TaskID: task.ID,
		Stage: core.StageImplement, State: core.WorkOrderQueued, RetrySuppressed: true,
		LastAttemptOutcome: core.WorkOrderOutcomeExpired, CreatedAt: now,
		QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
	}
	if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}

	// Verification dispositions must be refused on non-verification order.
	badRec := doTaskRecoverRequest(server, task.ID, `{"request_id":"req-bad","verification":{"reason":"x","dispositions":[{"context_id":"c","run_id":"r","operation_ids":["op"],"input_digest":"d","disposition":"applied"}]}}`)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("dispositions on non-verify status=%d want 400 body=%s", badRec.Code, badRec.Body.String())
	}

	rec := doTaskRecoverRequest(server, task.ID, `{"request_id":"req-stalled-1","direction":"Retry carefully."}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("stalled recover status=%d body=%s", rec.Code, rec.Body.String())
	}
	var recovered core.WorkOrder
	if err := json.Unmarshal(rec.Body.Bytes(), &recovered); err != nil {
		t.Fatal(err)
	}
	if recovered.ID != order.ID || recovered.State != core.WorkOrderQueued {
		t.Fatalf("unexpected recovered order: %#v", recovered)
	}
}

func TestTaskRecoverParkedRedispatch(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()
	task := core.Task{
		ID: "task-parked", Workspace: "demo", State: core.TaskParked,
		RecoveryStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}

	rec := doTaskRecoverRequest(server, task.ID, `{"request_id":"req-parked-1"}`)
	if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
		t.Fatalf("parked recover status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != core.TaskQueued || updated.NextStage != core.StageImplement {
		t.Fatalf("unexpected task after redispatch: state=%s next_stage=%s", updated.State, updated.NextStage)
	}
}

func TestTaskRecoverInterruptedReviewRound(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()
	task := core.Task{
		ID: "task-review-int", Workspace: "demo", Repo: "api", State: core.TaskRunning,
		NextStage: core.StageReview, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for seat, order := range []core.WorkOrder{
		{State: core.WorkOrderCompleted},
		{State: core.WorkOrderQueued, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeExpired},
	} {
		id := task.ID + "-review-1-seat-" + string(rune('1'+seat))
		order.ID, order.TaskID, order.JobID, order.Stage, order.ReviewRound, order.ReviewSeat = id, task.ID, id, core.StageReview, 1, seat+1
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		createMemoryWorkOrderInState(t, st, ctx, order)
	}

	// Missing request_id is refused.
	noReqRec := doTaskRecoverRequest(server, task.ID, `{}`)
	if noReqRec.Code != http.StatusBadRequest {
		t.Fatalf("missing request_id status=%d want 400 body=%s", noReqRec.Code, noReqRec.Body.String())
	}

	rec := doTaskRecoverRequest(server, task.ID, `{"request_id":"req-rev-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("review recover status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestTaskRecoverRefusesHumanGatesAndAgentQuestion(t *testing.T) {
	server, st, ctx := newTaskRecoverTestServer(t)
	now := time.Now().UTC()

	// 1. AgentQuestion must NOT be misrouted to work-order recovery.
	qTask := core.Task{
		ID: "task-question", Workspace: "demo", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, qTask); err != nil {
		t.Fatal(err)
	}
	qOrder := core.WorkOrder{
		ID: "task-question-implement-1", JobID: "task-question-implement-1", TaskID: qTask.ID,
		Stage: core.StageImplement, State: core.WorkOrderQueued, RetrySuppressed: true,
		LastAttemptOutcome: core.WorkOrderOutcomeReleased,
		CreatedAt:          now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Which branch?"},
	}
	if err := st.CreateJob(ctx, core.Job{ID: qOrder.JobID, TaskID: qTask.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, qOrder); err != nil {
		t.Fatal(err)
	}

	qRec := doTaskRecoverRequest(server, qTask.ID, `{"request_id":"req-q-1"}`)
	if qRec.Code != http.StatusConflict {
		t.Fatalf("agent_question status=%d want 409 body=%s", qRec.Code, qRec.Body.String())
	}
	if !strings.Contains(qRec.Body.String(), nextaction.KindAgentQuestion) || !strings.Contains(qRec.Body.String(), "conveyor order recover "+qOrder.ID+" --direction") {
		t.Fatalf("agent_question refusal missing kind or command: %s", qRec.Body.String())
	}

	// 2. Human-decision gate (job_failure) must be refused with 409.
	pTask := core.Task{
		ID: "task-human-gate", Workspace: "demo", State: core.TaskAwaiting,
		NextStage: core.StageReview, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, pTask); err != nil {
		t.Fatal(err)
	}
	pRec := doTaskRecoverRequest(server, pTask.ID, `{"request_id":"req-p-1"}`)
	if pRec.Code != http.StatusConflict {
		t.Fatalf("job_failure status=%d want 409 body=%s", pRec.Code, pRec.Body.String())
	}
	if !strings.Contains(pRec.Body.String(), nextaction.KindJobFailure) {
		t.Fatalf("job_failure refusal missing kind: %s", pRec.Body.String())
	}
	for _, wantCmd := range []string{
		"conveyor task redirect " + pTask.ID,
		"conveyor task reject " + pTask.ID,
	} {
		if !strings.Contains(pRec.Body.String(), wantCmd) {
			t.Fatalf("job_failure refusal missing alternative %q: %s", wantCmd, pRec.Body.String())
		}
	}

	// 3. Terminal task must be refused with 409 and fall back to task status.
	tTask := core.Task{
		ID: "task-closed", Workspace: "demo", State: core.TaskClosed,
		CreatedAt: now,
	}
	if err := st.CreateTask(ctx, tTask); err != nil {
		t.Fatal(err)
	}
	tRec := doTaskRecoverRequest(server, tTask.ID, `{"request_id":"req-t-1"}`)
	if tRec.Code != http.StatusConflict {
		t.Fatalf("terminal status=%d want 409 body=%s", tRec.Code, tRec.Body.String())
	}
	if !strings.Contains(tRec.Body.String(), nextaction.KindTerminal) || !strings.Contains(tRec.Body.String(), "conveyor task status "+tTask.ID) {
		t.Fatalf("terminal refusal missing kind or fallback command: %s", tRec.Body.String())
	}

	// 4. Plan-revision gate must be refused with 409 and recommend plan-revision reject.
	revTask := core.Task{
		ID: "task-plan-revision", Workspace: "demo", State: core.TaskAwaiting,
		GateKind: core.GateKindPlanRevision, NextStage: core.StageImplement, CreatedAt: now,
	}
	if err := st.CreateTask(ctx, revTask); err != nil {
		t.Fatal(err)
	}
	revRec := doTaskRecoverRequest(server, revTask.ID, `{"request_id":"req-rev-1"}`)
	if revRec.Code != http.StatusConflict {
		t.Fatalf("plan_revision status=%d want 409 body=%s", revRec.Code, revRec.Body.String())
	}
	if !strings.Contains(revRec.Body.String(), nextaction.KindPlanRevision) {
		t.Fatalf("plan_revision refusal missing kind: %s", revRec.Body.String())
	}
	if !strings.Contains(revRec.Body.String(), "conveyor task plan-revision reject "+revTask.ID) {
		t.Fatalf("plan_revision refusal missing plan-revision reject command: %s", revRec.Body.String())
	}
	if strings.Contains(revRec.Body.String(), "conveyor task reject "+revTask.ID) {
		t.Fatalf("plan_revision refusal must not recommend generic task reject: %s", revRec.Body.String())
	}
}

func TestTaskRecoverVerificationDisposition(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	b := s.Store.(store.Backend)
	if _, err := b.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Demo", Email: "owner@example.test", DisplayName: "Owner"}, "bootstrap-pat"); err != nil {
		t.Fatal(err)
	}
	owner, err := b.VerifyPersonalAccessToken(ctx, "bootstrap-pat")
	if err != nil {
		t.Fatal(err)
	}
	opCtx := store.WithCredential(ctx, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	opCtx = store.WithActor(opCtx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if _, err := b.GrantWorkspaceRole(opCtx, "owner@example.test", "demo", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}

	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	call := func(name string, args map[string]any) store.VerificationReceipt {
		t.Helper()
		args["workspace_id"] = "demo"
		args["work_order_id"] = id
		args["session_id"] = "session"
		args["client_token"] = "token"
		out, err := s.callMCPTool(mcpReq, name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out.(store.VerificationReceipt)
	}

	snapOut, err := s.callMCPTool(mcpReq, "prepare_verification", map[string]any{
		"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "request_key": "prepare",
	})
	if err != nil {
		t.Fatalf("prepare_verification: %v", err)
	}
	snapshot := snapOut.(store.VerificationSnapshot)
	contextID := snapshot.Contexts[0].ID

	obligation := call("register_verification_obligation", map[string]any{
		"context_id":            contextID,
		"obligation_id":         "observe",
		"description":           "Observe fixture",
		"sources":               []any{map[string]any{"document_id": "req-fixture", "version": 1, "section_id": "REQ-1"}},
		"observation_procedure": "Read fixture state",
		"contract": map[string]any{
			"id":                  "observe",
			"kind":                "observation",
			"argv":                []string{},
			"cwd":                 ".",
			"timeout_seconds":     30,
			"stages":              []string{"verify"},
			"prerequisites":       []any{},
			"permissions":         []any{},
			"inputs":              []any{},
			"required_assertions": []string{},
			"retry_policy":        "operator_action_required",
			"safety_basis":        "read only",
			"operations":          []any{map[string]any{"id": "step", "target_binding": "fixture"}},
			"evidence_outputs":    []any{map[string]any{"type": "state_observation", "schema_version": 1, "minimum_items": 1}},
			"supports":            []any{},
		},
	})

	run := call("start_verification_attempt", map[string]any{
		"effective_actions":     []core.VerificationPermission{},
		"coverage":              store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Current observation covers the fixture", Subjects: []core.VerificationSubject{{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}}}}},
		"context_id":            contextID,
		"start_key":             "start",
		"subject":               core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest},
		"environment":           core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"},
		"effective_permissions": []any{},
		"safe_inputs":           map[string]any{},
	})

	inputDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))
	op := call("prepare_verification_operation", map[string]any{
		"context_id":   contextID,
		"run_id":       run.ID,
		"action":       "prepare",
		"key":          "logical-action",
		"step_id":      "step",
		"target":       "fixture",
		"input_digest": inputDigest,
	})
	call("prepare_verification_operation", map[string]any{
		"context_id":   contextID,
		"run_id":       run.ID,
		"action":       "dispatching",
		"operation_id": op.ID,
		"source":       "runner",
		"captured_at":  time.Now().UTC(),
	})

	// Release the work order with a verification checkpoint so the task enters verification_disposition.
	if _, err := storetest.ReleaseWorkerClaim(ctx, s.Store, id, "fixture", core.WorkOrderRelease{
		SessionID: "session",
		Reason:    "crashed",
		Cause:     core.WorkOrderReleaseCauseOperatorAction,
		Outcome:   core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{
			Verification: &core.WorkOrderVerificationCheckpoint{
				ContextID:      contextID,
				HeadSHA:        strings.Repeat("a", 40),
				Reason:         "unresolved",
				RequiredAction: "dispose",
				OperationIDs:   []string{op.ID},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Omitted and null verification must be refused with 400 and no mutation.
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "omitted", body: `{"request_id":"req-disp-omitted"}`},
		{name: "null", body: `{"request_id":"req-disp-null","verification":null}`},
	} {
		badReq := httptest.NewRequest(http.MethodPost, "/v1/tasks/verification-http/recover?workspace_id=demo", strings.NewReader(tc.body))
		badReq.Header.Set("Authorization", "Bearer bootstrap-pat")
		badReq.Header.Set("Content-Type", "application/json")
		badRec := httptest.NewRecorder()
		s.Handler().ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("%s verification status=%d want 400 body=%s", tc.name, badRec.Code, badRec.Body.String())
		}
		unchanged, err := s.Store.GetWorkOrder(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if unchanged.State != core.WorkOrderQueued || !unchanged.RetrySuppressed || unchanged.LastAttemptOutcome != core.WorkOrderOutcomeReleased || unchanged.Checkpoint == nil || unchanged.Checkpoint.Verification == nil {
			t.Fatalf("%s verification unexpectedly mutated order: %+v", tc.name, unchanged)
		}
	}

	reqBody := fmt.Sprintf(`{
		"request_id": "req-disp-1",
		"verification": {
			"reason": "verified clean",
			"dispositions": [{
				"context_id": %q,
				"run_id": %q,
				"operation_ids": [%q],
				"input_digest": %q,
				"disposition": "not_applied"
			}]
		}
	}`, contextID, run.ID, op.ID, inputDigest)
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/verification-http/recover?workspace_id=demo", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer bootstrap-pat")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("verification disposition recover status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	var recovered core.WorkOrder
	if err := json.Unmarshal(rec.Body.Bytes(), &recovered); err != nil {
		t.Fatal(err)
	}
	if recovered.ID != id || recovered.RetrySuppressed {
		t.Fatalf("unexpected recovered order: %+v", recovered)
	}
}

func TestTaskRecoverVerificationDispositionZeroOperationRejectsOmittedAndNull(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	b := s.Store.(store.Backend)
	if _, err := b.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Demo", Email: "owner@example.test", DisplayName: "Owner"}, "bootstrap-pat"); err != nil {
		t.Fatal(err)
	}
	owner, err := b.VerifyPersonalAccessToken(ctx, "bootstrap-pat")
	if err != nil {
		t.Fatal(err)
	}
	opCtx := store.WithCredential(ctx, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	opCtx = store.WithActor(opCtx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if _, err := b.GrantWorkspaceRole(opCtx, "owner@example.test", "demo", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}

	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	call := func(name string, args map[string]any) store.VerificationReceipt {
		t.Helper()
		args["workspace_id"] = "demo"
		args["work_order_id"] = id
		args["session_id"] = "session"
		args["client_token"] = "token"
		out, err := s.callMCPTool(mcpReq, name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out.(store.VerificationReceipt)
	}

	snapOut, err := s.callMCPTool(mcpReq, "prepare_verification", map[string]any{
		"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "request_key": "prepare",
	})
	if err != nil {
		t.Fatalf("prepare_verification: %v", err)
	}
	snapshot := snapOut.(store.VerificationSnapshot)
	contextID := snapshot.Contexts[0].ID

	obligation := call("register_verification_obligation", map[string]any{
		"context_id":            contextID,
		"obligation_id":         "observe",
		"description":           "Observe fixture",
		"sources":               []any{map[string]any{"document_id": "req-fixture", "version": 1, "section_id": "REQ-1"}},
		"observation_procedure": "Read fixture state",
		"contract": map[string]any{
			"id":                  "observe",
			"kind":                "observation",
			"argv":                []string{},
			"cwd":                 ".",
			"timeout_seconds":     30,
			"stages":              []string{"verify"},
			"prerequisites":       []any{},
			"permissions":         []any{},
			"inputs":              []any{},
			"required_assertions": []string{},
			"retry_policy":        "operator_action_required",
			"safety_basis":        "read only",
			"operations":          []any{map[string]any{"id": "step", "target_binding": "fixture"}},
			"evidence_outputs":    []any{map[string]any{"type": "state_observation", "schema_version": 1, "minimum_items": 1}},
			"supports":            []any{},
		},
	})

	call("start_verification_attempt", map[string]any{
		"effective_actions":     []core.VerificationPermission{},
		"coverage":              store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Current observation covers the fixture", Subjects: []core.VerificationSubject{{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}}}}},
		"context_id":            contextID,
		"start_key":             "start",
		"subject":               core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest},
		"environment":           core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"},
		"effective_permissions": []any{},
		"safe_inputs":           map[string]any{},
	})

	// Release with a zero-operation verification checkpoint (attempt running, 0 operations).
	if _, err := storetest.ReleaseWorkerClaim(ctx, s.Store, id, "fixture", core.WorkOrderRelease{
		SessionID: "session",
		Reason:    "crashed",
		Cause:     core.WorkOrderReleaseCauseOperatorAction,
		Outcome:   core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{
			Verification: &core.WorkOrderVerificationCheckpoint{
				ContextID:      contextID,
				HeadSHA:        strings.Repeat("a", 40),
				Reason:         "unresolved",
				RequiredAction: "dispose",
				OperationIDs:   []string{},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "omitted", body: `{"request_id":"req-zero-omitted"}`},
		{name: "null", body: `{"request_id":"req-zero-null","verification":null}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/verification-http/recover?workspace_id=demo", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer bootstrap-pat")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s zero-operation verification status=%d want 400 body=%s", tc.name, rec.Code, rec.Body.String())
		}
		unchanged, err := s.Store.GetWorkOrder(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if unchanged.State != core.WorkOrderQueued || !unchanged.RetrySuppressed || unchanged.LastAttemptOutcome != core.WorkOrderOutcomeReleased || unchanged.Checkpoint == nil || unchanged.Checkpoint.Verification == nil {
			t.Fatalf("%s zero-operation verification unexpectedly mutated order: %+v", tc.name, unchanged)
		}
	}
}

// Every recovery choice that the next action offers is one its route accepts,
// and the wait is withheld exactly where the recover route refuses it. Each
// act runs on its own fixture (component-next-action rule 5;
// req-bounded-automatic-recovery REQ-2).
func TestRecoveryRoutes(t *testing.T) {
	stops := map[string]func(core.Stage) core.WorkOrder{
		nextaction.StallAutomaticRecoveryExhausted: func(stage core.Stage) core.WorkOrder {
			order := identicalStop(stage)
			order.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason
			return order
		},
		nextaction.StallIdenticalFailure: identicalStop,
		nextaction.StallRetrySuppressed: func(stage core.Stage) core.WorkOrder {
			order := identicalStop(stage)
			order.RetrySuppressionReason = core.AttemptRetriesExhaustedReason
			return order
		},
		nextaction.StallTimedOut: func(stage core.Stage) core.WorkOrder {
			now := time.Now().UTC()
			return core.WorkOrder{Stage: stage, State: core.WorkOrderQueued, ExecutionStartedAt: now.Add(-2 * time.Hour), ExecutionDeadline: now.Add(-time.Hour)}
		},
		nextaction.KindDispatchExhausted: func(stage core.Stage) core.WorkOrder { return core.WorkOrder{Stage: stage} },
	}
	for stop, order := range stops {
		for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk} {
			for _, rights := range []struct {
				name           string
				recover, gates bool
			}{{"both", true, true}, {"recovery rights only", true, false}, {"gate rights only", false, true}, {"neither", false, false}} {
				t.Run(stop+"/"+string(stage)+"/"+rights.name, func(t *testing.T) {
					harness := func() (*waitHarness, nextaction.NextAction) {
						h := newWaitHarness(t, rights.recover, rights.gates, order(stage), func(task *core.Task) {
							if stop == nextaction.KindDispatchExhausted {
								task.State, task.NextStage = core.TaskParked, stage
							}
						})
						if stop == nextaction.KindDispatchExhausted {
							if err := h.st.AppendEvent(h.ctx, core.Event{TaskID: "stopped", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": "running", "to": "parked", "command": "dispatch.fail_final"})}); err != nil {
								t.Fatal(err)
							}
						}
						response := h.do(http.MethodGet, "/v1/tasks/stopped/next-action", "")
						var action nextaction.NextAction
						if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &action) != nil {
							t.Fatalf("next action status=%d body=%s", response.Code, response.Body.String())
						}
						// A stopped review seat reads as its round's recovery, a row
						// ahead of every stall, so no stall offers it anything.
						want := stop
						if stage == core.StageReview && stop != nextaction.KindDispatchExhausted {
							want = nextaction.KindReviewRecovery
						}
						if action.Details.StallReason != want && action.Kind != want {
							t.Fatalf("next action = %s/%q, want %s", action.Kind, action.Details.StallReason, want)
						}
						return h, action
					}
					_, action := harness()
					offered := map[string]nextaction.Choice{}
					for _, choice := range action.Choices {
						offered[choice.ID] = choice
					}
					// post sends body to path on a fresh fixture and requires that
					// a refusal wrote nothing.
					post := func(path, body string, want int) {
						t.Helper()
						h, _ := harness()
						before := h.written()
						response := h.do(http.MethodPost, path, body)
						if response.Code != want {
							t.Fatalf("POST %s %s = %d %s, want %d", path, body, response.Code, response.Body.String(), want)
						}
						if refused := want >= 400; refused != (h.written() == before) {
							t.Fatalf("POST %s %s = %d, and refused=%v disagrees with the write", path, body, response.Code, refused)
						}
					}
					status := func(allowed bool, accepted int) int {
						if allowed {
							return accepted
						}
						return http.StatusNotFound
					}

					const waitBody = `{"request_id":"wait-1","direction":"Needs it.","wait_for_task_id":"blocker"}`
					if action.Kind == nextaction.KindReviewRecovery {
						if _, ok := offered["wait_for_task"]; ok {
							t.Fatalf("a review round offers a wait: %+v", action.Choices)
						}
						want := http.StatusConflict
						switch {
						case !rights.recover:
							want = http.StatusNotFound
						case !rights.gates:
							want = http.StatusForbidden
						}
						post("/v1/work-orders/stopped-order-1/recover", waitBody, want)
						return
					}
					if stop != nextaction.KindDispatchExhausted {
						recover, ok := offered["recover"]
						if !ok || recover.Path != "/v1/work-orders/stopped-order-1/recover" || recover.Allowed != rights.recover {
							t.Fatalf("recover = %+v (offered %v)", recover, ok)
						}
						post(recover.Path, `{"request_id":"recover-1"}`, status(rights.recover, http.StatusOK))
						post("/v1/tasks/stopped/recover", `{"request_id":"recover-1"}`, status(rights.recover, http.StatusOK))
					} else {
						redispatch := offered["redispatch"]
						if redispatch.Path != "/v1/tasks/stopped/redispatch" || redispatch.Allowed != rights.recover {
							t.Fatalf("redispatch = %+v", redispatch)
						}
						post("/v1/tasks/stopped/recover", `{"request_id":"recover-1"}`, status(rights.recover, http.StatusAccepted))
					}
					// The task route recovers without a wait and takes no such field.
					post("/v1/tasks/stopped/recover", waitBody, status(rights.recover, http.StatusBadRequest))

					wait, waits := offered["wait_for_task"]
					canWait := stage == core.StageImplement || stage == core.StageVerify
					if waits != (stop == nextaction.StallIdenticalFailure && canWait && rights.recover && rights.gates) {
						t.Fatalf("wait offered=%v: %+v refusals %+v", waits, action.Choices, action.Details.Refusals)
					}
					if stop == nextaction.StallIdenticalFailure {
						want := http.StatusOK
						switch {
						case !rights.recover:
							want = http.StatusNotFound
						case !rights.gates:
							want = http.StatusForbidden
						case !canWait:
							want = http.StatusConflict
						}
						if waits != (want == http.StatusOK) || waits && (!wait.Allowed || wait.Path != "/v1/work-orders/stopped-order-1/recover") {
							t.Fatalf("wait = %+v offered=%v, and the route answers %d", wait, waits, want)
						}
						post("/v1/work-orders/stopped-order-1/recover", waitBody, want)
						closing := offered["close"]
						if closing.Path != "/v1/tasks/stopped/close" || closing.Allowed != rights.gates {
							t.Fatalf("close = %+v", closing)
						}
						h, _ := harness()
						if response := h.do(http.MethodPost, closing.Path, `{"reason":"Not needed."}`); (response.Code < 300) != rights.gates {
							t.Fatalf("close = %d %s, want accepted=%v", response.Code, response.Body.String(), rights.gates)
						}
					}
				})
			}
		}
	}
}
