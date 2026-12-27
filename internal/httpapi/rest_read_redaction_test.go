package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const (
	rawRowToken  = "cv_pat_fixtureid_Ab3dE6gH9jK2mN5pQ8sT1vW4yZ7bC0eF3hJ6kM9nP2r"
	rawRowAppKey = "fixture-stored-app-key-value"
	rawRowDigest = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
	rawRowBody   = "Rotate " + rawRowToken + " and " + rawRowAppKey + "\n"
)

type readSecretSource struct {
	values []string
	err    error
}

func (s readSecretSource) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	return s.values, s.err
}

// rawRowFixture stores a task and events the way rows stored before redaction
// reached them look: secrets in the title, body, and event payloads.
func rawRowFixture(t *testing.T, id string, secrets redact.SecretSource, configure ...func(*core.Task)) (context.Context, store.Store, *Server) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: id, Workspace: "demo", Repo: "api", Title: "Rotate " + rawRowToken, Body: rawRowBody, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	for _, apply := range configure {
		apply(&task)
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, event := range []core.Event{
		{TaskID: id, Kind: "work_order.progress_reported", Payload: core.JSONPayload(map[string]any{"message": "stored raw " + rawRowToken, "nested": map[string]any{"key": rawRowAppKey}})},
		{TaskID: id, Kind: "artifact.recorded", Payload: core.JSONPayload(map[string]any{"artifact_id": rawRowDigest, "count": 7})},
		{TaskID: id, Kind: "dispatch.failed", Payload: core.JSONPayload(map[string]any{"error": "failed raw " + rawRowToken, "attempt": 1})},
		{TaskID: id, Kind: "context.artifact_fetch_observed", Payload: core.JSONPayload(map[string]any{"outcome": "observed raw " + rawRowToken})},
	} {
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.WorkOrders = &workorder.Service{Store: st, RedactionSecrets: secrets}
	return ctx, st, server
}

func requireRawRowsUnchanged(ctx context.Context, t *testing.T, st store.Store, id string) {
	t.Helper()
	task, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Body != rawRowBody || !strings.Contains(task.Title, rawRowToken) {
		t.Fatal("the read rewrote the stored task row")
	}
	events, err := st.ListEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		found = found || (event.Kind == "work_order.progress_reported" && strings.Contains(string(event.Payload), rawRowToken))
	}
	if !found {
		t.Fatal("the read rewrote the recorded event")
	}
}

func requireNoRawRowSecret(t *testing.T, name, text string) {
	t.Helper()
	if strings.Contains(text, rawRowToken) || strings.Contains(text, rawRowAppKey) {
		t.Fatalf("%s serves a stored secret", name)
	}
}

// readStreamToFirstPoll serves the event stream until its first poll has read
// the store, then cancels the request through the store hook.
func readStreamToFirstPoll(t *testing.T, server *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), store.SystemActor()))
	defer cancel()
	server.Store = &observedStore{Store: server.Store, afterHook: cancel}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+id+"/events/stream", nil).WithContext(ctx)
	response := httptest.NewRecorder()
	authenticatedMemoryHandler(server).ServeHTTP(response, request)
	return response
}

