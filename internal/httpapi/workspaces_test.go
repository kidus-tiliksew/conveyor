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
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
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

// A new workspace takes the deployment's risk policy, resolved to its mode and
// its full table, before the queues and the store see it. A policy in the
// request is refused as an unknown field of the document, and the same server
// then creates the workspace under the same ID.
func TestCreateWorkspaceRiskModePresence(t *testing.T) {
	const custom = "{low: {agent_reviews: 2, human_approvals: 0}, medium: {agent_reviews: 3, human_approvals: 1}, high: {agent_reviews: 4, human_approvals: 2}}"
	record := func(tiers riskpolicy.Table) *riskpolicy.Settings {
		return riskpolicy.SettingsFor(riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: tiers})
	}
	for _, tc := range []struct {
		name, policy string
		want         *riskpolicy.Settings
	}{
		{"no key", "", nil},
		{"null policy", "risk_policy: null\n", nil},
		{"empty object", "risk_policy: {}\n", record(riskpolicy.DefaultTable())},
		{"tiers only", "risk_policy: {tiers: " + custom + "}\n", record(riskpolicy.Table{
			Low: riskpolicy.Requirement{AgentReviews: 2}, Medium: riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 1}, High: riskpolicy.Requirement{AgentReviews: 4, HumanApprovals: 2},
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment, err := config.ParseDeployment([]byte("workspace: demo\ndatabase: {backend: memory}\nexecution_settings: {control_plane: {triage: {model: fixture-model}}}\nrepos: [{name: repo, url: \"https://example.test/repo\", base: main}]\n"+tc.policy), "deployment.yaml", nil)
			if err != nil {
				t.Fatal(err)
			}
			control := &fakeWorkspaceControl{}
			var queued []*config.Config
			srv := NewServer(store.NewMemory())
			srv.Workspaces, srv.Deployment, srv.BearerToken = control, deployment, "token"
			srv.Memberships = localOperatorInstanceAdmin()
			srv.EnsureWorkspaceQueues = func(_ string, candidate *config.Config) error {
				queued = append(queued, candidate)
				return nil
			}
			create := func(body string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodPost, "/v1/workspaces", strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer token")
				response := httptest.NewRecorder()
				srv.Handler().ServeHTTP(response, request)
				return response
			}
			for _, literal := range []string{`{}`, `null`, `{"mode":"record"}`, `{"mode":"strict"}`} {
				refused := create(`{"id":"engineering","name":"Engineering","document":{"risk_policy":` + literal + `}}`)
				if refused.Code != http.StatusUnprocessableEntity || !strings.Contains(refused.Body.String(), `"field":"document"`) {
					t.Fatalf("literal %s status=%d body=%s, want 422 naming document", literal, refused.Code, refused.Body)
				}
				if len(queued) != 0 || control.created != nil || len(control.items) != 0 {
					t.Fatalf("literal %s had side effects: queued=%d created=%t", literal, len(queued), control.created != nil)
				}
			}
			created := create(`{"id":"engineering","name":"Engineering"}`)
			if created.Code != http.StatusCreated || len(queued) != 1 || control.created == nil || len(control.items) != 1 {
				t.Fatalf("create status=%d queued=%d body=%s", created.Code, len(queued), created.Body)
			}
			for label, candidate := range map[string]*config.Config{"queued": queued[0], "created": control.created} {
				if !reflect.DeepEqual(candidate.RiskPolicy, tc.want) {
					t.Fatalf("%s workspace holds risk policy %+v, want %+v", label, candidate.RiskPolicy, tc.want)
				}
			}
		})
	}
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

// workspacePagingCallCounter counts each membership list call on its own and
// delegates the answer to the fixture.
type workspacePagingCallCounter struct {
	*membershipFixture
	workspaceCalls, memberCalls, invitationCalls int
}

func (c *workspacePagingCallCounter) ListWorkspacesForUser(ctx context.Context, userID string) ([]core.Workspace, error) {
	c.workspaceCalls++
	return c.membershipFixture.ListWorkspacesForUser(ctx, userID)
}

func (c *workspacePagingCallCounter) ListWorkspaceMembers(ctx context.Context, userID, workspaceID string) ([]core.WorkspaceMembership, error) {
	c.memberCalls++
	return c.membershipFixture.ListWorkspaceMembers(ctx, userID, workspaceID)
}

