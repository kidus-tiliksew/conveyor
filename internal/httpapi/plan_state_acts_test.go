package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

const httpPlan = "## What changes\nA person can attach a plan to a task.\n\n## Approach\nAttach a plan.\n\n## Files touched\n- internal/store/plan_state_acts.go\n\n## Ordering\n1. Store.\n\n## Risks\n- None.\n\n## Done criteria\n- The plan waits for approval."

// fiveSectionHTTPPlan is httpPlan without its opening What changes section:
// the shape of a plan recorded before that section was required.
var fiveSectionHTTPPlan = strings.TrimPrefix(httpPlan, "## What changes\nA person can attach a plan to a task.\n\n")

func planActsRequest(t *testing.T, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer user-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func planActsJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type planActsFixtureTask struct {
	state     core.TaskState
	next      core.Stage
	planState core.PlanState
	order     core.Stage
	claimed   bool
}

func seedPlanActsTask(t *testing.T, st store.Store, id string, seed planActsFixtureTask) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	now := time.Now().UTC()
	if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Repo: "conveyor", Branch: "conveyor/task-" + id, PolicyVersion: 1,
		State: seed.state, NextStage: seed.next, PlanState: seed.planState, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if seed.order == "" {
		return
	}
	jobID := id + "-" + string(seed.order)
	if err := st.CreateJob(ctx, core.Job{ID: jobID, TaskID: id, Stage: seed.order, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: jobID, TaskID: id, JobID: jobID, Stage: seed.order, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	if seed.claimed {
		if _, err := storetest.For(st).ClaimWorkOrder(ctx, jobID, core.WorkOrderClaim{SessionID: "session-" + id, ClientToken: "token-" + id, Agent: "codex", Model: "model", Lease: time.Minute, ExecutionTimeout: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPolicyPlanStateBodyRules covers the /policy plan_state body rules: the
// value is needed or not_required and travels alone, and the route answers
// component-plan-state invariant 4's refusals with 409 (component-task-lifecycle
// invariants 44 and 45; req-task-plan-state AC-3.1).
func TestPolicyPlanStateBodyRules(t *testing.T) {
	server, st, handler := policyHTTPFixture(t)
	seedPlanActsTask(t, st, "plan-policy", planActsFixtureTask{state: core.TaskQueued, next: core.StageTriage, planState: core.PlanNeeded})
	seedPlanActsTask(t, st, "plan-claimed", planActsFixtureTask{state: core.TaskRunning, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement, claimed: true})
	for _, tc := range []struct {
		task, body string
		status     int
	}{
		{"plan-policy", `{"plan_state":"awaiting_approval","reason":"x","request_id":"ps-1"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"completed","reason":"x","request_id":"ps-2"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"not-required","reason":"x","request_id":"ps-3"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"not_required","verify_stage":true,"reason":"x","request_id":"ps-4"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"not_required","review_distinct_models":true,"reason":"x","request_id":"ps-5"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"not_required","stage_timeouts":{"verify":"1h"},"reason":"x","request_id":"ps-6"}`, http.StatusBadRequest},
		{"plan-policy", `{"verify_stage":true,"reason":" ","request_id":"ps-7"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"not_required","stage_timeouts":{},"reason":"x","request_id":"ps-7b"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":7,"reason":"x","request_id":"ps-8"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"needed","reason":"x","request_id":"ps-9"}`, http.StatusConflict},
		{"plan-claimed", `{"plan_state":"needed","reason":"x","request_id":"ps-10"}`, http.StatusConflict},
		{"plan-policy", `{"plan_state":"not_required","reason":"small change","request_id":"ps-11"}`, http.StatusOK},
		{"plan-policy", `{"plan_state":"not_required","reason":"small change","request_id":"ps-11"}`, http.StatusOK},
		{"plan-policy", `{"plan_state":"needed","reason":"small change","request_id":"ps-11"}`, http.StatusConflict},
		{"plan-policy", `{"plan_state":"needed","reason":" ","request_id":"ps-12"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"needed","reason":"","request_id":"ps-13"}`, http.StatusBadRequest},
		{"plan-policy", `{"plan_state":"needed","request_id":"ps-14"}`, http.StatusBadRequest},
	} {
		response := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/"+tc.task+"/policy", tc.body)
		if response.Code != tc.status {
			t.Fatalf("%s %s: %d %s", tc.task, tc.body, response.Code, response.Body)
		}
	}
	stored, err := st.GetTask(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), "plan-policy")
	if err != nil {
		t.Fatal(err)
	}
	if stored.PlanState != core.PlanNotRequired {
		t.Fatalf("plan state = %s", stored.PlanState)
	}

	t.Run("matrix", func(t *testing.T) {
		const proceeds, blank, alone = "", planActAtomicRouteReason, "plan_state must be the only policy field in its change"
		rows := []struct{ name, fields, blank, reasoned string }{
			{"plan_state alone", `"plan_state":"not_required"`, blank, proceeds},
			{"plan_state beside null fields", `"plan_state":"not_required","verify_stage":null,"later_round_review":null`, blank, proceeds},
			{"plan_state and verify_stage", `"plan_state":"not_required","verify_stage":true`, alone, alone},
			{"plan_state and empty stage_timeouts", `"plan_state":"not_required","stage_timeouts":{}`, alone, alone},
			{"review settings", `"review_distinct_models":true`, blank, proceeds},
			{"verify_stage", `"verify_stage":true`, blank, proceeds},
			{"later_round_review alone", `"later_round_review":"full"`, blank, proceeds},
			{"an invalid plan_state", `"plan_state":"completed"`, "plan_state must be needed or not_required", "plan_state must be needed or not_required"},
		}
		for i, row := range rows {
			id := fmt.Sprintf("matrix-%d", i)
			seedPlanActsTask(t, st, id, planActsFixtureTask{state: core.TaskQueued, next: core.StageTriage, planState: core.PlanNeeded})
			for j, reason := range []string{"", `,"reason":""`, `,"reason":" \t\n "`, `,"reason":" a reason "`} {
				want := row.blank
				if j == 3 {
					want = row.reasoned
				}
				body := fmt.Sprintf(`{%s,"request_id":"%s-%d"%s}`, row.fields, id, j, reason)
				before := planActAtomicRouteState(t, st, id)
				response := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/"+id+"/policy", body)
				if want == proceeds {
					if response.Code != http.StatusOK || planActAtomicRouteState(t, st, id) == before {
						t.Fatalf("%s %s: %d %s, want an accepted change", row.name, body, response.Code, response.Body)
					}
					continue
				}
				requirePlanActAtomicRefusal(t, row.name+" "+body, response, http.StatusBadRequest, want)
				if after := planActAtomicRouteState(t, st, id); after != before {
					t.Fatalf("%s: a refused change wrote\n%s\nwant\n%s", row.name, after, before)
				}
			}
		}
	})

	t.Run("order", func(t *testing.T) {
		seedPlanActsTask(t, st, "plan-order", planActsFixtureTask{state: core.TaskQueued, next: core.StageTriage, planState: core.PlanNeeded})
		requirePlanActAtomicCredentialFirst(t, server, st, "/v1/tasks/plan-order/policy", `{"plan_state":"not_required","reason":"x","request_id":"order-valid"}`)
		for name, tc := range map[string]struct{ body, want string }{
			"mixed fields before a missing request ID": {`{"plan_state":"not_required","verify_stage":true}`, "plan_state must be the only policy field in its change"},
			"a missing request ID before the reason":   {`{"plan_state":"not_required"}`, "nonblank request_id is required"},
			"the reason of a change without a plan":    {`{"verify_stage":true,"request_id":"order-verify"}`, planActAtomicRouteReason},
		} {
			requirePlanActAtomicRefusal(t, name, planActsRequest(t, handler, http.MethodPost, "/v1/tasks/plan-order/policy", tc.body), http.StatusBadRequest, tc.want)
		}
	})

	// The review-only exception skips the claim check. It does not skip the
	// reason.
	t.Run("review exception", func(t *testing.T) {
		path := "/v1/tasks/plan-claimed/policy"
		requirePlanActAtomicRefusal(t, "a later round setting without a reason", planActsRequest(t, handler, http.MethodPost, path, `{"later_round_review":"full","request_id":"later-blank"}`), http.StatusBadRequest, planActAtomicRouteReason)
		requirePlanActAtomicRefusal(t, "another setting of a claimed task", planActsRequest(t, handler, http.MethodPost, path, `{"verify_stage":true,"reason":"x","request_id":"later-verify"}`), http.StatusConflict, "claimed attempt")
		if response := planActsRequest(t, handler, http.MethodPost, path, `{"later_round_review":"full","reason":"x","request_id":"later-reason"}`); response.Code != http.StatusOK {
			t.Fatalf("a later round setting of a claimed task: %d %s", response.Code, response.Body)
		}
	})

	t.Run("replay", func(t *testing.T) {
		seedPlanActsTask(t, st, "plan-replay", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement})
		requirePlanActAtomicRouteReplay(t, server, st, handler, "plan-replay", "/v1/tasks/plan-replay/policy", "task.setup.changed", map[string]any{"plan_state": "needed"})
	})
}

// planActAtomicRouteReason is the routes' answer to a blank reason. The store
// words the same refusal differently, so the text shows which check answered.
const planActAtomicRouteReason = "A nonblank reason is required. Nothing changed. Send the request again with a reason."

func requirePlanActAtomicRefusal(t *testing.T, name string, response *httptest.ResponseRecorder, status int, text string) {
	t.Helper()
	var body map[string]string
	if response.Code != status || json.Unmarshal(response.Body.Bytes(), &body) != nil || !strings.Contains(body["error"], text) {
		t.Fatalf("%s: %d %s, want %d with %q", name, response.Code, response.Body, status, text)
	}
}

// planActAtomicRouteState serializes everything that a plan act can write for
// one task.
func planActAtomicRouteState(t *testing.T, st store.Store, id string) string {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	var state []any
	add := func(value any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		state = append(state, value)
	}
	task, err := st.GetTask(ctx, id)
	add(task, err)
	for version := 1; ; version++ {
		spec, ok, err := st.GetSpecVersion(ctx, id, version)
		if err == nil && !ok {
			break
		}
		add(spec, err)
	}
	orders, err := st.ListTaskWorkOrdersStored(ctx, id)
	add(orders, err)
	events, err := st.ListEvents(ctx, id)
	add(events, err)
	jobs, err := st.ListJobs(ctx, id)
	add(jobs, err)
	return planActsJSON(t, state)
}

// planActAtomicLockStore counts the entries into the task side-effect lock.
type planActAtomicLockStore struct {
	store.Store
	entered *int
}

func (s planActAtomicLockStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	*s.entered++
	return s.Store.WithTaskSideEffectLock(ctx, taskID, fn)
}

// requirePlanActAtomicCredentialFirst checks that the route judges the caller
// before it reads the body. A malformed body answers a viewer with the
// refusal of the credential: 403 for a dashboard session without its request
// proof, and the hidden workspace's 404 for a token, because a viewer cannot
// operate gates. The same body answers an operator with 400, and the operator's
// valid body is accepted.
func requirePlanActAtomicCredentialFirst(t *testing.T, server *Server, st store.Store, path, valid string) {
	t.Helper()
	members := &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}, roles: map[string]map[string]core.WorkspaceRole{
		"viewer": {"demo": core.WorkspaceRoleViewer}, "operator": {"demo": core.WorkspaceRoleOperator}}}
	gated := NewServer(st)
	gated.ConfigProvider, gated.WorkOrders = server.ConfigProvider, server.WorkOrders
	gated.Workspaces, gated.Memberships = members, members
	gated.Credentials = staticCredentialVerifier{
		"viewer-session": {ID: "session_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession},
		"viewer-token":   {ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	handler := gated.Handler()
	for _, tc := range []struct {
		token, body string
		status      int
	}{
		{"viewer-session", `{`, http.StatusForbidden},
		{"viewer-token", `{`, http.StatusNotFound},
		{"operator-token", `{`, http.StatusBadRequest},
		{"operator-token", valid, http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, path+"?workspace_id=demo", strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer "+tc.token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("%s with body %.20s: %d %s, want %d", tc.token, tc.body, response.Code, response.Body, tc.status)
		}
		if tc.status == http.StatusNotFound && response.Body.String() != canonicalWorkspaceNotFoundBody() {
			t.Fatalf("%s: %s, want the hidden workspace", tc.token, response.Body)
		}
	}
}

// requirePlanActAtomicRouteReplay refuses a blank reason on a fresh and on a
// used request ID without entering the task lock, stores the trimmed reason
// once in an event of kind, and replays a retry with the same result.
func requirePlanActAtomicRouteReplay(t *testing.T, server *Server, st store.Store, handler http.Handler, id, path, kind string, fields map[string]any) {
	t.Helper()
	entered := 0
	watched := planActAtomicLockStore{st, &entered}
	server.Store, server.WorkOrders.Store = watched, watched
	t.Cleanup(func() { server.Store, server.WorkOrders.Store = st, st })
	post := func(requestID string, reason any) *httptest.ResponseRecorder {
		t.Helper()
		body := maps.Clone(fields)
		body["request_id"] = requestID
		if reason != nil {
			body["reason"] = reason
		}
		return planActsRequest(t, handler, http.MethodPost, path, planActsJSON(t, body))
	}
	refuse := func(requestID string) {
		t.Helper()
		before, locks := planActAtomicRouteState(t, st, id), entered
		for _, reason := range []any{nil, "", " \t\n "} {
			requirePlanActAtomicRefusal(t, fmt.Sprintf("request %s with reason %#v", requestID, reason), post(requestID, reason), http.StatusBadRequest, planActAtomicRouteReason)
			if entered != locks {
				t.Fatalf("request %s with reason %#v entered the task lock", requestID, reason)
			}
		}
		if after := planActAtomicRouteState(t, st, id); after != before {
			t.Fatalf("a blank reason wrote\n%s\nwant\n%s", after, before)
		}
	}
	refuse("fresh-" + id)
	first := post("used-"+id, "  the design changed\n")
	if first.Code != http.StatusOK || entered == 0 {
		t.Fatalf("a reasoned act: %d %s after %d lock entries", first.Code, first.Body, entered)
	}
	events, err := st.ListEvents(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), id)
	if err != nil {
		t.Fatal(err)
	}
	var recorded []string
	for _, event := range events {
		var payload struct {
			Reason    string `json:"reason"`
			RequestID string `json:"request_id"`
		}
		if event.Kind == kind && json.Unmarshal(event.Payload, &payload) == nil && payload.RequestID == "used-"+id {
			recorded = append(recorded, payload.Reason)
		}
	}
	if !slices.Equal(recorded, []string{"the design changed"}) {
		t.Fatalf("the %s events hold the reasons %q, want one trimmed reason", kind, recorded)
	}
	accepted := planActAtomicRouteState(t, st, id)
	if retry := post("used-"+id, "the design changed"); retry.Code != http.StatusOK || retry.Body.String() != first.Body.String() {
		t.Fatalf("retry: %d %s, want the first result %s", retry.Code, retry.Body, first.Body)
	}
	if conflict := post("used-"+id, "another reason"); conflict.Code != http.StatusConflict {
		t.Fatalf("a used request ID with another reason: %d %s", conflict.Code, conflict.Body)
	}
	if after := planActAtomicRouteState(t, st, id); after != accepted {
		t.Fatalf("a retry wrote\n%s\nwant\n%s", after, accepted)
	}
	refuse("used-" + id)
}

// TestAttachPlanRoute covers POST /v1/tasks/{id}/plan: the strict body, the
// intake plan rules, the 409s of component-plan-state invariant 5, the
// recorded version, and request-ID replay (req-task-plan-state AC-3.2).
func TestAttachPlanRoute(t *testing.T) {
	server, st, handler := policyHTTPFixture(t)
	seedPlanActsTask(t, st, "plan-attach", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement})
	seedPlanActsTask(t, st, "plan-completed", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanCompleted})
	seedPlanActsTask(t, st, "plan-claimed", planActsFixtureTask{state: core.TaskRunning, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement, claimed: true})
	commit := "0123456789abcdef0123456789abcdef01234567"
	body := func(fields map[string]any) string { return planActsJSON(t, fields) }
	valid := map[string]any{"plan": httpPlan, "base_commit": commit, "reason": "operator plan", "request_id": "attach-1", "pause_plan": true}
	for _, tc := range []struct {
		name, task, body string
		status           int
	}{
		{"unknown field", "plan-attach", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-1", "plan_approved": true}), http.StatusBadRequest},
		{"missing plan", "plan-attach", body(map[string]any{"reason": "x", "request_id": "a-2"}), http.StatusBadRequest},
		{"invalid plan", "plan-attach", body(map[string]any{"plan": "## Approach\nOnly an approach.", "reason": "x", "request_id": "a-3"}), http.StatusBadRequest},
		{"five sections without What changes", "plan-attach", body(map[string]any{"plan": fiveSectionHTTPPlan, "reason": "x", "request_id": "a-3b"}), http.StatusBadRequest},
		{"short base commit", "plan-attach", body(map[string]any{"plan": httpPlan, "base_commit": "abc123", "reason": "x", "request_id": "a-4"}), http.StatusBadRequest},
		{"blank request id", "plan-attach", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": ""}), http.StatusBadRequest},
		{"trailing json", "plan-attach", body(valid) + " {}", http.StatusBadRequest},
		{"claim field in the body", "plan-attach", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-5", "work_order_id": "o-1"}), http.StatusForbidden},
		{"null pause", "plan-attach", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-5b", "pause_plan": nil}), http.StatusBadRequest},
		{"fractional seats", "plan-attach", `{"plan":` + planActsJSON(t, httpPlan) + `,"reason":"x","request_id":"a-5c","review_seats":2.5}`, http.StatusBadRequest},
		{"zero seats", "plan-attach", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-5d", "review_seats": 0}), http.StatusBadRequest},
		{"claimed implement order", "plan-claimed", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-7"}), http.StatusConflict},
		{"claimed implement order", "plan-claimed", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-7"}), http.StatusConflict},
		{"unknown task", "plan-absent", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-8"}), http.StatusNotFound},
	} {
		response := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/"+tc.task+"/plan", tc.body)
		if response.Code != tc.status {
			t.Fatalf("%s: %d %s", tc.name, response.Code, response.Body)
		}
		if strings.Contains(tc.name, "What changes") && !strings.Contains(response.Body.String(), "What changes") {
			t.Fatalf("%s: refusal does not name the section: %s", tc.name, response.Body)
		}
	}
	// A client token ties the request to a work-order session, which never
	// attaches a plan.
	claimed := httptest.NewRequest(http.MethodPost, "/v1/tasks/plan-attach/plan", strings.NewReader(body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-9"})))
	claimed.Header.Set("Authorization", "Bearer user-token")
	claimed.Header.Set("X-Conveyor-Client-Token", "token")
	claimedResponse := httptest.NewRecorder()
	handler.ServeHTTP(claimedResponse, claimed)
	if claimedResponse.Code != http.StatusForbidden || !strings.Contains(claimedResponse.Body.String(), planActPersonRequired) {
		t.Fatalf("attach with a client token: %d %s", claimedResponse.Code, claimedResponse.Body)
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if _, ok, err := st.GetLatestSpecVersion(ctx, "plan-attach"); err != nil || ok {
		t.Fatalf("a refused attach recorded a plan version: ok=%t err=%v", ok, err)
	}
	// A completed plan is replaced in one step and starts ready, with its
	// review seat count on the new version.
	var replaced store.AttachPlanResult
	ready := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/plan-completed/plan", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "a-6", "review_seats": 2}))
	if ready.Code != http.StatusOK || json.Unmarshal(ready.Body.Bytes(), &replaced) != nil {
		t.Fatalf("replace a completed plan: %d %s", ready.Code, ready.Body)
	}
	if replaced.Task.PlanState != core.PlanCompleted || replaced.Task.NextStage != core.StageImplement || replaced.Task.State == core.TaskAwaiting {
		t.Fatalf("ready replacement result = %+v", replaced.Task)
	}
	if spec, ok, err := st.GetApprovedSpecVersion(ctx, "plan-completed"); err != nil || !ok || spec.Version != replaced.PlanVersion || spec.ReviewSeats == nil || *spec.ReviewSeats != 2 || spec.ApprovedAt.IsZero() {
		t.Fatalf("delivered plan = %+v ok=%t err=%v", spec, ok, err)
	}
	var first store.AttachPlanResult
	response := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/plan-attach/plan", body(valid))
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &first) != nil {
		t.Fatalf("attach: %d %s", response.Code, response.Body)
	}
	if first.PlanVersion != 1 || first.Task.State != core.TaskAwaiting || first.Task.GateKind != core.GateKindPlanApproval || first.Task.PlanState != core.PlanAwaitingApproval || len(first.CancelledWorkOrders) != 1 {
		t.Fatalf("attach result = %+v", first)
	}
	spec, ok, err := st.GetSpecVersion(ctx, "plan-attach", 1)
	if err != nil || !ok || spec.Origin != core.PlanOriginOperator || spec.BaseCommit == nil || *spec.BaseCommit != commit || spec.Approved {
		t.Fatalf("recorded plan version = %+v ok=%t err=%v", spec, ok, err)
	}
	if replay := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/plan-attach/plan", body(valid)); replay.Code != http.StatusOK || !strings.Contains(replay.Body.String(), `"plan_version":1`) {
		t.Fatalf("replay: %d %s", replay.Code, replay.Body)
	}
	changed := map[string]any{"plan": httpPlan, "reason": "another reason", "request_id": "attach-1"}
	if conflict := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/plan-attach/plan", body(changed)); conflict.Code != http.StatusConflict {
		t.Fatalf("reused request ID with different input: %d %s", conflict.Code, conflict.Body)
	}
	// An attach of a five-section plan that Conveyor accepted before plans
	// opened with What changes is not replayed: the plan rules run before the
	// request-ID lookup, so an identical retry is refused by name, and the
	// recorded version stays as it was with no new version
	// (component-plan-state invariants 2 and 5; req-readable-agent-text
	// AC-2.4).
	seedPlanActsTask(t, st, "plan-attach-earlier", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement})
	earlier := store.AttachPlanRequest{Pause: true, TaskID: "plan-attach-earlier", RequestID: "attach-earlier", Reason: "operator plan", Plan: fiveSectionHTTPPlan}
	personCtx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID("local-operator"), Role: core.ActorUser}), "demo")
	if accepted, attachErr := server.attachPlan(personCtx, earlier); attachErr != nil || accepted.PlanVersion != 1 {
		t.Fatalf("seed earlier attach = %+v err=%v", accepted, attachErr)
	}
	retry := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/plan-attach-earlier/plan", body(map[string]any{"plan": fiveSectionHTTPPlan, "reason": "operator plan", "request_id": "attach-earlier"}))
	if retry.Code != http.StatusBadRequest || !strings.Contains(retry.Body.String(), "What changes") {
		t.Fatalf("retry of an earlier five-section attach: %d %s", retry.Code, retry.Body)
	}
	recorded, ok, err := st.GetSpecVersion(ctx, "plan-attach-earlier", 1)
	if err != nil || !ok || recorded.Content != fiveSectionHTTPPlan || recorded.Approved {
		t.Fatalf("earlier plan version after retry = %+v ok=%t err=%v", recorded, ok, err)
	}
	if latest, ok, err := st.GetLatestSpecVersion(ctx, "plan-attach-earlier"); err != nil || !ok || latest.Version != 1 {
		t.Fatalf("retry recorded a new plan version: %+v ok=%t err=%v", latest, ok, err)
	}
	// The blank reason comes last among the body checks, so an earlier refusal
	// keeps its own text, an identical retry of an earlier plan included.
	t.Run("order", func(t *testing.T) {
		seedPlanActsTask(t, st, "plan-attach-order", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired})
		requirePlanActAtomicCredentialFirst(t, server, st, "/v1/tasks/plan-attach-order/plan", body(map[string]any{"plan": httpPlan, "reason": "x", "request_id": "order-valid-attach"}))
		for name, tc := range map[string]struct {
			fields map[string]any
			want   string
		}{
			"a missing request ID":        {map[string]any{"plan": httpPlan}, "nonblank request_id is required"},
			"a missing plan":              {map[string]any{"request_id": "o-1"}, "plan is required"},
			"an invalid plan":             {map[string]any{"plan": "## Approach\nOnly an approach.", "request_id": "o-2"}, "invalid plan: "},
			"an earlier five-section one": {map[string]any{"plan": fiveSectionHTTPPlan, "request_id": "attach-earlier"}, "What changes"},
			"a short base commit":         {map[string]any{"plan": httpPlan, "base_commit": "abc123", "request_id": "o-3"}, "base_commit must be a full commit ID"},
			"an unknown task":             {map[string]any{"plan": httpPlan, "request_id": "o-4"}, planActAtomicRouteReason},
		} {
			path := "/v1/tasks/plan-attach-earlier/plan"
			if name == "an unknown task" {
				path = "/v1/tasks/plan-absent/plan"
			}
			requirePlanActAtomicRefusal(t, name, planActsRequest(t, handler, http.MethodPost, path, body(tc.fields)), http.StatusBadRequest, tc.want)
		}
	})
	t.Run("replay", func(t *testing.T) {
		seedPlanActsTask(t, st, "plan-attach-reason", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement})
		requirePlanActAtomicRouteReplay(t, server, st, handler, "plan-attach-reason", "/v1/tasks/plan-attach-reason/plan", "spec.version_created", map[string]any{"plan": httpPlan})
	})
}

// TestPlanActsMatchWhatTheRoutesAccept reads plan_acts on GET /v1/tasks/{id}
// and the task detail read for tasks standing in each effects-table row, then
// posts each act to its route on an identical task: a flag is true exactly
// when the route accepts the act (component-plan-state invariant 6; DEC-61).
func TestPlanActsMatchWhatTheRoutesAccept(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	seeds := map[string]planActsFixtureTask{
		"triage":            {state: core.TaskQueued, next: core.StageTriage, planState: core.PlanNeeded},
		"plan-queued":       {state: core.TaskQueued, next: core.StageSpec, planState: core.PlanNeeded, order: core.StageSpec},
		"plan-claimed":      {state: core.TaskRunning, next: core.StageSpec, planState: core.PlanNeeded, order: core.StageSpec, claimed: true},
		"implement-queued":  {state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement},
		"implement-claimed": {state: core.TaskRunning, next: core.StageImplement, planState: core.PlanCompleted, order: core.StageImplement, claimed: true},
		"review":            {state: core.TaskQueued, next: core.StageReview, planState: core.PlanNotRequired},
		"parked":            {state: core.TaskParked, next: core.StageImplement, planState: core.PlanNotRequired},
	}
	type acts struct {
		SetNeeded      bool `json:"set_needed"`
		SetNotRequired bool `json:"set_not_required"`
		Attach         bool `json:"attach"`
	}
	read := func(t *testing.T, path string, field func(map[string]json.RawMessage) json.RawMessage) acts {
		t.Helper()
		response := planActsRequest(t, handler, http.MethodGet, path, "")
		var item map[string]json.RawMessage
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &item) != nil {
			t.Fatalf("GET %s: %d %s", path, response.Code, response.Body)
		}
		var got acts
		raw := field(item)
		if raw == nil || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("GET %s carries no plan_acts: %s", path, response.Body)
		}
		return got
	}
	for name, seed := range seeds {
		t.Run(name, func(t *testing.T) {
			id := "acts-" + name
			seedPlanActsTask(t, st, id, seed)
			offered := read(t, "/v1/tasks/"+id, func(item map[string]json.RawMessage) json.RawMessage { return item["plan_acts"] })
			detail := read(t, "/v1/tasks/"+id+"/activity", func(item map[string]json.RawMessage) json.RawMessage { return item["plan_acts"] })
			if offered != detail {
				t.Fatalf("task read plan_acts %+v differ from the detail read %+v", offered, detail)
			}
			for act, accepted := range map[string]bool{"needed": offered.SetNeeded, "not_required": offered.SetNotRequired, "attach": offered.Attach} {
				twin := fmt.Sprintf("%s-%s", id, act)
				seedPlanActsTask(t, st, twin, seed)
				path, payload := "/v1/tasks/"+twin+"/policy", planActsJSON(t, map[string]any{"plan_state": act, "reason": "probe", "request_id": twin})
				if act == "attach" {
					path, payload = "/v1/tasks/"+twin+"/plan", planActsJSON(t, map[string]any{"plan": httpPlan, "reason": "probe", "request_id": twin})
				}
				response := planActsRequest(t, handler, http.MethodPost, path, payload)
				if (response.Code == http.StatusOK) != accepted {
					t.Fatalf("%s offered=%t but the route answered %d %s", act, accepted, response.Code, response.Body)
				}
				if !accepted && response.Code != http.StatusConflict {
					t.Fatalf("%s refused with %d, want 409: %s", act, response.Code, response.Body)
				}
			}
		})
	}
}

// TestTaskListPlanStateFilter covers the plan_state filter's parsing on
// GET /v1/tasks: repeated values select any listed state and an unknown value
// answers 400 (component-http-api invariant 20).
func TestTaskListPlanStateFilter(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	seedPlanActsTask(t, st, "filter-needed", planActsFixtureTask{state: core.TaskQueued, next: core.StageTriage, planState: core.PlanNeeded})
	seedPlanActsTask(t, st, "filter-none", planActsFixtureTask{state: core.TaskQueued, next: core.StageTriage, planState: core.PlanNotRequired})
	seedPlanActsTask(t, st, "filter-done", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanCompleted})
	for _, bad := range []string{"bogus", "not-required", "NEEDED"} {
		if response := planActsRequest(t, handler, http.MethodGet, "/v1/tasks?plan_state="+bad, ""); response.Code != http.StatusBadRequest {
			t.Fatalf("plan_state=%s: %d %s", bad, response.Code, response.Body)
		}
	}
	response := planActsRequest(t, handler, http.MethodGet, "/v1/tasks?plan_state=needed&plan_state=completed", "")
	var rows []struct {
		ID        string         `json:"id"`
		PlanState core.PlanState `json:"plan_state"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rows) != nil {
		t.Fatalf("filtered list: %d %s", response.Code, response.Body)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.ID] = true
	}
	if len(rows) != 2 || !got["filter-needed"] || !got["filter-done"] || response.Header().Get("X-Conveyor-Total") != "2" {
		t.Fatalf("filtered rows = %+v total=%q", rows, response.Header().Get("X-Conveyor-Total"))
	}
}

// TestPlanStatusAfterPlanRerouteIsNotPending keeps an unapproved version that
// an operator rerouted off the plan approval gate from reading as pending at
// the gate (component-plan-state invariant 4).
func TestPlanStatusAfterPlanRerouteIsNotPending(t *testing.T) {
	events := []core.Event{
		{Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"command": core.TaskGateSpec})},
		{Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"command": core.TaskPlanReroute})},
	}
	if status := taskPlanStatusFor(core.Task{State: core.TaskQueued, NextStage: core.StageImplement}, core.SpecVersion{Version: 1}, true, events); status.State != taskPlanRedirected {
		t.Fatalf("rerouted plan status = %+v", status)
	}
}

// TestPlanStatusFollowsThePlanState reads an unapproved latest version as
// pending at the plan approval gate, and elsewhere only while the plan state
// is awaiting_approval (component-plan-state invariants 4, 5, and 7).
func TestPlanStatusFollowsThePlanState(t *testing.T) {
	gateSpec := []core.Event{{Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"command": core.TaskGateSpec})}}
	for _, tc := range []struct {
		name string
		task core.Task
		want string
	}{
		{"at the plan gate", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, PlanState: core.PlanAwaitingApproval}, taskPlanPendingGate},
		{"attached before triage", core.Task{State: core.TaskRunning, NextStage: core.StageTriage, PlanState: core.PlanAwaitingApproval}, taskPlanPendingGate},
		{"rerouted then job failure", core.Task{State: core.TaskAwaiting, GateKind: core.GateKindJobFailure, PlanState: core.PlanNotRequired}, taskPlanRedirected},
		{"attached then not_required", core.Task{State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanNotRequired}, taskPlanRedirected},
		{"returned to planning", core.Task{State: core.TaskQueued, NextStage: core.StageSpec, PlanState: core.PlanNeeded}, taskPlanRedirected},
	} {
		if status := taskPlanStatusFor(tc.task, core.SpecVersion{Version: 1}, true, gateSpec); status.State != tc.want {
			t.Fatalf("%s: status = %+v, want %s", tc.name, status, tc.want)
		}
	}
}