// TestRESTReadsRedactRowsStoredRawWithoutRewritingThem covers GET task, GET
// events, and the event stream (req-security-boundaries REQ-3, REQ-5).
func TestRESTReadsRedactRowsStoredRawWithoutRewritingThem(t *testing.T) {
	t.Parallel()
	const id = "raw-row"
	ctx, st, server := rawRowFixture(t, id, readSecretSource{values: []string{rawRowAppKey}})
	handler := authenticatedMemoryHandler(server)
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d", path, response.Code)
		}
		return response
	}

	task := get("/v1/tasks/" + id)
	requireNoRawRowSecret(t, "getTask", task.Body.String())
	var served struct {
		ID         string          `json:"id"`
		Title      string          `json:"title"`
		Body       string          `json:"body"`
		NextAction json.RawMessage `json:"next_action"`
	}
	if err := json.Unmarshal(task.Body.Bytes(), &served); err != nil {
		t.Fatal(err)
	}
	if served.ID != id || served.Body != "Rotate [REDACTED:pattern] and [REDACTED:exact]\n" || served.Title != "Rotate [REDACTED:pattern]" || len(served.NextAction) == 0 {
		t.Fatalf("getTask served id=%q next_action=%d bytes, redacted body=%t", served.ID, len(served.NextAction), served.Body == "Rotate [REDACTED:pattern] and [REDACTED:exact]\n")
	}

	events := get("/v1/tasks/" + id + "/events")
	requireNoRawRowSecret(t, "listEvents", events.Body.String())
	var listed []core.Event
	if err := json.Unmarshal(events.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	redacted, digest := false, false
	for _, event := range listed {
		if event.Kind == "work_order.progress_reported" {
			redacted = strings.Contains(string(event.Payload), "stored raw [REDACTED:pattern]") && strings.Contains(string(event.Payload), "[REDACTED:exact]")
		}
		if event.Kind == "artifact.recorded" {
			digest = strings.Contains(string(event.Payload), rawRowDigest) && strings.Contains(string(event.Payload), `"count":7`)
		}
	}
	if !redacted || !digest {
		t.Fatalf("listEvents redacted=%t kept digest=%t", redacted, digest)
	}

	stream := readStreamToFirstPoll(t, server, id)
	requireNoRawRowSecret(t, "streamEvents", stream.Body.String())
	frames := stream.Body.String()
	if !strings.Contains(frames, "event: activity") || !strings.Contains(frames, "stored raw [REDACTED:pattern]") || !strings.Contains(frames, rawRowDigest) {
		t.Fatalf("stream did not serve the redacted events: %d bytes", len(frames))
	}

	requireRawRowsUnchanged(ctx, t, st, id)
}

// TestRESTReadsRefuseWhenSecretsCannotBeRead proves no stored text is served
// when the redactor can't be built.
func TestRESTReadsRefuseWhenSecretsCannotBeRead(t *testing.T) {
	t.Parallel()
	const id = "raw-row-refused"
	ctx, st, server := rawRowFixture(t, id, readSecretSource{err: errors.New("key decrypt failed")})
	handler := authenticatedMemoryHandler(server)
	events, err := st.ListEvents(ctx, id)
	if err != nil || len(events) == 0 {
		t.Fatalf("events=%d err=%v", len(events), err)
	}
	for _, path := range []string{
		"/v1/tasks/" + id, "/v1/tasks/" + id + "/events",
		"/v1/tasks/" + id + "/activity", "/v1/tasks/" + id + "/activity?view=bounded", "/v1/tasks/" + id + "/history",
		fmt.Sprintf("/v1/tasks/%s/audit/event/%d", id, events[0].ID),
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusInternalServerError || strings.TrimSpace(response.Body.String()) != "internal server error" {
			t.Fatalf("%s status=%d body bytes=%d", path, response.Code, response.Body.Len())
		}
	}
	ctxStream, cancel := context.WithCancel(store.WithActor(context.Background(), store.SystemActor()))
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+id+"/events/stream", nil).WithContext(ctxStream)
	stream := httptest.NewRecorder()
	handler.ServeHTTP(stream, request)
	if body := stream.Body.String(); body != "event: error\ndata: {}\n\n" {
		t.Fatalf("stream served %d bytes instead of one error frame", len(body))
	}
	requireRawRowsUnchanged(ctx, t, st, id)
}

// TestWorkOrderDeliversTaskBodyByteExactWhileRESTRedacts walks the path work
// orders use: get_work_order over MCP delivers the stored body as submitted,
// while the REST and MCP task reads serve it redacted
// (req-intake-and-triage AC-1.2; req-security-boundaries REQ-3).
func TestWorkOrderDeliversTaskBodyByteExactWhileRESTRedacts(t *testing.T) {
	t.Parallel()
	const body = "Rotate this leaked value: " + rawRowToken + "\n\n- keep **markdown**  spacing\n"
	f := newDeliveryFixture(t, "exact-delivery", func(task *core.Task) { task.Body = body })
	order := f.order(t, core.StageImplement)
	const session = "exact-delivery-session"
	for _, path := range []string{"/activity", "/activity?view=bounded"} {
		page := httptest.NewRecorder()
		authenticatedMemoryHandler(f.server).ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+f.task.ID+path, nil))
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "[REDACTED:pattern]") {
			t.Fatalf("%s status=%d without a redaction mark", path, page.Code)
		}
		requireNoRawRowSecret(t, path, page.Body.String())
	}
	f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "delivery-token", "agent": "claude-code", "model": "claude-opus-5-5", "lease_seconds": 3600}))
	_, contractText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
	var contract struct {
		Task struct {
			Body string `json:"body"`
		} `json:"task"`
	}
	if err := json.Unmarshal([]byte(contractText), &contract); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(contract.Task.Body), []byte(body)) {
		t.Fatal("get_work_order did not deliver the task body byte for byte")
	}

	response := httptest.NewRecorder()
	authenticatedMemoryHandler(f.server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+f.task.ID, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("getTask status=%d", response.Code)
	}
	requireNoRawRowSecret(t, "getTask", response.Body.String())

	stored, err := f.store.GetTask(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Body != body {
		t.Fatal("the store does not hold the body as submitted")
	}
}

