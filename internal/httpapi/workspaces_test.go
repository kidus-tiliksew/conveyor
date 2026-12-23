package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type fakeWorkspaceControl struct {
	items   []core.Workspace
	created *config.Config
}

func (f *fakeWorkspaceControl) ListWorkspaces(context.Context) ([]core.Workspace, error) {
	return append([]core.Workspace(nil), f.items...), nil
}
func (f *fakeWorkspaceControl) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	for _, item := range f.items {
		if item.ID == id {
			return item, nil
		}
	}
	return core.Workspace{}, context.Canceled
}
func (f *fakeWorkspaceControl) CreateWorkspace(_ context.Context, id, name string, cfg *config.Config) (core.Workspace, error) {
	f.created = cfg
	item := core.Workspace{ID: id, Name: name, ConfigVersion: 1, CreatedAt: time.Now()}
	f.items = append(f.items, item)
	return item, nil
}

type workspaceAwareStore struct {
	store.Store
	tasks map[string][]core.Task
}

func (s workspaceAwareStore) ListTasks(ctx context.Context) ([]core.Task, error) {
	id, _ := store.WorkspaceFromContext(ctx)
	return append([]core.Task(nil), s.tasks[id]...), nil
}
func (s workspaceAwareStore) ListTaskPage(ctx context.Context, _ store.TaskOperationsQuery) (store.TaskPage, error) {
	tasks, _ := s.ListTasks(ctx)
	return store.TaskPage{Tasks: tasks, Total: len(tasks)}, nil
}
func (s workspaceAwareStore) ListActivityMarkers(context.Context) ([]store.ActivityMarker, error) {
	return nil, nil
}

func TestWorkspaceContextFailsClosedAndIsolatesLists(t *testing.T) {
	control := &fakeWorkspaceControl{items: []core.Workspace{{ID: "alpha", Name: "Alpha"}, {ID: "beta", Name: "Beta"}}}
	srv := NewServer(workspaceAwareStore{Store: store.NewMemory(), tasks: map[string][]core.Task{"alpha": {{ID: "a", Workspace: "alpha"}}, "beta": {{ID: "b", Workspace: "beta"}}}})
	memberships := &membershipFixture{
		workspaces: control.items,
		roles:      map[string]map[string]core.WorkspaceRole{"local-operator": {"alpha": core.WorkspaceRoleOperator, "beta": core.WorkspaceRoleOperator}},
	}
	srv.Workspaces, srv.Memberships, srv.BearerToken = control, memberships, "token"
	h := srv.Handler()

	ambiguous := httptest.NewRecorder()
	ambiguousReq := httptest.NewRequest(http.MethodGet, "/v1/tasks", nil)
	ambiguousReq.Header.Set("Authorization", "Bearer token")
	h.ServeHTTP(ambiguous, ambiguousReq)
	if ambiguous.Code != http.StatusConflict {
		t.Fatalf("ambiguous status=%d body=%s", ambiguous.Code, ambiguous.Body.String())
	}
	// Each refusal states its own code (req-intake-and-triage REQ-5).
	refusalCode := func(response *httptest.ResponseRecorder) string {
		t.Helper()
		var refusal struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("decode refusal: %v: %s", err, response.Body.String())
		}
		return refusal.Error
	}
	if code := refusalCode(ambiguous); code != "workspace_required" {
		t.Fatalf("ambiguous workspace error=%q, want workspace_required", code)
	}
	selected := httptest.NewRecorder()
	selectedReq := httptest.NewRequest(http.MethodGet, "/v1/tasks?workspace_id=beta", nil)
	selectedReq.Header.Set("Authorization", "Bearer token")
	h.ServeHTTP(selected, selectedReq)
	if selected.Code != http.StatusOK {
		t.Fatalf("selected status=%d body=%s", selected.Code, selected.Body.String())
	}
	var tasks []core.Task
	if err := json.Unmarshal(selected.Body.Bytes(), &tasks); err != nil || len(tasks) != 1 || tasks[0].Workspace != "beta" {
		t.Fatalf("tasks=%+v err=%v", tasks, err)
	}
	conflict := httptest.NewRequest(http.MethodGet, "/v1/tasks?workspace_id=alpha", nil)
	conflict.Header.Set("Authorization", "Bearer token")
	conflict.Header.Set("X-Workspace-ID", "beta")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, conflict)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("conflicting context status=%d", w.Code)
	}
	if code := refusalCode(w); code != "workspace_conflict" {
		t.Fatalf("conflicting context error=%q, want workspace_conflict", code)
	}
	// Control: a query and a header that agree select their workspace.
	matching := httptest.NewRequest(http.MethodGet, "/v1/tasks?workspace_id=beta", nil)
	matching.Header.Set("Authorization", "Bearer token")
	matching.Header.Set("X-Workspace-ID", "beta")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, matching)
	tasks = nil
	if err := json.Unmarshal(w.Body.Bytes(), &tasks); w.Code != http.StatusOK || err != nil || len(tasks) != 1 || tasks[0].Workspace != "beta" {
		t.Fatalf("matching context status=%d tasks=%+v err=%v, want the beta task", w.Code, tasks, err)
	}
	pathConflict := httptest.NewRequest(http.MethodGet, "/v1/workspaces/alpha?workspace_id=beta", nil)
	pathConflict.Header.Set("Authorization", "Bearer token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, pathConflict)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("conflicting path context status=%d", w.Code)
	}
}

