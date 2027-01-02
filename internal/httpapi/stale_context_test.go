package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The route reach table names every mounted route. The policy read takes the
// workspace view guard and its change the manage guard. The acknowledgement
// takes the task route's view guard and then operate_gates.
func init() {
	fa2ddeReached = append(fa2ddeReached,
		struct {
			guards []core.Capability
			routes string
		}{[]core.Capability{core.CapabilityViewWorkspace}, `
		GET /v1/workspaces/{workspace_id}/stale-context-policy`},
		struct {
			guards []core.Capability
			routes string
		}{[]core.Capability{core.CapabilityManageWorkspace}, `
		PUT /v1/workspaces/{workspace_id}/stale-context-policy`},
		struct {
			guards []core.Capability
			routes string
		}{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityOperateGates}, `
		POST /v1/tasks/{id}/ack-stale`})
}

// TestStaleContextRoutes walks the stale-context routes: the workspace policy
// read and change, the stale task filter, the task read, and a person's
// acknowledgement with its older-revision refusal and its repeat.
func TestStaleContextRoutes(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	const designID = "stale-route-design"
	content := func(version string) string {
		return "# Stale route " + version + "\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - internal/**\n```"
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: designID, Title: "Stale route", Category: "Component design"}, core.SystemDesignVersion{Content: content("v1"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, designID, 1, 0); err != nil {
		t.Fatal(err)
	}
	seedPlanActsTask(t, st, "stale-route", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired, order: core.StageImplement})
	seedPlanActsTask(t, st, "clean-route", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired})
	for _, id := range []string{"stale-route", "clean-route"} {
		if _, err := st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{designID}}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: designID, Content: content("v2"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, designID, 2, 1); err != nil {
		t.Fatal(err)
	}
	// The clean task accepts the change first, so only one task stays stale.
	found, err := st.StaleContextForTasks(ctx, []string{"clean-route"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.AcknowledgeStaleContext(ctx, "clean-route", found["clean-route"].Revision); err != nil {
		t.Fatal(err)
	}

	policy := planActsRequest(t, handler, http.MethodGet, "/v1/workspaces/demo/stale-context-policy", "")
	if policy.Code != http.StatusOK || !json.Valid(policy.Body.Bytes()) {
		t.Fatalf("policy read: %d %s", policy.Code, policy.Body)
	}
	var setting core.StaleContextPolicySetting
	_ = json.Unmarshal(policy.Body.Bytes(), &setting)
	if setting.Policy != core.StaleContextWarn {
		t.Fatalf("absent policy = %+v, want warn", setting)
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"unknown value", `{"policy":"sometimes"}`, http.StatusBadRequest},
		{"unknown member", `{"policy":"block","crate_id":"c"}`, http.StatusBadRequest},
		{"block", `{"policy":"block"}`, http.StatusOK},
		{"warn", `{"policy":"warn"}`, http.StatusOK},
	} {
		if response := planActsRequest(t, handler, http.MethodPut, "/v1/workspaces/demo/stale-context-policy", tc.body); response.Code != tc.status {
			t.Fatalf("policy %s: %d %s", tc.name, response.Code, response.Body)
		}
	}

	if response := planActsRequest(t, handler, http.MethodGet, "/v1/tasks?stale=maybe", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("stale=maybe: %d %s", response.Code, response.Body)
	}
	list := planActsRequest(t, handler, http.MethodGet, "/v1/tasks?stale=true&repository=conveyor", "")
	var rows []struct {
		ID           string             `json:"id"`
		StaleContext *core.StaleContext `json:"stale_context"`
	}
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &rows) != nil {
		t.Fatalf("stale list: %d %s", list.Code, list.Body)
	}
	if len(rows) != 1 || rows[0].ID != "stale-route" || rows[0].StaleContext == nil || list.Header().Get("X-Conveyor-Total") != "1" {
		t.Fatalf("stale rows = %+v total=%q", rows, list.Header().Get("X-Conveyor-Total"))
	}
	read := planActsRequest(t, handler, http.MethodGet, "/v1/tasks/stale-route", "")
	var task struct {
		StaleContext *core.StaleContext `json:"stale_context"`
	}
	if read.Code != http.StatusOK || json.Unmarshal(read.Body.Bytes(), &task) != nil || task.StaleContext == nil {
		t.Fatalf("task read: %d %s", read.Code, read.Body)
	}
	want := core.StaleContextChange{Kind: core.StaleContextSystemDesign, ID: designID, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}
	if len(task.StaleContext.Changes) != 1 || task.StaleContext.Changes[0] != want || task.StaleContext.Policy != core.StaleContextWarn {
		t.Fatalf("task stale context = %+v", task.StaleContext)
	}

	for _, tc := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"blank revision", `{"revision":""}`, http.StatusBadRequest, ""},
		{"claim fields", `{"revision":"x","work_order_id":"o","session_id":"s"}`, http.StatusBadRequest, ""},
		{"older revision", `{"revision":"older"}`, http.StatusConflict, core.StaleContextRevisionRefusalCode},
	} {
		response := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/stale-route/ack-stale", tc.body)
		if response.Code != tc.status || (tc.code != "" && response.Header().Get(refusalErrorCodeHeader) != tc.code) {
			t.Fatalf("ack %s: %d %s", tc.name, response.Code, response.Body)
		}
	}
	if response := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/absent/ack-stale", `{"revision":"x"}`); response.Code != http.StatusNotFound {
		t.Fatalf("ack of a missing task: %d %s", response.Code, response.Body)
	}
	ack := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/stale-route/ack-stale", `{"revision":"`+task.StaleContext.Revision+`"}`)
	var result core.StaleContextAcknowledgement
	if ack.Code != http.StatusOK || json.Unmarshal(ack.Body.Bytes(), &result) != nil || !result.Changed || len(result.Cleared) != 1 {
		t.Fatalf("ack: %d %s", ack.Code, ack.Body)
	}
	again := planActsRequest(t, handler, http.MethodPost, "/v1/tasks/stale-route/ack-stale", `{"revision":"`+task.StaleContext.Revision+`"}`)
	if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &result) != nil || result.Changed {
		t.Fatalf("repeated ack: %d %s", again.Code, again.Body)
	}
	if list = planActsRequest(t, handler, http.MethodGet, "/v1/tasks?stale=true", ""); list.Code != http.StatusOK || list.Header().Get("X-Conveyor-Total") != "0" {
		t.Fatalf("stale list after ack: %d %s", list.Code, list.Body)
	}
}

