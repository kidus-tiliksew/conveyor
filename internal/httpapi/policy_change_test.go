package httpapi

import (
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
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func TestTaskPolicyHTTPBoundary(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := st.CreateTask(ctx, core.Task{ID: "policy-task", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"verify_stage":true,"reason":"operator exception","request_id":"policy-1"}`, http.StatusOK},
		{`{"verify_stage":true,"reason":"operator exception","request_id":"policy-1"}`, http.StatusOK},
		{`{"verify_stage":false,"reason":"operator exception","request_id":"policy-1"}`, http.StatusConflict},
		{`{"verify_stage":false,"reason":" ","request_id":"blank"}`, http.StatusBadRequest},
		{`{"verify_stage":false,"reason":"operator exception"}`, http.StatusBadRequest},
		{`{"verify_stage":false,"reason":"x","request_id":"h","harness":"codex"}`, http.StatusBadRequest},
		{`{"stage_timeouts":{"implement":"1h"},"reason":"x","request_id":"timeout"}`, http.StatusBadRequest},
		{`{"stage_timeouts":{"verify":"0s"},"reason":"x","request_id":"timeout"}`, http.StatusBadRequest},
		{`{"setup":"default","reason":"x","request_id":"setup"}`, http.StatusBadRequest},
		{`{"verify_stage":true,"reason":"x","request_id":"two"} {}`, http.StatusBadRequest},
		{`{"review_distinct_models":true,"reason":"panel repeats a model","request_id":"distinct-1"}`, http.StatusOK},
		{`{"review_distinct_models":true,"reason":"panel repeats a model","request_id":"distinct-1"}`, http.StatusOK},
		{`{"review_distinct_models":false,"reason":"panel repeats a model","request_id":"distinct-1"}`, http.StatusConflict},
		{`{"review_distinct_models":"on","reason":"x","request_id":"distinct-2"}`, http.StatusBadRequest},
		{`{"review_distinct_models":false,"reason":" ","request_id":"distinct-3"}`, http.StatusBadRequest},
		{`{"reason":"no policy field","request_id":"distinct-4"}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/policy-task/policy", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer user-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != tc.status {
			t.Fatalf("%s: %d %s", tc.body, response.Code, response.Body)
		}
	}
	stored, err := st.GetTask(ctx, "policy-task")
	if err != nil {
		t.Fatal(err)
	}
	if !stored.SetupContract.Review.DistinctModels {
		t.Fatalf("frozen policy after the change: %+v", stored.SetupContract.Review)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/policy-task/setup", strings.NewReader(`{"setup":"default"}`))
	req.Header.Set("Authorization", "Bearer user-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusGone {
		t.Fatalf("retired setup status: %d", response.Code)
	}
}

func TestVerifyPolicyRejectsLocalExecutionFields(t *testing.T) {
	for _, field := range []string{"harness", "model", "effort", "argv", "verify_concurrency"} {
		if forbiddenExecutionField(map[string]any{"execution": map[string]any{field: "local"}}) == "" {
			t.Fatalf("policy accepts %s", field)
		}
	}
}

// policyHTTPFixture serves the router over a memory store with the shared
// bearer token "user-token".
func policyHTTPFixture(t *testing.T) (*Server, store.Store, http.Handler) {
	t.Helper()
	st := store.NewMemory()
	cfg := &config.Config{
		Workspace: "demo",
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"spec":      {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
		Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor.git", Base: "main"}},
	}
	provider := func(context.Context) (*config.Config, error) { return cfg, nil }
	server := NewServer(st)
	server.Workspace = "demo"
	server.BearerToken = "user-token"
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}
	return server, st, server.Handler()
}

// laterRoundSetup names the one task that a case of
// TestTaskPolicyLaterRoundReviewHTTP starts from.
type laterRoundSetup string

const (
	// laterClaimed is a running task whose implement order is claimed.
	laterClaimed laterRoundSetup = "claimed"
	// laterApproved is an approved task.
	laterApproved laterRoundSetup = "approved"
	// laterWaiting is a task that waits for a person.
	laterWaiting laterRoundSetup = "waiting"
	// laterVerdict is a task in review with one submitted verdict and one
	// queued seat.
	laterVerdict laterRoundSetup = "verdict"
	// laterUnfrozen is a running task without a frozen policy.
	laterUnfrozen laterRoundSetup = "unfrozen"
	// laterMerged is a merged task.
	laterMerged laterRoundSetup = "merged"
	// laterClosing is a running task that the case itself cancels.
	laterClosing laterRoundSetup = "closing"
	// laterClosed is the laterClosing task, cancelled after the earlier write.
	laterClosed laterRoundSetup = "closed"
)

// Two requests appear in more than one case: as the first write of one case,
// and as the earlier write that a repeat or a reused request ID needs.
const (
	laterWrite   = `{"later_round_review":"delta","reason":"review only new changes","request_id":"later-1"}`
	closingWrite = `{"later_round_review":"delta","max_bounces":6,"refresh_review":"delta","review_min_seats":3,"advisory_polish_max_lines":80,"reason":"lifecycle rule","request_id":"rule-closing"}`
)

// laterRoundHTTPCase is the store and router of one case. No two cases share
// one, so each case runs alone.
type laterRoundHTTPCase struct {
	st       store.Store
	handler  http.Handler
	ctx      context.Context
	contract config.PolicyContract
	// state and orders are what the target task holds before the request
	// under test. Each order reads as its ID and state.
	state  core.TaskState
	orders []string
}

func newLaterRoundHTTPCase(t *testing.T, setup laterRoundSetup) *laterRoundHTTPCase {
	t.Helper()
	_, st, handler := policyHTTPFixture(t)
	c := &laterRoundHTTPCase{
		st: st, handler: handler,
		ctx:      store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"),
		contract: config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}, StageTimeouts: config.PolicyStageTimeouts{Implement: "1h"}, RefreshReview: config.RefreshReviewFull},
		state:    core.TaskRunning,
	}
	switch setup {
	case laterClaimed:
		c.createClaimedTask(t, "later-task", core.WorkOrderClaim{ClaimantID: "worker", SessionID: "session", ClientToken: "session-token"})
		c.orders = []string{"later-task-implement-1 claimed"}
	case laterApproved:
		c.state = core.TaskApproved
		c.createTask(t, core.Task{ID: "approved-task", State: core.TaskApproved, SetupContract: c.contract})
	case laterWaiting:
		c.state = core.TaskAwaiting
		c.createTask(t, core.Task{ID: "waiting-task", Branch: "conveyor/waiting-task", State: core.TaskAwaiting, SetupContract: c.contract})
	case laterVerdict:
		c.createTask(t, core.Task{ID: "verdict-task", Branch: "conveyor/verdict-task", State: core.TaskRunning, NextStage: core.StageReview, SetupContract: c.contract})
		c.submitFirstVerdict(t, "verdict-task")
		c.orders = []string{"verdict-task-review-1-seat-1 submitted", "verdict-task-review-1-seat-2 queued"}
	case laterUnfrozen:
		c.createTask(t, core.Task{ID: "unfrozen-task", Branch: "conveyor/unfrozen-task", State: core.TaskRunning, NextStage: core.StageImplement})
	case laterMerged:
		c.state = core.TaskMerged
		c.createTask(t, core.Task{ID: "merged-task", Branch: "conveyor/merged-task", State: core.TaskMerged, SetupContract: c.contract})
	case laterClosing, laterClosed:
		c.createTask(t, core.Task{ID: "closing-task", Branch: "conveyor/closing-task", State: core.TaskRunning, NextStage: core.StageImplement, SetupContract: c.contract})
	default:
		t.Fatalf("unknown setup %q", setup)
	}
	return c
}

