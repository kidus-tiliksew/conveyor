package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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

// feature-delta-review-rounds DR-6; req-review-gates-evidence AC-12.8: the
// route admits later_round_review of full or delta under a user credential,
// a nonblank reason, and a request ID. It accepts the change while an order
// is claimed and on an approved task, refuses any other value and any
// refresh_review field, and keeps strict decoding. The named rows state the
// answer of every refusal that a review-only change skips or keeps
// (component-task-lifecycle rule 9).
func TestTaskPolicyLaterRoundReviewHTTP(t *testing.T) {
	_, st, handler := policyHTTPFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	contract := config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}, StageTimeouts: config.PolicyStageTimeouts{Implement: "1h"}, RefreshReview: config.RefreshReviewFull}
	if err := st.CreateTask(ctx, core.Task{ID: "later-task", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageImplement, SetupContract: contract, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(ctx, core.Task{ID: "approved-task", Workspace: "demo", Repo: "conveyor", State: core.TaskApproved, SetupContract: contract, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, task := range []core.Task{
		{ID: "waiting-task", State: core.TaskAwaiting, SetupContract: contract},
		{ID: "verdict-task", State: core.TaskRunning, NextStage: core.StageReview, SetupContract: contract},
		{ID: "unfrozen-task", State: core.TaskRunning, NextStage: core.StageImplement},
		{ID: "closing-task", State: core.TaskRunning, NextStage: core.StageImplement, SetupContract: contract},
		{ID: "merged-task", State: core.TaskMerged, SetupContract: contract},
	} {
		task.Workspace, task.Repo, task.Branch, task.CreatedAt = "demo", "conveyor", "conveyor/"+task.ID, time.Now().UTC()
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	if err := st.CreateJob(ctx, core.Job{ID: "later-task-implement-1", TaskID: "later-task", Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: "later-task-implement-1", TaskID: "later-task", JobID: "later-task-implement-1", Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}
	if _, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
		return struct{}{}, st.CreateWorkOrderCommand(ctx, lease, order)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).ClaimWorkOrder(ctx, order.TaskID, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: "session", ClientToken: "session-token", Agent: "test", Model: "m", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	// verdict-task has one seat with a submitted verdict and one queued seat.
	var jobs []core.Job
	var seats []core.WorkOrder
	for seat := 1; seat <= 2; seat++ {
		id := fmt.Sprintf("verdict-task-review-1-seat-%d", seat)
		jobs = append(jobs, core.Job{ID: id, TaskID: "verdict-task", Stage: core.StageReview, State: core.JobPending})
		seats = append(seats, core.WorkOrder{ID: id, JobID: id, TaskID: "verdict-task", Stage: core.StageReview, ReviewRound: 1, ReviewSeat: seat, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)})
	}
	if err := storetest.CreateReviewRound(ctx, st, "verdict-task", jobs, seats); err != nil {
		t.Fatal(err)
	}
	verdict, err := storetest.ClaimWorkOrder(ctx, st, seats[0].ID, core.WorkOrderClaim{ClaimantID: "reviewer", SessionID: "review-session", ClientToken: "review-token", Agent: "test", Model: "m", Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	verdict.State = core.WorkOrderSubmitted
	if err := storetest.UpdateWorkOrder(ctx, st, verdict, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
	post := func(task, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task+"/policy", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	type policyRow struct {
		name, task, body, token string
		status                  int
		cause                   string
	}
	type policySnapshot struct {
		Task   core.Task
		Orders []core.WorkOrder
		Setup  []core.Event
	}
	snapshot := func(t *testing.T, id string) policySnapshot {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		orders, err := st.ListTaskWorkOrders(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		events, err := st.ListEvents(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		current := policySnapshot{Task: task, Orders: orders}
		for _, event := range events {
			if event.Kind == "task.setup.changed" {
				current.Setup = append(current.Setup, event)
			}
		}
		return current
	}
	// A row with a cause is a refusal: its whole error text is the cause, and
	// it leaves the task, its orders, and its setup events as they were.
	check := func(tc policyRow) {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot(t, tc.task)
			response := post(tc.task, tc.body, tc.token)
			if response.Code != tc.status {
				t.Errorf("%s: want %d, got %d %s", tc.name, tc.status, response.Code, response.Body)
			}
			if tc.cause == "" {
				return
			}
			var refusal struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &refusal); err != nil || refusal.Error != tc.cause {
				t.Errorf("%s: missing refusal cause: want %q, got %q err=%v", tc.name, tc.cause, refusal.Error, err)
			}
			if after := snapshot(t, tc.task); !reflect.DeepEqual(after, before) {
				t.Errorf("%s: the refusal wrote: want %+v, got %+v", tc.name, before, after)
			}
		})
	}
	for _, tc := range []policyRow{
		{"write", "later-task", `{"later_round_review":"delta","reason":"review only new changes","request_id":"later-1"}`, "user-token", http.StatusOK, ""},
		{"replay", "later-task", `{"later_round_review":"delta","reason":"review only new changes","request_id":"later-1"}`, "user-token", http.StatusOK, ""},
		{"reused", "later-task", `{"later_round_review":"full","reason":"review only new changes","request_id":"later-1"}`, "user-token", http.StatusConflict, "setup change conflict: request_id later-1 was already used for different inputs"},
		{"invalid/later_round_review", "later-task", `{"later_round_review":"none","reason":"x","request_id":"later-2"}`, "user-token", http.StatusBadRequest, "later_round_review must be full or delta"},
		{"empty later_round_review", "later-task", `{"later_round_review":"","reason":"x","request_id":"later-3"}`, "user-token", http.StatusBadRequest, ""},
		{"later_round_review type", "later-task", `{"later_round_review":true,"reason":"x","request_id":"later-4"}`, "user-token", http.StatusBadRequest, ""},
		{"blank reason", "later-task", `{"later_round_review":"full","reason":" ","request_id":"later-5"}`, "user-token", http.StatusBadRequest, ""},
		{"missing request_id", "later-task", `{"later_round_review":"full","reason":"x"}`, "user-token", http.StatusBadRequest, ""},
		{"two review fields", "later-task", `{"later_round_review":"delta","refresh_review":"full","reason":"x","request_id":"later-6"}`, "user-token", http.StatusOK, ""},
		{"unknown field", "later-task", `{"unknown_policy_field":true,"reason":"x","request_id":"later-7"}`, "user-token", http.StatusBadRequest, ""},
		{"two objects", "later-task", `{"later_round_review":"full","reason":"x","request_id":"later-8"} {}`, "user-token", http.StatusBadRequest, ""},
		{"plan_state beside a review field", "later-task", `{"later_round_review":"full","plan_state":"needed","reason":"x","request_id":"later-9"}`, "user-token", http.StatusBadRequest, ""},
		{"mixed/claimed", "later-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"x","request_id":"later-10"}`, "user-token", http.StatusConflict, "setup change conflict: task later-task has a claimed attempt"},
		{"no token", "later-task", `{"later_round_review":"full","reason":"x","request_id":"later-11"}`, "", http.StatusUnauthorized, ""},
		{"other token", "later-task", `{"later_round_review":"full","reason":"x","request_id":"later-12"}`, "other-token", http.StatusUnauthorized, ""},
		{"approved write", "approved-task", `{"later_round_review":"delta","reason":"approved task","request_id":"later-13"}`, "user-token", http.StatusOK, ""},
		{"invalid/max_bounces", "later-task", `{"max_bounces":0,"reason":"lifecycle rule","request_id":"rule-invalid-max_bounces"}`, "user-token", http.StatusBadRequest, "max_bounces must be at least 1"},
		{"invalid/refresh_review", "later-task", `{"refresh_review":"none","reason":"lifecycle rule","request_id":"rule-invalid-refresh_review"}`, "user-token", http.StatusBadRequest, "refresh_review must be delta or full"},
		{"invalid/review_min_seats", "later-task", `{"review_min_seats":0,"reason":"lifecycle rule","request_id":"rule-invalid-review_min_seats"}`, "user-token", http.StatusBadRequest, "review_min_seats must be an integer from 1 to 100"},
		{"invalid/advisory_polish_max_lines", "later-task", `{"advisory_polish_max_lines":0,"reason":"lifecycle rule","request_id":"rule-invalid-advisory_polish_max_lines"}`, "user-token", http.StatusBadRequest, "advisory_polish_max_lines must be at least 1"},
		{"unfrozen/max_bounces", "unfrozen-task", `{"max_bounces":6,"reason":"lifecycle rule","request_id":"rule-unfrozen-max_bounces"}`, "user-token", http.StatusConflict, "setup change conflict: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy"},
		{"unfrozen/refresh_review", "unfrozen-task", `{"refresh_review":"delta","reason":"lifecycle rule","request_id":"rule-unfrozen-refresh_review"}`, "user-token", http.StatusConflict, "setup change conflict: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy"},
		{"unfrozen/review_min_seats", "unfrozen-task", `{"review_min_seats":3,"reason":"lifecycle rule","request_id":"rule-unfrozen-review_min_seats"}`, "user-token", http.StatusConflict, "setup change conflict: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy"},
		{"verify_stage/approved", "approved-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-approved"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"distinct/approved", "approved-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-approved"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"mixed/approved", "approved-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-mixed-approved"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"waiting write", "waiting-task", `{"later_round_review":"delta","reason":"lifecycle rule","request_id":"rule-write-waiting"}`, "user-token", http.StatusOK, ""},
		{"verify_stage/waiting", "waiting-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-waiting"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"distinct/waiting", "waiting-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-waiting"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"mixed/waiting", "waiting-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-mixed-waiting"}`, "user-token", http.StatusConflict, "setup change conflict: policy changes require a queued or submitted handoff"},
		{"verify_stage/claimed", "later-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-claimed"}`, "user-token", http.StatusConflict, "setup change conflict: task later-task has a claimed attempt"},
		{"distinct/claimed", "later-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-claimed"}`, "user-token", http.StatusConflict, "setup change conflict: task later-task has a claimed attempt"},
		{"verdict write", "verdict-task", `{"later_round_review":"delta","reason":"lifecycle rule","request_id":"rule-write-verdict"}`, "user-token", http.StatusOK, ""},
		{"verify_stage/verdict", "verdict-task", `{"verify_stage":true,"reason":"lifecycle rule","request_id":"rule-verify-verdict"}`, "user-token", http.StatusConflict, "setup change conflict: task verdict-task has an in-flight review verdict"},
		{"distinct/verdict", "verdict-task", `{"review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-distinct-verdict"}`, "user-token", http.StatusConflict, "setup change conflict: task verdict-task has an in-flight review verdict"},
		{"mixed/verdict", "verdict-task", `{"later_round_review":"full","review_distinct_models":true,"reason":"lifecycle rule","request_id":"rule-mixed-verdict"}`, "user-token", http.StatusConflict, "setup change conflict: task verdict-task has an in-flight review verdict"},
		{"five fields", "closing-task", `{"later_round_review":"delta","max_bounces":6,"refresh_review":"delta","review_min_seats":3,"advisory_polish_max_lines":80,"reason":"lifecycle rule","request_id":"rule-closing"}`, "user-token", http.StatusOK, ""},
	} {
		check(tc)
	}
	for _, id := range []string{"later-task", "approved-task", "waiting-task", "verdict-task"} {
		stored, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if stored.SetupContract.LaterRoundReview != config.LaterRoundReviewDelta || stored.SetupContract.RefreshReview != config.RefreshReviewFull || stored.SetupContract.Review.DistinctModels {
			t.Fatalf("%s frozen policy after the change: %+v", id, stored.SetupContract)
		}
	}
	claimed, err := st.GetWorkOrder(ctx, order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.State != core.WorkOrderClaimed || claimed.SessionID != "session" {
		t.Fatalf("claimed order after the change: state=%s session=%s", claimed.State, claimed.SessionID)
	}

	// The closed task answers a replay with its first result before the
	// terminal refusal, and refuses every other request.
	accepted := snapshot(t, "closing-task")
	if want := (config.PolicyContract{MaxBounces: 6, RefreshReview: config.RefreshReviewDelta, LaterRoundReview: config.LaterRoundReviewDelta, AdvisoryPolishMaxLines: 80,
		Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 3)}, StageTimeouts: contract.StageTimeouts}); !reflect.DeepEqual(accepted.Task.SetupContract, want) || len(accepted.Setup) != 1 {
		t.Fatalf("closing-task frozen policy: want %+v from one change, got %+v from %d", want, accepted.Task.SetupContract, len(accepted.Setup))
	}
	const closing = `{"later_round_review":"delta","max_bounces":6,"refresh_review":"delta","review_min_seats":3,"advisory_polish_max_lines":80,"reason":"lifecycle rule","request_id":"rule-closing"}`
	first := post("closing-task", closing, "user-token")
	if _, err := taskops.New(st).Cancel(ctx, core.Intervention{TaskID: "closing-task", Action: core.InterventionCancel, ReasonCode: "obsolete"}); err != nil {
		t.Fatal(err)
	}
	closed := snapshot(t, "closing-task")
	if replay := post("closing-task", closing, "user-token"); closed.Task.State != core.TaskClosed || replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
		t.Fatalf("closed replay: want 200 %s on a closed task, got %d %s on a %s task", first.Body, replay.Code, replay.Body, closed.Task.State)
	}
	if after := snapshot(t, "closing-task"); !reflect.DeepEqual(after, closed) {
		t.Fatalf("the closed replay wrote: want %+v, got %+v", closed, after)
	}
	for _, tc := range []policyRow{
		{"terminal/closed", "closing-task", `{"max_bounces":6,"reason":"lifecycle rule","request_id":"rule-closed"}`, "user-token", http.StatusConflict, "setup change conflict: terminal task closing-task cannot change policy"},
		{"terminal/merged", "merged-task", `{"max_bounces":6,"reason":"lifecycle rule","request_id":"rule-merged"}`, "user-token", http.StatusConflict, "setup change conflict: terminal task merged-task cannot change policy"},
		{"reused/closed", "closing-task", `{"max_bounces":7,"reason":"lifecycle rule","request_id":"rule-closing"}`, "user-token", http.StatusConflict, "setup change conflict: request_id rule-closing was already used for different inputs"},
	} {
		check(tc)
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