// staleRouteDesign makes a design at version 1, attaches it to each task, and
// confirms version 2, so every listed task is stale.
func staleRouteDesign(t *testing.T, st store.Store, id string, tasks ...string) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	content := func(version string) string {
		return "# " + id + " " + version + "\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - internal/**\n```"
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Component design"}, core.SystemDesignVersion{Content: content("v1"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, id, 1, 0); err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if _, err := st.UpdateTaskContext(ctx, task, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{id}}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: id, Content: content("v2"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, id, 2, 1); err != nil {
		t.Fatal(err)
	}
}

func staleOf(t *testing.T, st store.Store, id string) (core.StaleContext, bool) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	found, err := st.StaleContextForTasks(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	stale, ok := found[id]
	return stale, ok
}

// TestStaleContextPlanActsAndRemedies proves that both task detail reads offer
// the replacement plan act for a stale task with an approved plan and not for
// a clean one, that a viewer is refused both remedies with nothing changed,
// that a refused replacement or an older revision changes nothing, and that a
// person who may decide gates clears the flag with a replacement plan.
func TestStaleContextPlanActsAndRemedies(t *testing.T) {
	server, st, handler := policyHTTPFixture(t)
	seedPlanActsTask(t, st, "stale-done", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanCompleted, order: core.StageImplement})
	seedPlanActsTask(t, st, "clean-done", planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanCompleted})
	staleRouteDesign(t, st, "stale-acts-design", "stale-done", "clean-done")
	clean, _ := staleOf(t, st, "clean-done")
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if _, err := st.AcknowledgeStaleContext(ctx, "clean-done", clean.Revision); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		task   string
		attach bool
	}{{"stale-done", true}, {"clean-done", false}} {
		for _, path := range []string{"/v1/tasks/" + tc.task, "/v1/tasks/" + tc.task + "/activity", "/v1/tasks/" + tc.task + "/activity?view=bounded"} {
			response := planActsRequest(t, handler, http.MethodGet, path, "")
			var read struct {
				PlanActs store.PlanActs `json:"plan_acts"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &read) != nil || read.PlanActs.Attach != tc.attach {
				t.Fatalf("%s: %d plan_acts=%+v, want attach %v", path, response.Code, read.PlanActs, tc.attach)
			}
		}
	}

	members := &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}, roles: map[string]map[string]core.WorkspaceRole{
		"viewer": {"demo": core.WorkspaceRoleViewer}, "operator": {"demo": core.WorkspaceRoleOperator}}}
	gated := NewServer(st)
	gated.ConfigProvider, gated.WorkOrders = server.ConfigProvider, server.WorkOrders
	gated.Workspaces, gated.Memberships = members, members
	gated.Credentials = staticCredentialVerifier{
		"viewer-token":   {ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	gatedHandler := gated.Handler()
	send := func(token, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path+"?workspace_id=demo", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		gatedHandler.ServeHTTP(response, request)
		return response
	}
	before, _ := staleOf(t, st, "stale-done")
	plan := planActsJSON(t, map[string]any{"plan": httpPlan, "reason": "replace the stale plan", "request_id": "stale-replace-1"})
	for _, tc := range []struct {
		name, token, path, body string
		status                  int
	}{
		{"viewer acknowledgement", "viewer-token", "/v1/tasks/stale-done/ack-stale", `{"revision":"` + before.Revision + `"}`, http.StatusNotFound},
		{"viewer replacement", "viewer-token", "/v1/tasks/stale-done/plan", plan, http.StatusNotFound},
		{"older revision", "operator-token", "/v1/tasks/stale-done/ack-stale", `{"revision":"older"}`, http.StatusConflict},
		{"refused replacement", "operator-token", "/v1/tasks/stale-done/plan", planActsJSON(t, map[string]any{"plan": "## Approach\nOnly an approach.", "reason": "x", "request_id": "stale-replace-0"}), http.StatusBadRequest},
	} {
		if response := send(tc.token, tc.path, tc.body); response.Code != tc.status {
			t.Fatalf("%s: %d %s, want %d", tc.name, response.Code, response.Body, tc.status)
		}
		if after, ok := staleOf(t, st, "stale-done"); !ok || after.Revision != before.Revision {
			t.Fatalf("%s changed the stale context: %+v %v", tc.name, after, ok)
		}
	}
	if response := send("operator-token", "/v1/tasks/stale-done/plan", plan); response.Code != http.StatusOK {
		t.Fatalf("operator replacement: %d %s", response.Code, response.Body)
	}
	if after, ok := staleOf(t, st, "stale-done"); ok {
		t.Fatalf("a replacement plan kept the stale context: %+v", after)
	}
}

// TestStaleContextMCPMatchesHTTP compares the agent tool's stale list with the
// REST stale filter under mixed filters and across pages, under both policies.
func TestStaleContextMCPMatchesHTTP(t *testing.T) {
	server, st, handler := policyHTTPFixture(t)
	members := &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}, roles: map[string]map[string]core.WorkspaceRole{"operator": {"demo": core.WorkspaceRoleOperator}}}
	agentServer := NewServer(st)
	agentServer.ConfigProvider, agentServer.WorkOrders = server.ConfigProvider, server.WorkOrders
	agentServer.Workspaces, agentServer.Memberships = members, members
	agentServer.Credentials = staticCredentialVerifier{"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	agentHandler := agentServer.Handler()
	ids := []string{"stale-mix-a", "stale-mix-b", "stale-mix-c", "clean-mix-d"}
	for _, id := range ids {
		seedPlanActsTask(t, st, id, planActsFixtureTask{state: core.TaskQueued, next: core.StageImplement, planState: core.PlanNotRequired})
	}
	staleRouteDesign(t, st, "stale-mix-design", "stale-mix-a", "stale-mix-b", "stale-mix-c")
	for _, policy := range []string{"warn", "block"} {
		if response := planActsRequest(t, handler, http.MethodPut, "/v1/workspaces/demo/stale-context-policy", `{"policy":"`+policy+`"}`); response.Code != http.StatusOK {
			t.Fatalf("policy %s: %d %s", policy, response.Code, response.Body)
		}
		rest := map[string]core.StaleContext{}
		for offset := 0; offset < 5; offset++ {
			response := planActsRequest(t, handler, http.MethodGet, "/v1/tasks?stale=true&q=mix&state=queued&limit=1&offset="+strconv.Itoa(offset), "")
			var rows []struct {
				ID           string             `json:"id"`
				StaleContext *core.StaleContext `json:"stale_context"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rows) != nil || response.Header().Get("X-Conveyor-Total") != "3" {
				t.Fatalf("page %d: %d total=%q %s", offset, response.Code, response.Header().Get("X-Conveyor-Total"), response.Body)
			}
			for _, row := range rows {
				if row.StaleContext == nil {
					t.Fatalf("page %d: row %s has no stale context", offset, row.ID)
				}
				rest[row.ID] = *row.StaleContext
			}
		}
		text, isError := mcpToolCall(t, agentHandler, "operator-token", "list_tasks", map[string]any{"workspace_id": "demo", "stale": true, "query": "mix"})
		if isError {
			t.Fatalf("list_tasks: %s", text)
		}
		var listed struct {
			Items []struct {
				ID           string             `json:"id"`
				StaleContext *core.StaleContext `json:"stale_context"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(text), &listed); err != nil {
			t.Fatalf("list_tasks body: %v in %s", err, text)
		}
		agent := map[string]core.StaleContext{}
		for _, item := range listed.Items {
			if item.StaleContext != nil {
				agent[item.ID] = *item.StaleContext
			}
		}
		if len(rest) != 3 || !reflect.DeepEqual(rest, agent) {
			t.Fatalf("%s: REST %+v, agent tool %+v", policy, rest, agent)
		}
		for id, stale := range rest {
			if string(stale.Policy) != policy {
				t.Fatalf("%s: task %s policy %s", policy, id, stale.Policy)
			}
		}
	}
}
