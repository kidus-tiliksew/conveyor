package httpapi

import (
	"encoding/json"
	"net/http"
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