// triageIntakeAgent answers each model call with the next scripted result.
type triageIntakeAgent struct {
	results []inprocess.Result
	inputs  []inprocess.Input
}

func (a *triageIntakeAgent) Run(_ context.Context, _ string, input inprocess.Input) (inprocess.Result, error) {
	a.inputs = append(a.inputs, input)
	if len(a.inputs) > len(a.results) {
		return inprocess.Result{}, fmt.Errorf("model call %d has no scripted result", len(a.inputs))
	}
	return a.results[len(a.inputs)-1], nil
}

// triageIntakeViews is what the owner reads for their Inbox and the workspace
// attention count. The Inbox response names no task, so listed holds the task
// IDs of the same page from the caller attention route.
type triageIntakeViews struct {
	inbox     map[string]any
	attention attentionSummary
	listed    []string
}

func readTriageIntakeViews(t *testing.T, server *Server) triageIntakeViews {
	t.Helper()
	read := func(path string, target any) {
		t.Helper()
		response := ownedRouteGet(t, server, withQuery(path, ""))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
			t.Fatalf("decode %s: %v: %s", path, err, response.Body.String())
		}
	}
	views := triageIntakeViews{listed: []string{}}
	read("/v1/inbox", &views.inbox)
	var pending pendingProposalsResponse
	read("/v1/pending-proposals", &pending)
	views.attention = pending.Attention
	var rows []struct {
		Task core.Task `json:"task"`
	}
	read("/v1/attention/tasks", &rows)
	for _, row := range rows {
		views.listed = append(views.listed, row.Task.ID)
	}
	return views
}