type failingPlanningAgent struct {
	err    error
	before func()
}

func (a failingPlanningAgent) Run(context.Context, string, inprocess.Input) (inprocess.Result, error) {
	if a.before != nil {
		a.before()
	}
	return inprocess.Result{}, a.err
}

// contextReadSecretSource fails the way a store read does once its context has
// ended.
type contextReadSecretSource struct{ values []string }

func (s contextReadSecretSource) ListGitHubAppKeysForRedaction(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.values, nil
}

// TestPlanningRunFailureLogsRedactedDetail covers the planning log line,
// including a request whose client disconnected before the failure, whose
// cancelled context must not cost the secret read (req-security-boundaries
// REQ-2).
func TestPlanningRunFailureLogsRedactedDetail(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "planning-log-session"})
	if err != nil {
		t.Fatal(err)
	}
	requestCtx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.WorkOrders = &workorder.Service{Store: st, RedactionSecrets: contextReadSecretSource{values: []string{rawRowAppKey}}}
	server.Planning = &planning.Service{Store: st, Agent: failingPlanningAgent{err: errors.New("model failed holding " + rawRowToken + " and " + rawRowAppKey), before: disconnect}, Model: "planner", Prompt: planningHTTPPrompt}
	logged := captureLog(t)
	request := httptest.NewRequest(http.MethodPost, "/v1/planning-sessions/"+session.ID+"/messages", strings.NewReader(`{"content":"Plan this"}`)).WithContext(requestCtx)
	request.Header.Set("Authorization", "Bearer token")
	server.Handler().ServeHTTP(httptest.NewRecorder(), request)
	text := logged.String()
	if !strings.Contains(text, "planning session "+session.ID+" run failed") {
		t.Fatalf("no failure line in %d bytes of log", len(text))
	}
	requireNoRawRowSecret(t, "planning log", text)
	if !strings.Contains(text, "[REDACTED:pattern]") || !strings.Contains(text, "[REDACTED:exact]") {
		t.Fatalf("the log line lost its detail in %d bytes of log", len(text))
	}
}

// rawRoute is one route of the redaction table over a task and events stored
// raw. prepare completes the fixture and can replace the path or the request.
type rawRoute struct {
	name, method, path, body string
	status                   int
	task                     func(*core.Task)
	prepare                  func(*testing.T, *rawRouteRun)
	// want is text the answer must hold, so each row proves that the text
	// that carried the secret really was served.
	want []string
}

type rawRouteRun struct {
	ctx     context.Context
	st      store.Store
	server  *Server
	id      string
	path    string
	request func(*http.Request)
}