func (c *laterRoundHTTPCase) createTask(t *testing.T, task core.Task) {
	t.Helper()
	task.Workspace, task.Repo, task.CreatedAt = "demo", "conveyor", time.Now().UTC()
	if err := c.st.CreateTask(c.ctx, task); err != nil {
		t.Fatal(err)
	}
}

// createClaimedTask creates a running task and claims its one implement order.
func (c *laterRoundHTTPCase) createClaimedTask(t *testing.T, id string, claim core.WorkOrderClaim) {
	t.Helper()
	c.createTask(t, core.Task{ID: id, State: core.TaskRunning, NextStage: core.StageImplement, SetupContract: c.contract})
	orderID, now := id+"-implement-1", time.Now().UTC()
	if err := c.st.CreateJob(c.ctx, core.Job{ID: orderID, TaskID: id, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: orderID, TaskID: id, JobID: orderID, Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}
	if _, err := taskops.ExecuteWorkOrder(c.ctx, c.st, id, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
		return struct{}{}, c.st.CreateWorkOrderCommand(c.ctx, lease, order)
	}); err != nil {
		t.Fatal(err)
	}
	claim.Agent, claim.Model, claim.Lease, claim.ExecutionTimeout = "test", "m", time.Hour, time.Hour
	if _, err := taskops.New(c.st).ClaimWorkOrder(c.ctx, id, orderID, claim); err != nil {
		t.Fatal(err)
	}
}