func (c *workspacePagingCallCounter) ListWorkspaceInvitations(ctx context.Context, workspaceID string) ([]core.WorkspaceInvitation, error) {
	c.invitationCalls++
	return c.membershipFixture.ListWorkspaceInvitations(ctx, workspaceID)
}

// calls returns the workspace, member and invitation list calls, in the order
// of the route table.
func (c *workspacePagingCallCounter) calls() [3]int {
	return [3]int{c.workspaceCalls, c.memberCalls, c.invitationCalls}
}

// TestWorkspaceMembershipListPaging covers the shared page parameters on the
// workspace, member and invitation lists: the full list without limit, one
// page with its three headers, the refusal of a bad page before any list call,
// the answers without a membership store, and the access checks that come
// before the page is read (DEC-197(4), DEC-197(5); component-http-api).
func TestWorkspaceMembershipListPaging(t *testing.T) {
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// Three rows for each route, in an order that is not alphabetical. Each
	// call builds new values, so the expected rows share nothing with the
	// fixture.
	workspaceRows := func() []core.Workspace {
		return []core.Workspace{
			{ID: "charlie", Name: "Charlie", ConfigVersion: 3, CreatedAt: created},
			{ID: "alpha", Name: "Alpha", ConfigVersion: 1, CreatedAt: created.Add(time.Hour)},
			{ID: "bravo", Name: "Bravo", ConfigVersion: 2, CreatedAt: created.Add(2 * time.Hour)},
		}
	}
	memberRows := func() []core.WorkspaceMembership {
		return []core.WorkspaceMembership{
			{WorkspaceID: "alpha", UserID: "usr_zoe", Email: "zoe@example.test", Role: core.WorkspaceRoleViewer, CreatedAt: created},
			{WorkspaceID: "alpha", UserID: "operator", Email: "operator@example.test", Role: core.WorkspaceRoleOperator, CreatedAt: created.Add(time.Hour)},
			{WorkspaceID: "alpha", UserID: "usr_mia", Email: "mia@example.test", Role: core.WorkspaceRoleExecutor, CreatedAt: created.Add(2 * time.Hour)},
		}
	}
	invitationRows := func() []core.WorkspaceInvitation {
		return []core.WorkspaceInvitation{
			{WorkspaceID: "alpha", Email: "yan@example.test", Role: core.WorkspaceRoleViewer, InvitedBy: "operator", CreatedAt: created},
			{WorkspaceID: "alpha", Email: "ada@example.test", Role: core.WorkspaceRoleOperator, InvitedBy: "operator", CreatedAt: created.Add(time.Hour)},
			{WorkspaceID: "alpha", Email: "lee@example.test", Role: core.WorkspaceRoleExecutor, InvitedBy: "operator", CreatedAt: created.Add(2 * time.Hour)},
		}
	}
	encode := func(t *testing.T, rows any) string {
		t.Helper()
		body, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		return string(body) + "\n"
	}
	routes := []struct {
		name, path   string
		full, second any
		// matching is the call count of one read of this route's list.
		matching [3]int
		// unpagedNil is today's body for a store that returns no slice.
		unpagedNil string
		// fallback is today's body when neither store is set, with its total.
		fallback      string
		fallbackTotal string
	}{
		{"workspaces", "/v1/workspaces", workspaceRows(), workspaceRows()[1:2], [3]int{1, 0, 0}, "null\n",
			encode(t, []core.Workspace{{ID: "alpha", Name: "alpha", ConfigVersion: 1}}), "1"},
		{"members", "/v1/workspaces/alpha/members", memberRows(), memberRows()[1:2], [3]int{0, 1, 0}, "null\n", "[]\n", "0"},
		{"invitations", "/v1/workspaces/alpha/invitations", invitationRows(), invitationRows()[1:2], [3]int{0, 0, 1}, "[]\n", "[]\n", "0"},
	}

	// newServer returns a server and its own call counter. The operator holds
	// the operator role on every workspace, the viewer reads alpha without the
	// right to manage membership, and the outsider holds no role.
	newServer := func(rows bool) (*Server, *workspacePagingCallCounter) {
		fixture := &membershipFixture{roles: map[string]map[string]core.WorkspaceRole{
			"operator": {"alpha": core.WorkspaceRoleOperator, "bravo": core.WorkspaceRoleOperator, "charlie": core.WorkspaceRoleOperator},
			"viewer":   {"alpha": core.WorkspaceRoleViewer},
		}}
		if rows {
			fixture.workspaces, fixture.members, fixture.invitations = workspaceRows(), memberRows(), invitationRows()
		}
		counter := &workspacePagingCallCounter{membershipFixture: fixture}
		server := NewServer(store.NewMemory())
		server.Workspaces, server.Memberships = counter, counter
		server.Credentials = staticCredentialVerifier{
			"operator-token": {ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
			"viewer-token":   {ID: "pat_viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
			"outsider-token": {ID: "pat_outsider", OwnerUserID: "outsider", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		}
		return server, counter
	}
	get := func(server *Server, token, path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	pagingHeaders := []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"}
	// check compares the status, then the exact body, then the three paging
	// headers. A nil headers value means that no paging header is present. It
	// reports every difference, so one failure shows the body and the headers.
	check := func(t *testing.T, response *httptest.ResponseRecorder, status int, body string, headers []string) {
		t.Helper()
		if response.Code != status {
			t.Errorf("status=%d, want %d, body=%q", response.Code, status, response.Body.String())
		}
		if got := response.Body.String(); got != body {
			t.Errorf("body=%q, want %q", got, body)
		}
		for i, name := range pagingHeaders {
			got, present := response.Header()[name]
			if headers == nil {
				if present {
					t.Errorf("%s=%q, want no header", name, got)
				}
				continue
			}
			if !slices.Equal(got, []string{headers[i]}) {
				t.Errorf("%s=%q, want %q", name, got, headers[i])
			}
		}
	}
	checkCalls := func(t *testing.T, counter *workspacePagingCallCounter, want [3]int) {
		t.Helper()
		if got := counter.calls(); got != want {
			t.Errorf("workspace, member and invitation list calls=%v, want %v", got, want)
		}
	}
	// checkBadPage checks a 400 that names the bad parameter and carries no
	// paging header.
	checkBadPage := func(t *testing.T, response *httptest.ResponseRecorder, message string) {
		t.Helper()
		check(t, response, http.StatusBadRequest, message+"\n", nil)
	}
	const limitMessage = "limit must be between 1 and 200"

	for _, route := range routes {
		t.Run("full/"+route.name, func(t *testing.T) {
			server, counter := newServer(true)
			check(t, get(server, "operator-token", route.path), http.StatusOK, encode(t, route.full), nil)
			checkCalls(t, counter, route.matching)
		})

		t.Run("invalid/"+route.name, func(t *testing.T) {
			for _, bad := range []struct{ query, message string }{
				{"limit=0", limitMessage},
				{"limit=201", limitMessage},
				{"limit=1&offset=-1", "offset must be between 0 and 2147483647"},
				{"offset=1", "offset requires limit"},
				{"limit=1&limit=2", "limit must be supplied once"},
			} {
				t.Run(bad.query, func(t *testing.T) {
					server, counter := newServer(true)
					checkBadPage(t, get(server, "operator-token", route.path+"?"+bad.query), bad.message)
					checkCalls(t, counter, [3]int{})
				})
			}
			// The largest accepted limit reaches the list once.
			server, counter := newServer(true)
			check(t, get(server, "operator-token", route.path+"?limit=200"), http.StatusOK, encode(t, route.full), []string{"3", "200", "0"})
			checkCalls(t, counter, route.matching)
		})

		t.Run("admission/"+route.name, func(t *testing.T) {
			type refusal struct {
				name, token, path string
				status            int
				noMemberships     bool
			}
			refusals := []refusal{
				{name: "missing auth", path: route.path, status: http.StatusUnauthorized},
				{name: "registry without memberships", token: "operator-token", path: route.path, status: http.StatusNotFound, noMemberships: true},
			}
			if route.name != "workspaces" {
				refusals = append(refusals,
					refusal{name: "hidden workspace", token: "outsider-token", path: route.path, status: http.StatusNotFound},
					refusal{name: "unknown workspace", token: "operator-token", path: strings.Replace(route.path, "alpha", "missing", 1), status: http.StatusNotFound},
				)
			}
			if route.name == "invitations" {
				refusals = append(refusals, refusal{name: "denied capability", token: "viewer-token", path: route.path, status: http.StatusNotFound})
			}
			for _, refusal := range refusals {
				t.Run(refusal.name, func(t *testing.T) {
					server, counter := newServer(true)
					if refusal.noMemberships {
						server.Memberships = nil
					}
					// headers drops only the request ID, which differs on every
					// request.
					headers := func(response *httptest.ResponseRecorder) http.Header {
						out := response.Header().Clone()
						out.Del("X-Request-Id")
						return out
					}
					plain := get(server, refusal.token, refusal.path)
					if plain.Code != refusal.status {
						t.Fatalf("status without a page=%d, want %d, body=%q", plain.Code, refusal.status, plain.Body.String())
					}
					if refusal.status == http.StatusNotFound && (plain.Body.String() != canonicalWorkspaceNotFoundBody() || plain.Header().Get(refusalErrorCodeHeader) != workspaceNotFoundCode) {
						t.Fatalf("refusal without a page: body=%q headers=%v", plain.Body.String(), plain.Header())
					}
					for _, query := range []string{"limit=0", "limit=201", "limit=1&offset=-1", "offset=1", "limit=1&limit=2"} {
						paged := get(server, refusal.token, refusal.path+"?"+query)
						if paged.Code != plain.Code {
							t.Fatalf("%s: status=%d, want the hidden answer %d, body=%q", query, paged.Code, plain.Code, paged.Body.String())
						}
						if paged.Body.String() != plain.Body.String() {
							t.Fatalf("%s: body=%q, want %q", query, paged.Body.String(), plain.Body.String())
						}
						if got, want := headers(paged), headers(plain); !reflect.DeepEqual(got, want) {
							t.Fatalf("%s: headers=%v, want %v", query, got, want)
						}
					}
					checkCalls(t, counter, [3]int{})
				})
			}
			// The same bad page from an admitted caller is a request error, and
			// the same caller without it reads every row.
			server, counter := newServer(true)
			checkBadPage(t, get(server, "operator-token", route.path+"?limit=0"), limitMessage)
			check(t, get(server, "operator-token", route.path), http.StatusOK, encode(t, route.full), nil)
			checkCalls(t, counter, route.matching)
		})

		t.Run("second/"+route.name, func(t *testing.T) {
			server, counter := newServer(true)
			check(t, get(server, "operator-token", route.path+"?limit=1&offset=1"), http.StatusOK, encode(t, route.second), []string{"3", "1", "1"})
			checkCalls(t, counter, route.matching)
		})

		t.Run("past/"+route.name, func(t *testing.T) {
			server, counter := newServer(true)
			check(t, get(server, "operator-token", route.path+"?limit=1&offset=4"), http.StatusOK, "[]\n", []string{"3", "1", "4"})
			checkCalls(t, counter, route.matching)
		})

		t.Run("nil/"+route.name, func(t *testing.T) {
			server, counter := newServer(false)
			check(t, get(server, "operator-token", route.path+"?limit=1"), http.StatusOK, "[]\n", []string{"0", "1", "0"})
			checkCalls(t, counter, route.matching)
			server, counter = newServer(false)
			check(t, get(server, "operator-token", route.path), http.StatusOK, route.unpagedNil, nil)
			checkCalls(t, counter, route.matching)
		})

		t.Run("fallback/"+route.name, func(t *testing.T) {
			server, _ := newServer(false)
			server.Workspaces, server.Memberships, server.Workspace = nil, nil, "alpha"
			check(t, get(server, "operator-token", route.path+"?limit=1&offset=1"), http.StatusOK, "[]\n", []string{route.fallbackTotal, "1", "1"})
			check(t, get(server, "operator-token", route.path), http.StatusOK, route.fallback, nil)
			check(t, get(server, "operator-token", route.path+"?limit=1"), http.StatusOK, route.fallback, []string{route.fallbackTotal, "1", "0"})
			checkBadPage(t, get(server, "operator-token", route.path+"?limit=0"), limitMessage)
		})
	}
}