// TestTriageIntakeOperatorViews proves that a triage attachment asks no person
// for an approval: the Inbox and the workspace attention count stay as before
// triage while it exists and after a person removes it on the ordinary route
// (req-intake-and-triage REQ-7; DEC-237).
func TestTriageIntakeOperatorViews(t *testing.T) {
	const owner, subject, control, requirement = "usr_owner", "intake-subject", "intake-control", "req-intake-views"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	server.Credentials = staticCredentialVerifier{"token": {ID: "pat_1", OwnerUserID: owner, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	// Each read counts again, so no cached count hides a change.
	server.attention = nil

	_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: requirement, Title: "Intake views"}, core.RequirementVersion{
		Content: "# Intake views\n\nBody of the requirement.", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Triage attaches this."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement, version.Version); err != nil {
		t.Fatal(err)
	}
	empty := readTriageIntakeViews(t, server)
	if empty.inbox["total"] != float64(0) || len(empty.listed) != 0 || empty.attention.TaskCount != 0 {
		t.Fatalf("views of an empty workspace=%+v", empty)
	}
	// Control: a real plan approval of the owner reaches both views and stays.
	assignee := &core.TaskAssignee{UserID: owner}
	if err = st.CreateTask(ctx, core.Task{ID: control, Workspace: "demo", Repo: "conveyor", Branch: control, State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, Assignee: assignee, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	controlled := readTriageIntakeViews(t, server)
	if items, _ := controlled.inbox["items"].([]any); len(items) != 1 || controlled.inbox["total"] != float64(1) || !slices.Equal(controlled.listed, []string{control}) || controlled.attention.TaskCount != empty.attention.TaskCount+1 {
		t.Fatalf("views with one plan approval=%+v, want only %s and one more task than %d", controlled, control, empty.attention.TaskCount)
	}
	if err = st.CreateTask(ctx, core.Task{ID: subject, Workspace: "demo", Repo: "conveyor", Title: "Subject", Body: "Check it.", Class: "chore", BaseBranch: "main", Branch: "conveyor/task-" + subject, PolicyVersion: 1,
		State: core.TaskQueued, NextStage: core.StageTriage, Assignee: assignee, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	baseline := readTriageIntakeViews(t, server)
	if !reflect.DeepEqual(baseline, controlled) {
		t.Fatalf("views with the subject queued=%+v, want %+v", baseline, controlled)
	}
	requireUnchanged := func(when string) {
		t.Helper()
		views := readTriageIntakeViews(t, server)
		if !reflect.DeepEqual(views.inbox, baseline.inbox) || !slices.Equal(views.listed, baseline.listed) {
			t.Errorf("inbox %s=%v for tasks %v, want %v for %v", when, views.inbox, views.listed, baseline.inbox, baseline.listed)
		}
		if views.attention != baseline.attention {
			t.Errorf("attention %s=%+v, want %+v", when, views.attention, baseline.attention)
		}
	}

	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	agent := &triageIntakeAgent{results: []inprocess.Result{
		{FunctionCalls: []inprocess.FunctionCall{{CallID: "read", Name: "read_requirement", ArgumentsJSON: `{"requirement_id":"` + requirement + `"}`}}, ResponseItems: []json.RawMessage{json.RawMessage(`{"type":"reasoning"}`)}},
		{Output: "```conveyor:triage\n" + `{"class":"feature","route":"proceed","summary":"Attach the requirement.","requirement_proposals":[{"id":"` + requirement + `","justification":"It governs the task."}]}` + "\n```"},
	}}
	dispatcher := dispatch.New(st, &config.Config{Workspace: "demo", MaxBounces: 2, Routing: config.Routing{
		Triage: config.TriageRoute{Model: "gpt", Timeout: time.Minute},
		Stages: map[string]config.StageRoute{"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}},
	}}, agent)
	dispatcher.Pack = bundle
	dispatcher.DisableMemoryQueueForTest()
	if err = dispatcher.DispatchNow(ctx, subject); err != nil {
		t.Fatal(err)
	}
	if len(agent.inputs) != 2 || agent.inputs[1].Continuation == nil || len(agent.inputs[1].Continuation.FunctionCallOutputs) != 1 ||
		!strings.Contains(agent.inputs[1].Continuation.FunctionCallOutputs[0].Output, "Body of the requirement.") {
		t.Fatalf("model inputs=%+v, want a second call that carries the requirement body", agent.inputs)
	}
	contextEvents := func(kind string) []map[string]any {
		t.Helper()
		events, err := st.ListEvents(ctx, subject)
		if err != nil {
			t.Fatal(err)
		}
		payloads := []map[string]any{}
		for _, event := range events {
			if event.Kind != kind {
				continue
			}
			payload := map[string]any{}
			if err = json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			payloads = append(payloads, payload)
		}
		return payloads
	}
	attachedIDs := func(held core.TaskContext) []string {
		ids := []string{}
		for _, item := range held.Requirements {
			ids = append(ids, item.ID)
		}
		return ids
	}
	stored := func() []string {
		t.Helper()
		held, err := store.TaskContextForTask(ctx, st, subject)
		if err != nil {
			t.Fatal(err)
		}
		return attachedIDs(held)
	}
	if added := contextEvents(store.TaskContextRequirementAdded); len(added) != 1 || added[0]["id"] != requirement || added[0]["source"] != "triage" {
		t.Fatalf("attachment events=%v, want %s with source triage", added, requirement)
	}
	if ids := stored(); !slices.Equal(ids, []string{requirement}) {
		t.Fatalf("task context=%v, want %s", ids, requirement)
	}
	requireUnchanged("while triage's attachment exists")

	response := httptest.NewRecorder()
	detach := httptest.NewRequest(http.MethodPost, withQuery("/v1/tasks/"+subject+"/context", ""), strings.NewReader(`{"remove":{"requirement_ids":["`+requirement+`"]}}`))
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, detach))
	if response.Code != http.StatusOK {
		t.Fatalf("detach status=%d body=%s", response.Code, response.Body.String())
	}
	var answer core.TaskContext
	if err = json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if ids := attachedIDs(answer); len(ids) != 0 {
		t.Errorf("detach answer still holds %v", ids)
	}
	if ids := stored(); len(ids) != 0 {
		t.Errorf("task context after the detach still holds %v", ids)
	}
	if removed := contextEvents(store.TaskContextRequirementRemoved); len(removed) != 1 || removed[0]["id"] != requirement {
		t.Errorf("removal events=%v, want one for %s", removed, requirement)
	}
	requireUnchanged("after the detach")
}

func TestCreateWorkspaceValidatesAndUsesDefaults(t *testing.T) {
	control := &fakeWorkspaceControl{}
	deployment := &config.Config{Workspace: "demo", MaxBounces: 2, Database: config.Database{Backend: "memory"}, Routing: config.Routing{Triage: config.TriageRoute{Model: "gpt", TimeoutText: "1h"}, Stages: map[string]config.StageRoute{"spec": {TimeoutText: "1h", Execution: config.ExecutionInProcess}, "implement": {TimeoutText: "1h", Execution: config.ExecutionMCP}, "review": {TimeoutText: "1h", Execution: config.ExecutionMCP}}}, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}
	srv := NewServer(store.NewMemory())
	srv.Workspaces, srv.Deployment, srv.BearerToken = control, deployment, "token"
	srv.Memberships = localOperatorInstanceAdmin()
	queued := ""
	srv.EnsureWorkspaceQueues = func(id string, candidate *config.Config) error {
		if candidate == nil || candidate.Workspace != id || candidate.Routing.Triage.TimeoutText != "1h" || control.created != nil {
			t.Fatalf("queue preflight must receive the candidate before persistence: %+v", candidate)
		}
		queued = id
		return nil
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/workspaces", bytes.NewBufferString(`{"id":"engineering","name":"Engineering"}`))
	req.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if control.created == nil || control.created.Workspace != "engineering" || queued != "engineering" {
		t.Fatalf("created=%+v queue=%q", control.created, queued)
	}
	createWorkspaceAcceptsPolicyOnlyDocuments(t)
}

func TestCreateWorkspaceDoesNotPersistWhenQueueRegistrationFails(t *testing.T) {
	control := &fakeWorkspaceControl{}
	srv := NewServer(store.NewMemory())
	srv.Workspaces, srv.Deployment, srv.BearerToken = control, &config.Config{}, "token"
	srv.Memberships = localOperatorInstanceAdmin()
	srv.EnsureWorkspaceQueues = func(string, *config.Config) error { return context.Canceled }
	req := httptest.NewRequest(http.MethodPost, "/v1/workspaces", bytes.NewBufferString(`{"id":"engineering","name":"Engineering"}`))
	req.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if control.created != nil || len(control.items) != 0 {
		t.Fatalf("workspace persisted despite queue registration failure: created=%+v items=%+v", control.created, control.items)
	}
}

// legacyExecutorDeployment is a deployment value that still carries execution
// detail, as a file loaded before DEC-56 did.
func legacyExecutorDeployment() *config.Config {
	return &config.Config{
		Workspace: "demo", MaxBounces: 2, Database: config.Database{Backend: "memory"},
		Routing: config.Routing{Triage: config.TriageRoute{Model: "gpt", TimeoutText: "1h"}, Stages: map[string]config.StageRoute{
			"spec":      {TimeoutText: "30m", Execution: config.ExecutionMCP},
			"implement": {TimeoutText: "4h", Execution: config.ExecutionMCP},
			"review":    {TimeoutText: "1h", Execution: config.ExecutionMCP},
		}},
		Review:         config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
		PlanningModels: []string{"gpt"},
		Repos:          []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}},
	}
}

func assertCandidateHasNoExecutionDetail(t *testing.T, candidate *config.Config) {
	t.Helper()
	if candidate.ExecutionSettings != nil || candidate.PlanningModels != nil {
		t.Fatalf("candidate inherited execution detail: settings=%v planning=%v", candidate.ExecutionSettings, candidate.PlanningModels)
	}
	for _, stage := range []string{"spec", "implement", "review", "verify"} {
		if route := candidate.Routing.Stages[stage]; route.Execution != config.ExecutionMCP {
			t.Fatalf("candidate %s route is not an MCP work-order route: %+v", stage, route)
		}
	}
}

// DEC-56(2); component-http-api "Workspace configuration and creation":
// creation refuses every client-local execution key with the configuration
// PUT's error shape, before queue registration or persistence.
func TestCreateWorkspaceRejectsExecutionDetailMatchesPUT(t *testing.T) {
	keys := []string{
		"verify_concurrency", "execution_settings", "routing", "harnesses", "setups", "default_setup",
		"planning_models", "model", "model_policy", "harness", "effort", "argv", "command",
		"model_args", "effort_args", "probe_command", "mcp_transport",
	}
	values := map[string]any{"null": nil, "empty string": "", "empty object": map[string]any{}, "empty list": []any{}, "value": "x"}
	positions := map[string]func(key string, value any) map[string]any{
		"top level": func(key string, value any) map[string]any { return map[string]any{key: value} },
		"nested execution": func(key string, value any) map[string]any {
			return map[string]any{"execution": map[string]any{"spec_approval": true, key: value}}
		},
		"review seat in array": func(key string, value any) map[string]any {
			return map[string]any{"review": map[string]any{"seats": []any{map[string]any{}, map[string]any{key: value}}}}
		},
		"repository in array": func(key string, value any) map[string]any {
			return map[string]any{"repos": []any{map[string]any{"name": "repo", "url": "https://example.test/repo", key: value}}}
		},
	}
	for _, key := range keys {
		for positionName, position := range positions {
			for valueName, value := range values {
				document := position(key, value)

				control := &fakeWorkspaceControl{}
				create := NewServer(store.NewMemory())
				create.Workspaces, create.Deployment, create.BearerToken = control, legacyExecutorDeployment(), "token"
				create.Memberships = localOperatorInstanceAdmin()
				queued := false
				create.EnsureWorkspaceQueues = func(string, *config.Config) error {
					queued = true
					return nil
				}
				postBody, _ := json.Marshal(map[string]any{"id": "engineering", "name": "Engineering", "document": document})
				post := httptest.NewRequest(http.MethodPost, "/v1/workspaces", bytes.NewReader(postBody))
				post.Header.Set("Authorization", "Bearer token")
				postResult := httptest.NewRecorder()
				create.Handler().ServeHTTP(postResult, post)

				backend := &fakeWorkspaceConfigStore{record: config.VersionedDocument{Document: contextualWorkspaceDocument(), Version: 1}}
				update := NewServer(store.NewMemory())
				update.Deployment = &config.Config{Workspace: "demo", Database: config.Database{Backend: "memory"}}
				update.ConfigStore, update.BearerToken = backend, "token"
				putBody, _ := json.Marshal(map[string]any{"document": document})
				put := httptest.NewRequest(http.MethodPut, "/v1/workspace/config", bytes.NewReader(putBody))
				put.Header.Set("Authorization", "Bearer token")
				put.Header.Set("If-Match", "1")
				putResult := httptest.NewRecorder()
				update.Handler().ServeHTTP(putResult, put)

				label := key + "/" + positionName + "/" + valueName
				if postResult.Code != http.StatusUnprocessableEntity || putResult.Code != http.StatusUnprocessableEntity {
					t.Fatalf("%s: POST status=%d PUT status=%d body=%s", label, postResult.Code, putResult.Code, postResult.Body)
				}
				if postResult.Body.String() != putResult.Body.String() {
					t.Fatalf("%s: POST body %s differs from PUT body %s", label, postResult.Body, putResult.Body)
				}
				var refusal struct {
					Error  string             `json:"error"`
					Fields []configFieldError `json:"fields"`
				}
				if err := json.Unmarshal(postResult.Body.Bytes(), &refusal); err != nil || refusal.Error != "validation_failed" || len(refusal.Fields) != 1 || refusal.Fields[0].Field != key || refusal.Fields[0].Message != key+" is retired execution detail and must not be supplied" {
					t.Fatalf("%s: refusal=%+v err=%v", label, refusal, err)
				}
				if queued || control.created != nil || len(control.items) != 0 || backend.updates != 0 {
					t.Fatalf("%s: refusal had side effects: queued=%v created=%v updates=%d", label, queued, control.created != nil, backend.updates)
				}
			}
		}
	}
}

// A policy-only partial document, an omitted document, and a null document
// are accepted; none inherits execution detail from a legacy deployment.
func createWorkspaceAcceptsPolicyOnlyDocuments(t *testing.T) {
	for name, test := range map[string]struct {
		body  string
		check func(*testing.T, *config.Config)
	}{
		"partial policy": {
			body: `{"id":"engineering","name":"Engineering","document":{"workspace":"engineering","max_bounces":4,"work_order_queue_timeout":"12h","stage_timeouts":{"implement":"3h","verify":"2h"},"review":{"seats":[{},{}]},"execution":{"verify_stage":true,"spec_approval":false,"merge_approval":true,"implement_concurrency":2,"review_concurrency":1},"repos":[{"name":"app","url":"https://example.test/app","base":"trunk"}],"monitor":{"enabled":false}}}`,
			check: func(t *testing.T, candidate *config.Config) {
				if candidate.MaxBounces != 4 || candidate.WorkOrderQueueTimeoutText != "12h" || len(candidate.Review.Seats) != 2 {
					t.Fatalf("partial policy not applied: bounces=%d queue=%q seats=%d", candidate.MaxBounces, candidate.WorkOrderQueueTimeoutText, len(candidate.Review.Seats))
				}
				if candidate.Routing.Stages["implement"].TimeoutText != "3h" || candidate.Routing.Stages["verify"].TimeoutText != "2h" || candidate.Routing.Stages["spec"].TimeoutText != "30m" {
					t.Fatalf("stage timeouts = %+v", candidate.Routing.Stages)
				}
				if candidate.Execution.DefaultPlanState != "not_required" || !candidate.Execution.MergeApproval || !candidate.Execution.VerifyStage || candidate.Execution.ImplementConcurrency != 2 {
					t.Fatalf("execution policy = %+v", candidate.Execution)
				}
				if len(candidate.Repos) != 1 || candidate.Repos[0].Name != "app" {
					t.Fatalf("repos = %+v", candidate.Repos)
				}
			},
		},
		"omitted document": {
			body: `{"id":"engineering","name":"Engineering"}`,
			check: func(t *testing.T, candidate *config.Config) {
				if candidate.MaxBounces != 2 || len(candidate.Review.Seats) != 1 || candidate.Routing.Stages["implement"].TimeoutText != "4h" || len(candidate.Repos) != 1 {
					t.Fatalf("deployment policy defaults not applied: %+v", candidate)
				}
			},
		},
		"null document": {
			body: `{"id":"engineering","name":"Engineering","document":null}`,
			check: func(t *testing.T, candidate *config.Config) {
				if candidate.MaxBounces != 2 || candidate.Routing.Stages["review"].TimeoutText != "1h" {
					t.Fatalf("deployment policy defaults not applied: %+v", candidate)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			control := &fakeWorkspaceControl{}
			srv := NewServer(store.NewMemory())
			srv.Workspaces, srv.Deployment, srv.BearerToken = control, legacyExecutorDeployment(), "token"
			srv.Memberships = localOperatorInstanceAdmin()
			var preflight *config.Config
			srv.EnsureWorkspaceQueues = func(id string, candidate *config.Config) error {
				if control.created != nil {
					t.Fatal("queue preflight ran after persistence")
				}
				preflight = candidate
				return nil
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/workspaces", bytes.NewBufferString(test.body))
			req.Header.Set("Authorization", "Bearer token")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusCreated {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if control.created == nil || control.created != preflight || control.created.Workspace != "engineering" {
				t.Fatalf("created=%+v preflight=%+v", control.created, preflight)
			}
			if triage := control.created.Routing.Triage; triage.Model != "gpt" {
				t.Fatalf("deployment control-plane route lost for queue preflight: %+v", triage)
			}
			assertCandidateHasNoExecutionDetail(t, control.created)
			test.check(t, control.created)
		})
	}
	for name, test := range map[string]struct{ body, field string }{
		"workspace mismatch": {`{"id":"engineering","name":"Engineering","document":{"workspace":"other"}}`, "document.workspace"},
		"unknown field":      {`{"id":"engineering","name":"Engineering","document":{"unexpected":true}}`, "document"},
		"empty seats":        {`{"id":"engineering","name":"Engineering","document":{"review":{"seats":[]}}}`, "review"},
		"invalid bounces":    {`{"id":"engineering","name":"Engineering","document":{"max_bounces":-1}}`, "max_bounces"},
		"unknown top field":  {`{"id":"engineering","name":"Engineering","extra":1}`, "workspace"},
	} {
		t.Run(name, func(t *testing.T) {
			control := &fakeWorkspaceControl{}
			srv := NewServer(store.NewMemory())
			srv.Workspaces, srv.Deployment, srv.BearerToken = control, legacyExecutorDeployment(), "token"
			srv.Memberships = localOperatorInstanceAdmin()
			srv.EnsureWorkspaceQueues = func(string, *config.Config) error {
				t.Fatal("queue preflight ran for an invalid document")
				return nil
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/workspaces", bytes.NewBufferString(test.body))
			req.Header.Set("Authorization", "Bearer token")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusUnprocessableEntity || !bytes.Contains(w.Body.Bytes(), []byte(`"field":"`+test.field+`"`)) || control.created != nil {
				t.Fatalf("status=%d body=%s created=%v", w.Code, w.Body.String(), control.created != nil)
			}
		})
	}
}

// localOperatorInstanceAdmin admits the configured-token fallback user as the
// instance-administration principal; without an authority the creation route
// fails closed (DEC-75(5)).
func localOperatorInstanceAdmin() *membershipFixture {
	return &membershipFixture{instanceAdmins: map[string]bool{"local-operator": true}}
}

// Workspace creation strips and ignores install_conveyor from the request's
// repositories and from inherited deployment repositories. Old exports that
// carry true are accepted, nothing stores or reads back the flag, and
// creation files no install task: an operator files the install with the
// install action after creation (req-repository-onboarding AC-3.1;
// component-http-api invariant 31).
func TestCreateWorkspaceIgnoresInstallOptIn(t *testing.T) {
	for name, body := range map[string]string{
		"true":      `{"id":"engineering","name":"Engineering","document":{"repos":[{"name":"app","url":"https://github.com/owner/app","base":"trunk","install_conveyor":true}]}}`,
		"false":     `{"id":"engineering","name":"Engineering","document":{"repos":[{"name":"app","url":"https://github.com/owner/app","base":"trunk","install_conveyor":false}]}}`,
		"null":      `{"id":"engineering","name":"Engineering","document":{"repos":[{"name":"app","url":"https://github.com/owner/app","base":"trunk","install_conveyor":null}]}}`,
		"inherited": `{"id":"engineering","name":"Engineering"}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := store.NewVolatileBackend()
			srv := NewServer(st)
			deployment := legacyExecutorDeployment()
			deployment.Repos = []config.Repo{{Name: "app", URL: "https://github.com/owner/app", Base: "trunk", InstallConveyor: config.InstallSwitch(true)}}
			t.Cleanup(st.Close)
			// The static bearer token stands in for the instance owner.
			srv.Credentials = nil
			srv.Workspaces, srv.Deployment, srv.BearerToken = st, deployment, "token"
			srv.Memberships = localOperatorInstanceAdmin()
			srv.ConfigStore = st
			srv.GenerateTaskTitle = func(context.Context, core.Task) (string, error) {
				t.Fatal("creation filed a task")
				return "", nil
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/workspaces", bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer token")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusCreated || bytes.Contains(w.Body.Bytes(), []byte("install_conveyor")) {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			ctx := store.WithActor(store.WithWorkspace(t.Context(), "engineering"), store.SystemActor())
			stored, err := st.WorkspaceConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(stored.Document.Repos) != 1 || stored.Document.Repos[0].Name != "app" || stored.Document.Repos[0].InstallConveyor != nil {
				t.Fatalf("stored repositories = %+v", stored.Document.Repos)
			}
			runtime, err := st.RuntimeConfig(ctx, deployment)
			if err != nil {
				t.Fatal(err)
			}
			if len(runtime.Repos) != 1 || runtime.Repos[0].InstallConveyor != nil {
				t.Fatalf("runtime repositories = %+v", runtime.Repos)
			}
			read := httptest.NewRecorder()
			srv.getWorkspaceConfig(read, httptest.NewRequest(http.MethodGet, "/v1/workspace/config", nil).WithContext(ctx))
			if read.Code != http.StatusOK || bytes.Contains(read.Body.Bytes(), []byte("install_conveyor")) || bytes.Contains(read.Body.Bytes(), []byte("install_task")) {
				t.Fatalf("read=%d %s", read.Code, read.Body.String())
			}
			attempts, err := st.ListRepositoryInstallTasks(ctx, "app")
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := st.ListTasks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 0 || len(tasks) != 0 {
				t.Fatalf("creation filed attempts=%+v tasks=%+v", attempts, tasks)
			}
		})
	}
}