// submitFirstVerdict opens a review round of two seats and submits the verdict
// of the first one.
func (c *laterRoundHTTPCase) submitFirstVerdict(t *testing.T, task string) {
	t.Helper()
	var jobs []core.Job
	var seats []core.WorkOrder
	now := time.Now().UTC()
	for seat := 1; seat <= 2; seat++ {
		id := fmt.Sprintf("%s-review-1-seat-%d", task, seat)
		jobs = append(jobs, core.Job{ID: id, TaskID: task, Stage: core.StageReview, State: core.JobPending})
		seats = append(seats, core.WorkOrder{ID: id, JobID: id, TaskID: task, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: seat, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)})
	}
	if err := storetest.CreateReviewRound(c.ctx, c.st, task, jobs, seats); err != nil {
		t.Fatal(err)
	}
	verdict, err := storetest.ClaimWorkOrder(c.ctx, c.st, seats[0].ID, core.WorkOrderClaim{ClaimantID: "reviewer", SessionID: "review-session", ClientToken: "review-token", Agent: "test", Model: "m", Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	verdict.State = core.WorkOrderSubmitted
	if err := storetest.UpdateWorkOrder(c.ctx, c.st, verdict, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
}

func (c *laterRoundHTTPCase) post(task, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task+"/policy", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	c.handler.ServeHTTP(response, req)
	return response
}

type laterRoundSnapshot struct {
	Task   core.Task
	Orders []core.WorkOrder
	Setup  []core.Event
}

// snapshot reads one task, its orders with their authority bodies, and its
// policy-change events. The memory store returns the slices it holds, so the
// snapshot copies those that this fixture fills. A later write then cannot
// change an earlier snapshot.
func (c *laterRoundHTTPCase) snapshot(t *testing.T, id string) laterRoundSnapshot {
	t.Helper()
	task, err := c.st.GetTask(c.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	orders, err := c.st.ListTaskWorkOrdersSnapshot(c.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := c.st.ListEvents(c.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.ID != id {
		t.Fatalf("read task %s: got task %s", id, task.ID)
	}
	task.SetupContract.Review.Seats = slices.Clone(task.SetupContract.Review.Seats)
	current := laterRoundSnapshot{Task: task, Orders: orders}
	for _, event := range events {
		if event.Kind == "task.setup.changed" {
			event.Payload = slices.Clone(event.Payload)
			current.Setup = append(current.Setup, event)
		}
	}
	return current
}

// requireStart checks that the case starts from the task its row names, so an
// unchanged snapshot cannot come from a missing or wrong task.
func (c *laterRoundHTTPCase) requireStart(t *testing.T, before laterRoundSnapshot, setupEvents int) {
	t.Helper()
	var orders []string
	for _, order := range before.Orders {
		orders = append(orders, order.ID+" "+string(order.State))
	}
	if before.Task.State != c.state || !slices.Equal(orders, c.orders) || len(before.Setup) != setupEvents {
		t.Errorf("start of the case: want a %s task with orders %q and %d policy events, got a %s task with orders %q and %d",
			c.state, c.orders, setupEvents, before.Task.State, orders, len(before.Setup))
	}
}

func (c *laterRoundHTTPCase) requireUnchanged(t *testing.T, act string, before, after laterRoundSnapshot) {
	t.Helper()
	if reflect.DeepEqual(after, before) {
		return
	}
	t.Errorf("%s wrote: the snapshot differs", act)
	if !reflect.DeepEqual(after.Task, before.Task) {
		t.Errorf("task differs: want %+v, got %+v", before.Task, after.Task)
	}
	if !reflect.DeepEqual(after.Orders, before.Orders) {
		t.Errorf("order differs: want %+v, got %+v", before.Orders, after.Orders)
	}
	if !reflect.DeepEqual(after.Setup, before.Setup) {
		t.Errorf("event list differs: want %d %+v, got %d %+v", len(before.Setup), before.Setup, len(after.Setup), after.Setup)
	}
}

// accept posts the first write of a task and proves that it was stored: the
// answer names the task and the request, the frozen policy becomes want, and
// the one new event carries the request ID.
func (c *laterRoundHTTPCase) accept(t *testing.T, task, body, token string, want config.PolicyContract) *httptest.ResponseRecorder {
	t.Helper()
	before := c.snapshot(t, task)
	response := c.post(task, body, token)
	stored := c.snapshot(t, task)
	if response.Code != http.StatusOK {
		t.Fatalf("write %s: want %d, got %d %s", body, http.StatusOK, response.Code, response.Body)
	}
	var request, payload struct {
		RequestID string `json:"request_id"`
	}
	var result struct {
		RequestID string `json:"request_id"`
		Task      struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || request.RequestID == "" || result.RequestID != request.RequestID || result.Task.ID != task {
		t.Fatalf("answer to %s: want request %q and task %s, got %s err=%v", body, request.RequestID, task, response.Body, err)
	}
	if !reflect.DeepEqual(before.Task.SetupContract, c.contract) || !reflect.DeepEqual(stored.Task.SetupContract, want) {
		t.Errorf("%s frozen policy after the change: want %+v to become %+v, got %+v to %+v", task, c.contract, want, before.Task.SetupContract, stored.Task.SetupContract)
	}
	if len(before.Setup) != 0 || len(stored.Setup) != 1 {
		t.Fatalf("%s policy events: want 0 before the write and 1 after it, got %d and %d", task, len(before.Setup), len(stored.Setup))
	}
	if err := json.Unmarshal(stored.Setup[0].Payload, &payload); err != nil || payload.RequestID != request.RequestID {
		t.Errorf("%s policy event: want request %q, got %s err=%v", task, request.RequestID, stored.Setup[0].Payload, err)
	}
	return response
}

// repeat posts a request that the store already answered. The answer is the
// first one, byte for byte, and the repeat writes nothing.
func (c *laterRoundHTTPCase) repeat(t *testing.T, act string, first *httptest.ResponseRecorder, task, body, token string) {
	t.Helper()
	before := c.snapshot(t, task)
	again := c.post(task, body, token)
	after := c.snapshot(t, task)
	if again.Code != http.StatusOK {
		t.Errorf("%s: want %d, got %d %s", act, http.StatusOK, again.Code, again.Body)
	}
	if again.Body.String() != first.Body.String() {
		t.Errorf("%s: body mismatch: want the first answer %q, got %q", act, first.Body, again.Body)
	}
	c.requireUnchanged(t, act, before, after)
}

// requireClaim checks that a policy write left the claimed order with its
// session.
func (c *laterRoundHTTPCase) requireClaim(t *testing.T, orderID, session string) {
	t.Helper()
	claimed, err := c.st.GetWorkOrder(c.ctx, orderID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.State != core.WorkOrderClaimed || claimed.SessionID != session {
		t.Errorf("lost session: claimed order %s after the change: want state=%s session=%s, got state=%s session=%s", orderID, core.WorkOrderClaimed, session, claimed.State, claimed.SessionID)
	}
}

// requireControlWrite makes a valid write to a second task of the same store.
// A refusal case expects no change, and a broken route or snapshot would show
// no change too. This write proves that both can show one.
func (c *laterRoundHTTPCase) requireControlWrite(t *testing.T) {
	t.Helper()
	c.createClaimedTask(t, "control-task", core.WorkOrderClaim{ClaimantID: "control-worker", SessionID: "control-session", ClientToken: "control-token"})
	c.accept(t, "control-task", `{"later_round_review":"delta","reason":"control write","request_id":"control-1"}`, "user-token", c.deltaContract())
	c.requireClaim(t, "control-task-implement-1", "control-session")
}

func (c *laterRoundHTTPCase) cancel(t *testing.T, task string) {
	t.Helper()
	if _, err := taskops.New(c.st).Cancel(c.ctx, core.Intervention{TaskID: task, Action: core.InterventionCancel, ReasonCode: "obsolete"}); err != nil {
		t.Fatal(err)
	}
	c.state = core.TaskClosed
	if closed := c.snapshot(t, task); closed.Task.State != core.TaskClosed {
		t.Fatalf("task %s after the cancel: want %s, got %s", task, core.TaskClosed, closed.Task.State)
	}
}

// deltaContract is the frozen policy after a write of later_round_review
// alone: every other setting keeps its value.
func (c *laterRoundHTTPCase) deltaContract() config.PolicyContract {
	want := c.contract
	want.LaterRoundReview = config.LaterRoundReviewDelta
	return want
}

// closingContract is the frozen policy after closingWrite.
func (c *laterRoundHTTPCase) closingContract() config.PolicyContract {
	return config.PolicyContract{MaxBounces: 6, RefreshReview: config.RefreshReviewDelta, LaterRoundReview: config.LaterRoundReviewDelta, AdvisoryPolishMaxLines: 80,
		Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 3)}, StageTimeouts: c.contract.StageTimeouts}
}

// The route admits later_round_review of full or delta under a user
// credential, a nonblank reason, and a request ID, alone or with other review
// settings such as refresh_review. It accepts a change of later_round_review
// alone while an order is claimed, while a verdict is submitted, and on an
// approved or waiting task. It refuses any other value and any unknown field.
// Each case has its own store, and its row names the earlier write it needs,
// so any case runs alone.
func TestTaskPolicyLaterRoundReviewHTTP(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup laterRoundSetup
		// earlier is the write that the case makes before the request under
		// test, or empty.
		earlier           string
		task, body, token string
		status            int
		// cause is the whole error text of a refusal, or empty when the row
		// states the status alone.
		cause string
	}{
		{"write", laterClaimed, "", "later-task", laterWrite, "user-token", http.StatusOK, ""},
		{"replay", laterClaimed, laterWrite, "later-task", laterWrite, "user-token", http.StatusOK, ""},
		{"reused", laterClaimed, laterWrite, "later-task", `{"later_round_review":"full","reason":"review only new changes","request_id":"later-1"}`, "user-token", http.StatusConflict, "setup change conflict: request_id later-1 was already used for different inputs"},
		{"invalid_later_round_review", laterClaimed, "", "later-task", `{"later_round_review":"none","reason":"x","request_id":"later-2"}`, "user-token", http.StatusBadRequest, "later_round_review must be full or delta"},
		{"empty_later_round_review", laterClaimed, "", "later-task", `{"later_round_review":"","reason":"x","request_id":"later-3"}`, "user-token", http.StatusBadRequest, ""},
		{"later_round_review_type", laterClaimed, "", "later-task", `{"later_round_review":true,"reason":"x","request_id":"later-4"}`, "user-token", http.StatusBadRequest, ""},
		{"blank_reason", laterClaimed, "", "later-task", `{"later_round_review":"full","reason":" ","request_id":"later-5"}`, "user-token", http.StatusBadRequest, ""},
		{"missing_request_id", laterClaimed, "", "later-task", `{"later_round_review":"full","reason":"x"}`, "user-token", http.StatusBadRequest, ""},
		{"two_review_fields", laterClaimed, "", "later-task", `{"later_round_review":"delta","refresh_review":"full","reason":"x","request_id":"later-6"}`, "user-token", http.StatusOK, ""},
		{"unknown_field", laterClaimed, "", "later-task", `{"unknown_policy_field":true,"reason":"x","request_id":"later-7"}`, "user-token", http.StatusBadRequest, ""},
		{"two_objects", laterClaimed, "", "later-task", `{"later_round_review":"full","reason":"x","request_id":"later-8"} {}`, "user-token", http.StatusBadRequest, ""},
		{"plan_state_beside_a_review_field", laterClaimed, "", "later-task", `{"later_round_review":"full","plan_state":"needed","reason":"x","request_id":"later-9"}`, "user-token", http.StatusBadRequest, ""},
		{"mixed_claimed", laterClaimed, "", "later-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"x","request_id":"later-10"}`, "user-token", http.StatusConflict, "setup change conflict: task later-task has a claimed attempt"},
		{"no_token", laterClaimed, "", "later-task", `{"later_round_review":"full","reason":"x","request_id":"later-11"}`, "", http.StatusUnauthorized, ""},
		{"other_token", laterClaimed, "", "later-task", `{"later_round_review":"full","reason":"x","request_id":"later-12"}`, "other-token", http.StatusUnauthorized, ""},
		{"approved_write", laterApproved, "", "approved-task", `{"later_round_review":"delta","reason":"approved task","request_id":"later-13"}`, "user-token", http.StatusOK, ""},
		{"invalid_max_bounces", laterClaimed, "", "later-task", `{"max_bounces":0,"reason":"lifecycle rule","request_id":"rule-invalid-max_bounces"}`, "user-token", http.StatusBadRequest, "max_bounces must be at least 1"},
		{"invalid_refresh_review", laterClaimed, "", "later-task", `{"refresh_review":"none","reason":"lifecycle rule","request_id":"rule-invalid-refresh_review"}`, "user-token", http.StatusBadRequest, "refresh_review must be delta or full"},
		{"invalid_review_min_seats", laterClaimed, "", "later-task", `{"review_min_seats":0,"reason":"lifecycle rule","request_id":"rule-invalid-review_min_seats"}`, "user-token", http.StatusBadRequest, "review_min_seats must be an integer from 1 to 100"},
		{"invalid_advisory_polish_max_lines", laterClaimed, "", "later-task", `{"advisory_polish_max_lines":0,"reason":"lifecycle rule","request_id":"rule-invalid-advisory_polish_max_lines"}`, "user-token", http.StatusBadRequest, "advisory_polish_max_lines must be at least 1"},
		{"unfrozen_max_bounces", laterUnfrozen, "", "unfrozen-task", `{"max_bounces":6,"reason":"lifecycle rule","request_id":"rule-unfrozen-max_bounces"}`, "user-token", http.StatusConflict, "setup change conflict: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy"},
		{"unfrozen_refresh_review", laterUnfrozen, "", "unfrozen-task", `{"refresh_review":"delta","reason":"lifecycle rule","request_id":"rule-unfrozen-refresh_review"}`, "user-token", http.StatusConflict, "setup change conflict: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy"},
		{"unfrozen_review_min_seats", laterUnfrozen, "", "unfrozen-task", `{"review_min_seats":3,"reason":"lifecycle rule","request_id":"rule-unfrozen-review_min_seats"}`, "user-token", http.StatusConflict, "setup change conflict: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy"},
		{"verify_stage_approved", laterApproved, "", "approved-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-approved"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"distinct_approved", laterApproved, "", "approved-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-approved"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"mixed_approved", laterApproved, "", "approved-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-mixed-approved"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"waiting_write", laterWaiting, "", "waiting-task", `{"later_round_review":"delta","reason":"lifecycle rule","request_id":"rule-write-waiting"}`, "user-token", http.StatusOK, ""},
		{"verify_stage_waiting", laterWaiting, "", "waiting-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-waiting"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"distinct_waiting", laterWaiting, "", "waiting-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-waiting"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"mixed_waiting", laterWaiting, "", "waiting-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-mixed-waiting"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"verify_stage_claimed", laterClaimed, "", "later-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-claimed"}`, "user-token", http.StatusConflict, "setup change conflict: task later-task has a claimed attempt"},
		{"distinct_claimed", laterClaimed, "", "later-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-claimed"}`, "user-token", http.StatusConflict, "setup change conflict: task later-task has a claimed attempt"},
		{"verdict_write", laterVerdict, "", "verdict-task", `{"later_round_review":"delta","reason":"lifecycle rule","request_id":"rule-write-verdict"}`, "user-token", http.StatusOK, ""},
		{"verify_stage_verdict", laterVerdict, "", "verdict-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-verdict"}`, "user-token", http.StatusConflict, "setup change conflict: task verdict-task has an in-flight review verdict"},
		{"distinct_verdict", laterVerdict, "", "verdict-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-verdict"}`, "user-token", http.StatusConflict, "setup change conflict: task verdict-task has an in-flight review verdict"},
		{"mixed_verdict", laterVerdict, "", "verdict-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-mixed-verdict"}`, "user-token", http.StatusConflict, "setup change conflict: task verdict-task has an in-flight review verdict"},
		{"five_fields", laterClosing, "", "closing-task", closingWrite, "user-token", http.StatusOK, ""},
		{"terminal_closed", laterClosed, closingWrite, "closing-task", `{"max_bounces":6,"reason":"lifecycle rule","request_id":"rule-closed"}`, "user-token", http.StatusConflict, "setup change conflict: terminal task closing-task cannot change policy"},
		{"terminal_merged", laterMerged, "", "merged-task", `{"max_bounces":6,"reason":"lifecycle rule","request_id":"rule-merged"}`, "user-token", http.StatusConflict, "setup change conflict: terminal task merged-task cannot change policy"},
		{"reused_closed", laterClosed, closingWrite, "closing-task", `{"max_bounces":7,"reason":"lifecycle rule","request_id":"rule-closing"}`, "user-token", http.StatusConflict, "setup change conflict: request_id rule-closing was already used for different inputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newLaterRoundHTTPCase(t, tc.setup)
			want := c.deltaContract()
			if tc.setup == laterClosing || tc.setup == laterClosed {
				want = c.closingContract()
			}
			var first *httptest.ResponseRecorder
			setupEvents := 0
			if tc.earlier != "" {
				setupEvents = 1
				first = c.accept(t, tc.task, tc.earlier, "user-token", want)
			}
			if tc.setup == laterClosed {
				c.cancel(t, tc.task)
			}
			before := c.snapshot(t, tc.task)
			c.requireStart(t, before, setupEvents)

			switch {
			case tc.status != http.StatusOK:
				response := c.post(tc.task, tc.body, tc.token)
				if response.Code != tc.status || response.Body.Len() == 0 {
					t.Errorf("want %d with a body, got %d %q", tc.status, response.Code, response.Body)
				}
				if tc.cause != "" {
					var refusal struct {
						Error string `json:"error"`
					}
					err := json.Unmarshal(response.Body.Bytes(), &refusal)
					if err != nil || refusal.Error != tc.cause {
						t.Errorf("cause mismatch: want %q, got %q err=%v", tc.cause, refusal.Error, err)
					}
				}
				after := c.snapshot(t, tc.task)
				c.requireUnchanged(t, "the refusal", before, after)
				// An earlier write already showed that the route and the
				// snapshot see a change.
				if tc.earlier == "" {
					c.requireControlWrite(t)
				}
			case tc.earlier != "":
				c.repeat(t, "the repeat", first, tc.task, tc.body, tc.token)
			case tc.setup == laterClosing:
				// A closed task answers a repeat with its first result before
				// the terminal refusal.
				first = c.accept(t, tc.task, tc.body, tc.token, want)
				c.repeat(t, "the repeat before the cancel", first, tc.task, tc.body, tc.token)
				c.cancel(t, tc.task)
				c.repeat(t, "the repeat after the cancel", first, tc.task, tc.body, tc.token)
			default:
				c.accept(t, tc.task, tc.body, tc.token, want)
				if tc.setup == laterClaimed {
					c.requireClaim(t, "later-task-implement-1", "session")
				}
			}
		})
	}
}

func TestTaskPolicyOverridesHTTP(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	ctx = store.WithWorkspace(ctx, "demo")
	if err := st.CreateTask(ctx, core.Task{
		ID:            "override-task",
		Workspace:     "demo",
		Repo:          "conveyor",
		State:         core.TaskRunning,
		NextStage:     core.StageReview,
		SetupContract: config.PolicyContract{MaxBounces: 3, RefreshReview: config.RefreshReviewDelta, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}},
	}); err != nil {
		t.Fatal(err)
	}

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/override-task/policy", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer user-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := post(`{"max_bounces":0,"reason":"bad","request_id":"r0"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("max_bounces=0: %d %s", rec.Code, rec.Body)
	}
	if rec := post(`{"review_min_seats":0,"reason":"bad","request_id":"r0b"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("review_min_seats=0: %d %s", rec.Code, rec.Body)
	}
	if rec := post(fmt.Sprintf(`{"review_min_seats":%d,"reason":"bad","request_id":"r0d"}`, store.MaxPolicyReviewMinSeats+1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("review_min_seats=MaxPolicyReviewMinSeats+1: %d %s", rec.Code, rec.Body)
	}
	if rec := post(fmt.Sprintf(`{"review_min_seats":%d,"reason":"max cap","request_id":"r0e"}`, store.MaxPolicyReviewMinSeats)); rec.Code != http.StatusOK {
		t.Fatalf("review_min_seats=MaxPolicyReviewMinSeats: %d %s", rec.Code, rec.Body)
	}
	if rec := post(`{"refresh_review":"none","reason":"bad","request_id":"r0c"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("refresh_review=none: %d %s", rec.Code, rec.Body)
	}
	if rec := post(`{"advisory_polish_max_lines":0,"reason":"bad","request_id":"r0f"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("advisory_polish_max_lines=0: %d %s", rec.Code, rec.Body)
	}

	body := `{"max_bounces":6,"refresh_review":"full","review_min_seats":3,"advisory_polish_skip_review":true,"advisory_polish_max_lines":80,"reason":"needs deeper review","request_id":"r1"}`
	if rec := post(body); rec.Code != http.StatusOK {
		t.Fatalf("valid override: %d %s", rec.Code, rec.Body)
	}
	// Idempotent replay with same request_id
	if rec := post(body); rec.Code != http.StatusOK {
		t.Fatalf("replay override: %d %s", rec.Code, rec.Body)
	}
	// Conflicting replay with same request_id
	if rec := post(`{"max_bounces":7,"reason":"different","request_id":"r1"}`); rec.Code != http.StatusConflict {
		t.Fatalf("conflict override: %d %s", rec.Code, rec.Body)
	}

	stored, err := st.GetTask(ctx, "override-task")
	if err != nil {
		t.Fatal(err)
	}
	if stored.SetupContract.MaxBounces != 6 || stored.SetupContract.RefreshReview != config.RefreshReviewFull || len(stored.SetupContract.Review.Seats) != 3 || !stored.SetupContract.AdvisoryPolishSkipReview || stored.SetupContract.AdvisoryPolishMaxLines != 80 {
		t.Fatalf("stored.SetupContract=%+v", stored.SetupContract)
	}
}