func (route rawRoute) run(t *testing.T) {
	t.Helper()
	const id = "raw-route"
	configure := []func(*core.Task){}
	if route.task != nil {
		configure = append(configure, route.task)
	}
	ctx, st, server := rawRowFixture(t, id, readSecretSource{values: []string{rawRowAppKey}}, configure...)
	run := &rawRouteRun{ctx: ctx, st: st, server: server, id: id, path: strings.ReplaceAll(route.path, "{id}", id)}
	if route.prepare != nil {
		route.prepare(t, run)
	}
	before, err := st.ListEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	recorded := map[int64]string{}
	for _, event := range before {
		recorded[event.ID] = string(event.Payload)
	}
	request := authenticatedMemoryRead(server, httptest.NewRequest(route.method, run.path, strings.NewReader(route.body)))
	if run.request != nil {
		run.request(request)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	text := response.Body.String()
	requireNoRawRowSecret(t, route.name, text)
	if response.Code != route.status {
		t.Fatalf("status=%d, want %d: %s", response.Code, route.status, text)
	}
	for _, want := range route.want {
		if !strings.Contains(text, want) {
			t.Fatalf("the answer lacks %q: %s", want, text)
		}
	}
	requireRawRowsUnchanged(ctx, t, st, id)
	after, err := st.ListEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for _, event := range after {
		if payload, ok := recorded[event.ID]; ok {
			kept++
			if payload != string(event.Payload) {
				t.Fatalf("the route rewrote event %d", event.ID)
			}
		}
	}
	if kept != len(recorded) || kept == 0 {
		t.Fatalf("%d of %d recorded events remain", kept, len(recorded))
	}
}

// partBeforeCut is too short a part of a token for any pattern to match.
const partBeforeCut = 13

const (
	shownRawBody  = `"body":"Rotate [REDACTED:pattern] and [REDACTED:exact]\n"`
	shownRawEvent = `stored raw [REDACTED:pattern]`
	shownRawHuman = `failed raw [REDACTED:pattern]`
)

// TestTaskPageHistoryAuditAndGateActsRedactRowsStoredRaw covers the task page,
// the history, the audit view, and the answers of the gate acts.
// case: req-security-boundaries REQ-3
func TestTaskPageHistoryAuditAndGateActsRedactRowsStoredRaw(t *testing.T) {
	t.Parallel()
	gate := func(task *core.Task) {
		task.State, task.GateKind = core.TaskAwaiting, core.GateKindMergeApproval
		task.ReviewedHeadSHA = "reviewed-head"
	}
	for _, route := range []rawRoute{
		{name: "complete activity", method: http.MethodGet, path: "/v1/tasks/{id}/activity", status: http.StatusOK, want: []string{shownRawBody, shownRawEvent, shownRawHuman, "observed raw [REDACTED:pattern]", rawRowDigest}},
		{name: "bounded activity", method: http.MethodGet, path: "/v1/tasks/{id}/activity?view=bounded", status: http.StatusOK, want: []string{shownRawBody, `"payload":{"attempt":1,"error":"` + shownRawHuman, `"dispatch_failure":{"at":"`, `"error":"` + shownRawHuman + `","event_id":`}},
		{name: "history", method: http.MethodGet, path: "/v1/tasks/{id}/history", status: http.StatusOK, want: []string{shownRawEvent, shownRawHuman, rawRowDigest}},
		{name: "human history", method: http.MethodGet, path: "/v1/tasks/{id}/history?selection=human", status: http.StatusOK, want: []string{shownRawHuman}},
		{name: "event audit", method: http.MethodGet, status: http.StatusOK, want: []string{`"kind":"event"`, shownRawEvent, "[REDACTED:exact]"}, prepare: func(t *testing.T, run *rawRouteRun) {
			events, err := run.st.ListEvents(run.ctx, run.id)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Kind == "work_order.progress_reported" {
					run.path = fmt.Sprintf("/v1/tasks/%s/audit/event/%d", run.id, event.ID)
				}
			}
		}},
		{name: "work order audit", method: http.MethodGet, path: "/v1/tasks/{id}/audit/work-order/raw-order", status: http.StatusOK, want: []string{`"kind":"work-order"`, `"progress":"order raw [REDACTED:pattern]"`}, prepare: func(t *testing.T, run *rawRouteRun) {
			if err := run.st.CreateJob(run.ctx, core.Job{ID: "raw-order", TaskID: run.id, Stage: core.StageImplement, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			if err := storetest.For(run.st).CreateWorkOrder(run.ctx, core.WorkOrder{ID: "raw-order", TaskID: run.id, JobID: "raw-order", Stage: core.StageImplement, State: core.WorkOrderQueued, Progress: "order raw " + rawRowToken}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "close", method: http.MethodPost, path: "/v1/tasks/{id}/close", body: `{}`, status: http.StatusOK, want: []string{shownRawBody, `"state":"closed"`}},
		{name: "approve", method: http.MethodPost, path: "/v1/tasks/{id}/review", body: `{"action":"approve","reason_code":"approved"}`, status: http.StatusAccepted, task: gate, want: []string{shownRawBody, `"checkout_command"`}},
		{name: "merge an approved task", method: http.MethodPost, path: "/v1/tasks/{id}/merge", status: http.StatusOK, want: []string{shownRawBody, `"state":"merged"`},
			task: func(task *core.Task) { task.State = core.TaskMerged },
			prepare: func(_ *testing.T, run *rawRouteRun) {
				run.server.OnMerge = func(context.Context, core.Task, core.Actor) error { return nil }
			}},
		{name: "merge at the gate", method: http.MethodPost, path: "/v1/tasks/{id}/merge", status: http.StatusOK, task: gate, want: []string{shownRawBody, `"state":"merged"`},
			prepare: func(_ *testing.T, run *rawRouteRun) {
				run.server.OnGateMerge = func(_ context.Context, task core.Task, _ core.Actor) (core.Task, error) {
					task.State = core.TaskMerged
					return task, nil
				}
			}},
	} {
		t.Run(route.name, func(t *testing.T) { t.Parallel(); route.run(t) })
	}
}

// TestOtherTaskAnswersRedactRowsStoredRaw covers every other REST answer that
// holds a stored task.
// case: req-security-boundaries REQ-3
func TestOtherTaskAnswersRedactRowsStoredRaw(t *testing.T) {
	t.Parallel()
	queued := func(task *core.Task) { task.State, task.NextStage = core.TaskQueued, core.StageImplement }
	blocker := func(t *testing.T, run *rawRouteRun) {
		if err := run.st.CreateTask(run.ctx, core.Task{ID: "blocker", Workspace: "demo", Repo: "api", Title: "Blocker", State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	crate := func(t *testing.T, run *rawRouteRun) string {
		created, err := run.st.(store.CrateStore).CreateCrate(run.ctx, store.CrateInput{Name: "Raw rows"})
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	plan := mustJSONText(t, map[string]any{"plan": httpPlan, "reason": "Use this plan.", "request_id": "raw-plan"})
	for _, route := range []rawRoute{
		{name: "task list", method: http.MethodGet, path: "/v1/tasks", status: http.StatusOK, want: []string{shownRawBody}},
		{name: "task operations", method: http.MethodGet, path: "/v1/task-operations", status: http.StatusOK, want: []string{shownRawBody}},
		{name: "inbox", method: http.MethodGet, path: "/v1/next-actions", status: http.StatusOK, want: []string{`"title":"Rotate [REDACTED:pattern]"`},
			task: func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindMergeApproval }},
		{name: "redispatch", method: http.MethodPost, path: "/v1/tasks/{id}/redispatch", status: http.StatusAccepted, task: queued, want: []string{shownRawBody}},
		{name: "clear the assignee", method: http.MethodPut, path: "/v1/tasks/{id}/assignee", body: `{}`, status: http.StatusOK, want: []string{shownRawBody}},
		{name: "add a dependency", method: http.MethodPost, path: "/v1/tasks/{id}/dependencies", body: `{"depends_on_task_id":"blocker","reason":"Needs it.","request_id":"raw-add"}`, status: http.StatusOK, task: queued, prepare: blocker, want: []string{shownRawBody, `"added":true`}},
		{name: "remove a dependency", method: http.MethodDelete, path: "/v1/tasks/{id}/dependencies/blocker", body: `{"reason":"Not needed.","request_id":"raw-remove"}`, status: http.StatusOK, task: queued, want: []string{shownRawBody, `"removed":true`},
			prepare: func(t *testing.T, run *rawRouteRun) {
				blocker(t, run)
				if _, err := run.st.AddTaskDependency(run.ctx, store.DependencyAdditionRequest{TaskID: run.id, DependsOnTaskID: "blocker", Reason: "Needs it.", RequestID: "raw-seed"}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "attach a plan", method: http.MethodPost, path: "/v1/tasks/{id}/plan", body: plan, status: http.StatusOK, want: []string{shownRawBody, `"plan_version":1`},
			task: func(task *core.Task) {
				task.State, task.NextStage, task.PlanState = core.TaskQueued, core.StageSpec, core.PlanNeeded
			}},
		{name: "change the policy", method: http.MethodPost, path: "/v1/tasks/{id}/policy", body: `{"verify_stage":true,"reason":"Verify it.","request_id":"raw-policy"}`, status: http.StatusOK, task: queued, want: []string{shownRawBody}},
		{name: "attach a branch", method: http.MethodPost, path: "/v1/tasks/{id}/branch", body: `{"branch":"feature/raw-rows"}`, status: http.StatusOK, task: queued, want: []string{shownRawBody, `"branch":"feature/raw-rows"`}},
		{name: "join a crate", method: http.MethodPut, path: "/v1/tasks/{id}/crate", status: http.StatusOK, want: []string{shownRawBody, `"name":"Raw rows"`},
			prepare: func(t *testing.T, run *rawRouteRun) {
				body := mustJSONText(t, map[string]any{"crate_id": crate(t, run)})
				run.request = func(request *http.Request) {
					request.Body, request.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
				}
			}},
		{name: "leave a crate", method: http.MethodDelete, path: "/v1/tasks/{id}/crate", status: http.StatusOK, want: []string{shownRawBody},
			prepare: func(t *testing.T, run *rawRouteRun) {
				if _, err := run.st.(store.CrateStore).SetTaskCrate(run.ctx, run.id, crate(t, run), nil); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "start over", method: http.MethodPost, path: "/v1/tasks/{id}/restart", body: `{"request_id":"raw-restart","reason":"Fresh start"}`, status: http.StatusCreated, want: []string{shownRawBody, `"successor":`}},
		{name: "adjudicate findings", method: http.MethodPost, path: "/v1/tasks/{id}/adjudicate-findings", body: `{"adjudications":[{"finding_id":"F-1-1-1","resolution":"overruled","rationale":"Confirmed safe."}]}`, status: http.StatusOK, want: []string{shownRawBody, `"findings":[`},
			task: func(task *core.Task) {
				task.State, task.GateKind = core.TaskAwaiting, core.GateKindFindingDispute
			},
			prepare: func(t *testing.T, run *rawRouteRun) {
				if err := run.st.CreateJob(run.ctx, core.Job{ID: "raw-review", TaskID: run.id, Stage: core.StageReview, State: core.JobPending}); err != nil {
					t.Fatal(err)
				}
				if err := storetest.For(run.st).CreateWorkOrder(run.ctx, core.WorkOrder{ID: "raw-review", TaskID: run.id, JobID: "raw-review", Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1}); err != nil {
					t.Fatal(err)
				}
				plane := taskops.New(run.st)
				if err := plane.AcceptReviewDecision(run.ctx, core.ReviewDecision{TaskID: run.id, JobID: "raw-review", ReviewWorkOrderID: "raw-review", ReviewRound: 1, ReviewSeat: 1, Verdict: "changes_requested", ReasonCode: "bug", Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "disputed", RequestedFix: "fix"}}}); err != nil {
					t.Fatal(err)
				}
				if err := plane.RecordFindingDispositions(run.ctx, run.id, []core.FindingDisposition{{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "The rule holds."}}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "staleness follow-up", method: http.MethodPost, status: http.StatusCreated, want: []string{`"created":true`, "Delivery link: https://example.test/pull/1?key=[REDACTED:pattern]"},
			task: func(task *core.Task) { task.State = core.TaskMerged },
			prepare: func(t *testing.T, run *rawRouteRun) {
				statement := []core.RequirementStatement{{ID: "REQ-1", Statement: "Delivery stays aligned."}}
				requirement, first, err := run.st.CreateRequirement(run.ctx, core.Requirement{ID: "req-raw", Title: "Raw"}, core.RequirementVersion{Content: "# First intent.", Statements: statement, Origin: core.RequirementOriginOperator})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = run.st.ConfirmRequirementVersion(run.ctx, requirement.ID, first.Version); err != nil {
					t.Fatal(err)
				}
				if err = run.st.AppendEvent(run.ctx, core.Event{TaskID: run.id, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{"id": requirement.ID, "version": first.Version})}); err != nil {
					t.Fatal(err)
				}
				second, err := run.st.ProposeRequirementVersion(run.ctx, core.RequirementVersion{RequirementID: requirement.ID, Content: "# Second intent.", Statements: statement, Origin: core.RequirementOriginOperator})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = run.st.ConfirmRequirementVersion(run.ctx, requirement.ID, second.Version); err != nil {
					t.Fatal(err)
				}
				if err = run.st.AppendEvent(run.ctx, core.Event{TaskID: run.id, Kind: "merge.confirmed", At: time.Now().UTC().Add(time.Minute), Payload: core.JSONPayload(map[string]any{"url": "https://example.test/pull/1?key=" + rawRowToken, "task_title": "Raw"})}); err != nil {
					t.Fatal(err)
				}
				run.server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Investigate stale delivery", nil }
				read := httptest.NewRecorder()
				run.server.Handler().ServeHTTP(read, authenticatedMemoryRead(run.server, httptest.NewRequest(http.MethodGet, "/v1/requirements/"+requirement.ID, nil)))
				var view requirementView
				if read.Code != http.StatusOK || json.Unmarshal(read.Body.Bytes(), &view) != nil || len(view.Staleness.Deliveries) != 1 {
					t.Fatalf("requirement status=%d deliveries=%d", read.Code, len(view.Staleness.Deliveries))
				}
				run.path = fmt.Sprintf("/v1/requirements/%s/staleness/%s/follow-up", requirement.ID, view.Staleness.Deliveries[0].SignalID)
			}},
		{name: "request changes", method: http.MethodPost, path: "/v1/tasks/{id}/request-changes", body: mustJSONText(t, map[string]any{"feedback": "Remove " + rawRowToken}), status: http.StatusAccepted, want: []string{shownRawBody, `"feedback":"Remove [REDACTED:pattern]"`},
			task: func(task *core.Task) {
				task.NextStage, task.RecoveryStage, task.Branch = core.StageReview, core.StageImplement, "conveyor/task-raw-route"
			},
			prepare: func(t *testing.T, run *rawRouteRun) {
				if err := run.st.CreateJob(run.ctx, core.Job{ID: run.id + "-review-1-seat-1", TaskID: run.id, Stage: core.StageReview, State: core.JobDone, StartedAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				if _, err := taskops.New(run.st).Perform(run.ctx, run.id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
					t.Fatal(err)
				}
				run.server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{ID: "session_local", OwnerUserID: "local-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator, Method: core.CredentialMethodSession}}
				run.request = func(request *http.Request) {
					request.Header.Del("Authorization")
					request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
					request.Header.Set("X-Conveyor-CSRF", "1")
					request.Header.Set("Origin", "http://example.com")
				}
			}},
	} {
		t.Run(route.name, func(t *testing.T) { t.Parallel(); route.run(t) })
	}
}

// crossing returns text whose token starts before bytes ahead of the cut and
// ends after it. With partBeforeCut, text that is cut first keeps a part of
// the token that no pattern matches.
func crossing(cut, before int) string {
	return strings.Repeat("a", cut-before) + " " + rawRowToken
}

// TestTaskReadsRedactBeforeTheyCutText proves the order of the two steps. In
// each case the token crosses the position where the read cuts or drops text.
// case: req-security-boundaries REQ-3
func TestTaskReadsRedactBeforeTheyCutText(t *testing.T) {
	t.Parallel()
	const id, fragment = "raw-cut", "cv_pat_fixtu"
	ctx, st, server := rawRowFixture(t, id, readSecretSource{})
	if err := st.CreateJob(ctx, core.Job{ID: "raw-cut-order", TaskID: id, Stage: core.StageImplement, State: core.JobRunning}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: "raw-cut-order", TaskID: id, JobID: "raw-cut-order", Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	filler := strings.Repeat("f", taskEventPayloadLimit)
	for _, event := range []core.Event{
		{Kind: "work_order.progress_reported", JobID: "raw-cut-order", Payload: core.JSONPayload(map[string]any{"message": crossing(120, partBeforeCut)})},
		{Kind: "dispatch.failed", Payload: core.JSONPayload(map[string]any{"error": crossing(taskSummaryTextMaxBytes, partBeforeCut)})},
		// The payload is over the presentation limit and its token crosses it.
		{Kind: "merge.failed", Payload: json.RawMessage(`{"error":"` + crossing(taskEventPayloadLimit-10, partBeforeCut) + `","attempt":3}`)},
		// The stored ID is over the index's ID bound and its token crosses it.
		{Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"filler": filler, "review_round": 1, "reviews": []any{map[string]any{"review_work_order_id": crossing(payloadIndexMaxIDBytes, 40)}}})},
		{Kind: "work_order.plan_revision_requested", Payload: core.JSONPayload(map[string]any{"rationale": "Revise it.", "plan_version": 1})},
	} {
		event.TaskID = id
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	operator := store.WithActor(ctx, store.Actor{ID: "user:usr-raw", Role: core.ActorHuman})
	if err := st.CreateIntervention(operator, core.Intervention{TaskID: id, Action: core.InterventionRedirect, ReasonCode: "plan-revision-declined", Comment: crossing(taskSummaryTextMaxBytes, partBeforeCut)}); err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		response := httptest.NewRecorder()
		authenticatedMemoryHandler(server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+id+path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d", path, response.Code)
		}
		return response.Body.String()
	}
	index := `"review_work_order_ids":["` + strings.Repeat("a", payloadIndexMaxIDBytes-40) + ` [REDACTED:pattern]"]`
	label := `"last_agent_activity_label":"Progress: ` + strings.Repeat("a", 107) + ` [REDACTED:pa` + "…"
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/history", []string{index, `"payload_omitted":true`, `"payload_index":{"attempt":3}`}},
		{"/history?selection=human", []string{index, `"payload_index":{"attempt":3}`}},
		{"/activity?view=bounded", []string{index, label, `"payload_index":{"attempt":3}`, `"dispatch_failure":{"at":"`, `"plan_cycles":[{`, `"user_id":"usr-raw"`, `"intervention_id":`}},
		{"/activity", []string{label}},
	} {
		text := get(tc.path)
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %.200q", tc.path, want)
			}
		}
		if at := strings.Index(text, fragment); at >= 0 {
			t.Errorf("%s serves a part of the token after %.80q", tc.path, text[max(0, at-80):at])
		}
	}
	requireRawRowsUnchanged(ctx, t, st, id)
}

// countingReadSecretSource counts the reads of a source that no cache keeps.
type countingReadSecretSource struct{ reads *atomic.Int64 }

func (s countingReadSecretSource) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	s.reads.Add(1)
	return []string{rawRowAppKey}, nil
}

// TestTaskReadsBuildOneRedactorPerRequest keeps the cost of a long history to
// one read of the stored secrets. The task has a closing report, whose text the
// bounded page renders in a step of its own.
func TestTaskReadsBuildOneRedactorPerRequest(t *testing.T) {
	t.Parallel()
	const id, orderID = "raw-once", "raw-once-order"
	reads := &atomic.Int64{}
	ctx, st, server := rawRowFixture(t, id, countingReadSecretSource{reads: reads})
	if err := st.CreateJob(ctx, core.Job{ID: orderID, TaskID: id, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: orderID, TaskID: id, JobID: orderID, Stage: core.StageImplement, State: core.WorkOrderQueued, Progress: "order raw " + rawRowToken}); err != nil {
		t.Fatal(err)
	}
	report := func(message string) {
		if err := st.AppendEvent(ctx, core.Event{TaskID: id, JobID: orderID, Kind: progressReportedEventKind, Payload: core.JSONPayload(map[string]any{"work_order_id": orderID, "message": message})}); err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, orderID, core.WorkOrderClaim{SessionID: "raw-once-session", ClientToken: "test-token", ClaimantID: "worker", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	report("closing raw " + rawRowToken + " and " + rawRowAppKey)
	claimed.State = core.WorkOrderSubmitted
	if err := storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
	report("A report after the submission.")
	events, err := st.ListEvents(ctx, id)
	if err != nil || len(events) == 0 {
		t.Fatalf("events=%d err=%v", len(events), err)
	}
	var recorded int64
	for _, event := range events {
		if event.Kind == "dispatch.failed" {
			recorded = event.ID
		}
	}
	for _, tc := range []struct{ path, want string }{
		{"/activity", shownRawEvent},
		{"/activity?view=bounded", `"text":"closing raw [REDACTED:pattern] and [REDACTED:exact]"`},
		{"/history", shownRawEvent},
		{fmt.Sprintf("/audit/event/%d", recorded), shownRawHuman},
		{"/audit/work-order/" + orderID, "order raw [REDACTED:pattern]"},
	} {
		reads.Store(0)
		response := httptest.NewRecorder()
		authenticatedMemoryHandler(server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+id+tc.path, nil))
		text := response.Body.String()
		requireNoRawRowSecret(t, tc.path, text)
		if response.Code != http.StatusOK || !strings.Contains(text, tc.want) {
			t.Fatalf("%s status=%d lacks %q", tc.path, response.Code, tc.want)
		}
		if got := reads.Load(); got != 1 {
			t.Errorf("%s read the stored secrets %d times, want 1", tc.path, got)
		}
	}
}
