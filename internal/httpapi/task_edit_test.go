package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

const taskEditSecret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"

type taskEditFixture struct {
	st      store.Store
	ctx     context.Context
	handler http.Handler
	server  *Server
}

func newTaskEditFixture(t *testing.T) taskEditFixture {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	membership := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo", Name: "Demo"}},
		roles:      map[string]map[string]core.WorkspaceRole{"usr_edit": {"demo": core.WorkspaceRoleOperator}},
	}
	server := NewServer(st)
	server.Workspaces, server.Memberships = membership, membership
	server.Repos = []string{"conveyor", "website"}
	server.Credentials = staticCredentialVerifier{
		"operator-token": {ID: "pat_edit", OwnerUserID: "usr_edit", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	return taskEditFixture{st: st, ctx: ctx, handler: server.Handler(), server: server}
}

func (f taskEditFixture) task(t *testing.T, id string, state core.TaskState) core.Task {
	t.Helper()
	task := core.Task{ID: id, Workspace: "demo", Repo: "conveyor", Title: "Original title", Body: "Original body",
		BaseBranch: "main", Branch: gitx.BranchName(id), State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	return task
}

func (f taskEditFixture) patch(t *testing.T, taskID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPatch, "/v1/tasks/"+taskID+"?workspace_id=demo", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func TestEditTaskHTTP(t *testing.T) {
	f := newTaskEditFixture(t)
	task := f.task(t, "edit-http", core.TaskQueued)
	requirement, version, err := f.st.CreateRequirement(f.ctx, core.Requirement{ID: "req-edit-http", Title: "Edit"}, core.RequirementVersion{Content: "# Edit", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Edit tasks."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.ConfirmRequirementVersion(f.ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}

	rec := f.patch(t, task.ID, `{"request_id":"edit-1","reason":"Fix the target `+taskEditSecret+`","title":"Edited `+taskEditSecret+`","body":"Edited body","repo":"website","add_requirement_ids":["req-edit-http"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		RequestID string                     `json:"request_id"`
		Task      core.Task                  `json:"task"`
		Changes   map[string]json.RawMessage `json:"changes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.RequestID != "edit-1" || response.Task.Repo != "website" || response.Task.BaseBranch != "main" || response.Task.Body != "Edited body" {
		t.Fatalf("response = %s", rec.Body.String())
	}
	for _, field := range []string{"title", "body", "repo", "requirement_ids"} {
		if _, ok := response.Changes[field]; !ok {
			t.Fatalf("changes lack %s: %s", field, rec.Body.String())
		}
	}
	stored, err := f.st.GetTask(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.Title, taskEditSecret) || !strings.HasPrefix(stored.Title, "Edited ") {
		t.Fatalf("stored title %q keeps the secret", stored.Title)
	}
	events, err := f.st.ListEvents(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	edited := events[len(events)-1]
	if edited.Kind != store.TaskEditedEvent || edited.ActorID != store.UserActorID("usr_edit") {
		t.Fatalf("last event = %+v", edited)
	}
	if strings.Contains(string(edited.Payload), taskEditSecret) || strings.Contains(string(edited.Payload), "Edited body") {
		t.Fatalf("audit payload holds a secret or the body: %s", edited.Payload)
	}
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(edited.Payload, &payload); err != nil || !strings.HasPrefix(payload.Reason, "Fix the target ") {
		t.Fatalf("audit reason = %q err=%v", payload.Reason, err)
	}

	for name, tc := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"unknown field":     {`{"request_id":"r","reason":"x","state":"merged"}`, http.StatusBadRequest, store.TaskEditInvalid},
		"no field":          {`{"request_id":"r","reason":"x"}`, http.StatusBadRequest, store.TaskEditInvalid},
		"no reason":         {`{"request_id":"r","title":"x"}`, http.StatusBadRequest, store.TaskEditInvalid},
		"unknown repo":      {`{"request_id":"r","reason":"x","repo":"nowhere"}`, http.StatusBadRequest, "unknown_repo"},
		"missing link":      {`{"request_id":"r","reason":"x","add_requirement_ids":["req-missing"]}`, http.StatusBadRequest, "invalid_context_reference"},
		"reused request ID": {`{"request_id":"edit-1","reason":"x","title":"Other"}`, http.StatusConflict, "request_id_conflict"},
	} {
		t.Run(name, func(t *testing.T) {
			before, _ := f.st.ListEvents(f.ctx, task.ID)
			rec := f.patch(t, task.ID, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			assertJSONError(t, rec, tc.code)
			after, _ := f.st.ListEvents(f.ctx, task.ID)
			if len(after) != len(before) {
				t.Fatalf("a refused edit wrote %d events", len(after)-len(before))
			}
		})
	}

	// A secret in the request ID or a branch name never reaches the stored
	// audit event, and the task row keeps the real branch.
	secretBase := "release/" + taskEditSecret
	rec = f.patch(t, task.ID, `{"request_id":"retry-`+taskEditSecret+`","reason":"Move the base.","base_branch":"`+secretBase+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("base edit status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), taskEditSecret) {
		t.Fatalf("the answer holds the secret: %s", rec.Body.String())
	}
	moved, err := f.st.GetTask(f.ctx, task.ID)
	if err != nil || moved.BaseBranch != secretBase {
		t.Fatalf("stored base branch = %q err=%v", moved.BaseBranch, err)
	}
	events, err = f.st.ListEvents(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if last := events[len(events)-1]; last.Kind != store.TaskEditedEvent || strings.Contains(string(last.Payload), taskEditSecret) {
		t.Fatalf("stored audit event = %s %s", last.Kind, last.Payload)
	}

	missing := f.patch(t, "edit-missing", `{"request_id":"r","reason":"x","title":"x"}`)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing task status=%d body=%s", missing.Code, missing.Body.String())
	}
}

func TestEditTaskHTTPRefusesOnceWorkStarted(t *testing.T) {
	f := newTaskEditFixture(t)
	task := f.task(t, "edit-claimed", core.TaskRunning)
	orderID, now := task.ID+"-implement-1", time.Now().UTC()
	if err := f.st.CreateJob(f.ctx, core.Job{ID: orderID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.CreateWorkOrder(f.ctx, f.st, core.WorkOrder{ID: orderID, TaskID: task.ID, JobID: orderID, Stage: core.StageImplement, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(f.ctx, f.st, orderID, core.WorkOrderClaim{ClaimantID: "run:edit", SessionID: "session-edit", ClientToken: "token-edit",
		Agent: "claude-code", Model: "edit-model", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	rec := f.patch(t, task.ID, `{"request_id":"late","reason":"Too late.","title":"Changed"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertJSONError(t, rec, store.TaskEditWorkStarted)
	closed := f.task(t, "edit-closed", core.TaskClosed)
	rec = f.patch(t, closed.ID, `{"request_id":"closed","reason":"Too late.","title":"Changed"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("closed status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertJSONError(t, rec, store.TaskEditTerminal)
	for _, id := range []string{task.ID, closed.ID} {
		current, err := f.st.GetTask(f.ctx, id)
		if err != nil || current.Title != "Original title" {
			t.Fatalf("refused edit changed %s: %+v err=%v", id, current, err)
		}
	}
}

func TestMCPEditTask(t *testing.T) {
	f := newTaskEditFixture(t)
	f.server.Workspace = "demo"
	task := f.task(t, "edit-mcp", core.TaskQueued)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request = request.WithContext(withCredentialActor(request.Context(), core.AuthenticatedCredential{ID: "pat_edit", OwnerUserID: "usr_edit", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}))
	call := func(args map[string]any) (any, error) {
		t.Helper()
		merged := map[string]any{"workspace_id": "demo", "task_id": task.ID}
		for key, value := range args {
			merged[key] = value
		}
		return f.server.callMCPTool(request, "edit_task", merged)
	}

	// The stored description holds a secret. A title-only edit and its retry
	// answer without it, and the stored description keeps it.
	secretBody := "Deploy with " + taskEditSecret
	if _, err := f.st.EditTaskCommand(f.ctx, store.EditTaskRequest{TaskID: task.ID, RequestID: "seed-body", Reason: "Seed.", Body: &secretBody}); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []string{"first", "retry"} {
		result, err := call(map[string]any{"request_id": "mcp-1", "reason": "Typo.", "title": "Fixed title", "base_branch": "release"})
		raw, ok := result.(json.RawMessage)
		if err != nil || !ok {
			t.Fatalf("%s: edit result=%T %v err=%v", attempt, result, result, err)
		}
		if strings.Contains(string(raw), taskEditSecret) {
			t.Fatalf("%s: the tool answer holds the secret: %s", attempt, raw)
		}
		var got taskEditResponse
		if err := json.Unmarshal(raw, &got); err != nil || got.Task.Title != "Fixed title" || got.Task.BaseBranch != "release" {
			t.Fatalf("%s: edit result=%s err=%v", attempt, raw, err)
		}
	}
	if stored, err := f.st.GetTask(f.ctx, task.ID); err != nil || stored.Body != secretBody {
		t.Fatalf("the stored description changed: %q err=%v", stored.Body, err)
	}
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"names a claim":    {map[string]any{"request_id": "mcp-2", "reason": "x", "title": "x", "work_order_id": task.ID + "-implement-1"}, "work_order_id"},
		"names a session":  {map[string]any{"request_id": "mcp-2", "reason": "x", "title": "x", "session_id": "session"}, "session_id"},
		"unknown argument": {map[string]any{"request_id": "mcp-2", "reason": "x", "state": "merged"}, "unknown edit_task argument state"},
		"blank reason":     {map[string]any{"request_id": "mcp-2", "reason": " ", "title": "x"}, store.TaskEditInvalid},
		"both link modes":  {map[string]any{"request_id": "mcp-2", "reason": "x", "requirement_ids": []any{"a"}, "add_requirement_ids": []any{"b"}}, store.TaskEditInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := call(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			current, err := f.st.GetTask(f.ctx, task.ID)
			if err != nil || current.Title != "Fixed title" {
				t.Fatalf("a refused call changed the task: %+v err=%v", current, err)
			}
		})
	}
}
