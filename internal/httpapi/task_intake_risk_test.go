package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// req-risk-based-review REQ-1, AC-1.1, AC-1.5: REST intake freezes the
// workspace risk policy into the task by value; a later workspace edit
// leaves the filed task's frozen policy unchanged. A task filed with no
// policy freezes none, and a policy named in the intake request is never
// read.
func TestRESTIntakeFreezesRiskPolicy(t *testing.T) {
	document := contextualWorkspaceDocument()
	backend := &fakeWorkspaceConfigStore{record: config.VersionedDocument{Document: document, Version: 1}}
	st := store.NewMemory()
	s := NewServer(st)
	s.BearerToken = "token"
	s.Deployment = &config.Config{Workspace: "demo", Database: config.Database{Backend: "memory"}}
	s.ConfigStore = backend
	s.ConfigProvider = func(context.Context) (*config.Config, error) {
		saved := backend.record.Document
		return &config.Config{Workspace: "demo", Execution: saved.Execution, Repos: saved.Repos, RiskPolicy: saved.RiskPolicy.Clone(), Database: config.Database{Backend: "memory"}}, nil
	}
	s.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Risk policy freeze", nil }
	h := s.Handler()
	serve := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		return response
	}
	createTask := func() core.Task {
		t.Helper()
		response := serve(http.MethodPost, "/v1/tasks", `{"body":"risk policy freeze","repo":"conveyor"}`, map[string]string{"Content-Type": "application/json"})
		if response.Code != http.StatusCreated {
			t.Fatalf("create status=%d body=%s", response.Code, response.Body)
		}
		var task core.Task
		if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetTask(store.WithWorkspace(t.Context(), "demo"), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	save := func(risk string) {
		t.Helper()
		next := backend.record.Document
		next.RiskPolicy = nil
		data, err := json.Marshal(map[string]any{"document": next})
		if err != nil {
			t.Fatal(err)
		}
		body := strings.Replace(string(data), `"document":{`, `"document":{"risk_policy":`+risk+`,`, 1)
		if risk == "" {
			body = string(data)
		}
		put := serve(http.MethodPut, "/v1/workspace/config", body, map[string]string{"If-Match": jsonInt(backend.record.Version)})
		if put.Code != http.StatusOK {
			t.Fatalf("PUT status=%d body=%s", put.Code, put.Body)
		}
	}

	if plain := createTask(); plain.SetupContract.Risk != nil {
		t.Fatalf("task filed without a policy froze %+v", plain.SetupContract.Risk)
	}
	// Risk is no intake input: a request naming one freezes only the
	// workspace's value, here none.
	supplied := serve(http.MethodPost, "/v1/tasks", `{"body":"x","repo":"conveyor","risk_policy":{"mode":"enforce"},"risk":{"mode":"enforce"}}`, map[string]string{"Content-Type": "application/json"})
	if supplied.Code != http.StatusCreated || strings.Contains(supplied.Body.String(), `"risk"`) {
		t.Fatalf("intake read a supplied risk policy: status=%d body=%s", supplied.Code, supplied.Body)
	}

	// A task filed after a save with no mode freezes record with the full table,
	// and a later save leaves the whole filed task as it was.
	for _, tc := range []struct {
		raw   string
		tiers riskpolicy.Table
	}{
		{`{}`, riskpolicy.DefaultTable()},
		{`{"tiers":{"low":{"agent_reviews":2,"human_approvals":0},"medium":{"agent_reviews":3,"human_approvals":1},"high":{"agent_reviews":4,"human_approvals":2}}}`, riskpolicy.Table{
			Low: riskpolicy.Requirement{AgentReviews: 2}, Medium: riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 1}, High: riskpolicy.Requirement{AgentReviews: 4, HumanApprovals: 2},
		}},
	} {
		save(tc.raw)
		recorded := createTask()
		if want := (riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: tc.tiers}); recorded.SetupContract.Risk == nil || *recorded.SetupContract.Risk != want {
			t.Fatalf("task filed after saving %s froze %+v, want %+v", tc.raw, recorded.SetupContract.Risk, want)
		}
		// The store returns a task that shares its frozen policy with the stored
		// one, so the bytes are what shows an edit in place.
		recordedBytes, err := json.Marshal(recorded)
		if err != nil {
			t.Fatal(err)
		}
		save(`{"mode":"enforce"}`)
		again, err := st.GetTask(store.WithWorkspace(t.Context(), "demo"), recorded.ID)
		if err != nil || !reflect.DeepEqual(again, recorded) {
			t.Fatalf("a later save changed the filed task to %+v, want %+v, err=%v", again, recorded, err)
		}
		if againBytes, err := json.Marshal(again); err != nil || !bytes.Equal(againBytes, recordedBytes) {
			t.Fatalf("a later save changed the stored task:\n%s\nwant:\n%s\nerr=%v", againBytes, recordedBytes, err)
		}
		if enforced := createTask(); enforced.SetupContract.Risk == nil || enforced.SetupContract.Risk.Mode != riskpolicy.ModeEnforce {
			t.Fatalf("the later save did not reach a new task: %+v", enforced.SetupContract.Risk)
		}
	}

	save(`{"mode":"enforce"}`)
	filed := createTask()
	want := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
	if filed.SetupContract.Risk == nil || *filed.SetupContract.Risk != want {
		t.Fatalf("filed task froze %+v, want %+v", filed.SetupContract.Risk, want)
	}
	save(`{"mode":"record","tiers":{"low":{"agent_reviews":2,"human_approvals":2},"medium":{"agent_reviews":2,"human_approvals":2},"high":{"agent_reviews":4,"human_approvals":3}}}`)
	unchanged, err := st.GetTask(store.WithWorkspace(t.Context(), "demo"), filed.ID)
	if err != nil || unchanged.SetupContract.Risk == nil || *unchanged.SetupContract.Risk != want {
		t.Fatalf("workspace edit changed the filed task's risk policy: %+v err=%v", unchanged.SetupContract.Risk, err)
	}
	if later := createTask(); later.SetupContract.Risk == nil || later.SetupContract.Risk.Mode != riskpolicy.ModeRecord || later.SetupContract.Risk.Tiers.High.AgentReviews != 4 {
		t.Fatalf("task filed after the edit froze %+v", later.SetupContract.Risk)
	}
}

func jsonInt(value int64) string {
	data, _ := json.Marshal(value)
	return string(data)
}
