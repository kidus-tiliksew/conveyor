package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestAdjudicateFindingsEndpoint(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "usr-op", Role: core.ActorUser}), "demo")
	task := core.Task{
		ID: "task-adjudicate-http", Workspace: "demo", Repo: "conveyor",
		Title: "Adjudicate findings", Branch: "conveyor/task-adjudicate-http", BaseBranch: "main",
		State: core.TaskAwaiting, GateKind: core.GateKindFindingDispute, NextStage: core.StageImplement,
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "job-rev-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
		ID: "order-rev-1", TaskID: task.ID, JobID: "job-rev-1", Stage: core.StageReview,
		State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1,
	}); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(st)
	if err := plane.AcceptReviewDecision(ctx, core.ReviewDecision{
		TaskID: task.ID, JobID: "job-rev-1", ReviewWorkOrderID: "order-rev-1",
		ReviewRound: 1, ReviewSeat: 1,
		Verdict: "changes_requested", ReasonCode: "bug",
		Findings: []core.ReviewFinding{
			{Severity: core.FindingSeverityP1, Problem: "disputed p1", RequestedFix: "fix"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := plane.RecordFindingDispositions(ctx, task.ID, []core.FindingDisposition{
		{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "invariant holds"},
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	handler := authenticatedMemoryHandler(server)

	getReq := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/findings?workspace_id=demo", nil)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET findings status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var getResp struct {
		Findings []core.FindingLedgerEntry `json:"findings"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if len(getResp.Findings) != 1 || getResp.Findings[0].Status != core.FindingLedgerDisputed {
		t.Fatalf("unexpected GET findings: %+v", getResp.Findings)
	}

	body := []byte(`{"adjudications":[{"finding_id":"F-1-1-1","resolution":"overruled","rationale":"confirmed safe"}],"approve_if_cleared":true}`)
	postReq := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/adjudicate-findings?workspace_id=demo", bytes.NewReader(body))
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST adjudicate-findings status=%d body=%s", postRec.Code, postRec.Body.String())
	}
	var postResp struct {
		Task     core.Task                 `json:"task"`
		Findings []core.FindingLedgerEntry `json:"findings"`
	}
	if err := json.Unmarshal(postRec.Body.Bytes(), &postResp); err != nil {
		t.Fatal(err)
	}
	if postResp.Task.State != core.TaskApproved {
		t.Fatalf("expected task state approved after approve_if_cleared, got %s", postResp.Task.State)
	}
	if len(postResp.Findings) != 1 || postResp.Findings[0].Status != core.FindingLedgerOperatorDecided || postResp.Findings[0].OperatorResolution != string(core.AdjudicationOverruled) {
		t.Fatalf("unexpected adjudicated findings: %+v", postResp.Findings)
	}
}

func TestAdjudicateFindingsApproveUsesInterventionPathAndBindsApprovedHead(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "usr-op", Role: core.ActorUser}), "demo")
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}
	task := core.Task{
		ID: "task-adj-bind", Workspace: "demo", Repo: "conveyor",
		Title: "Bind head on adjudication approve", Branch: "conveyor/task-adj-bind", BaseBranch: "main",
		State: core.TaskAwaiting, GateKind: core.GateKindFindingDispute, NextStage: core.StageImplement,
		ReviewedHeadSHA: "reviewed-head-sha-1",
		CreatedAt:       time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "job-rev-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
		ID: "order-rev-1", TaskID: task.ID, JobID: "job-rev-1", Stage: core.StageReview,
		State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1,
	}); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(st)
	if err := plane.AcceptReviewDecision(ctx, core.ReviewDecision{
		TaskID: task.ID, JobID: "job-rev-1", ReviewWorkOrderID: "order-rev-1",
		ReviewRound: 1, ReviewSeat: 1,
		Verdict: "changes_requested", ReasonCode: "bug",
		Findings: []core.ReviewFinding{
			{Severity: core.FindingSeverityP1, Problem: "disputed p1", RequestedFix: "fix"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := plane.RecordFindingDispositions(ctx, task.ID, []core.FindingDisposition{
		{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "safe"},
	}); err != nil {
		t.Fatal(err)
	}

	d := dispatch.New(st, cfg, nil)
	d.DisableMemoryQueueForTest()
	server := NewServer(st)
	server.Workspace = "demo"
	server.OnIntervention = d.HandleIntervention
	handler := authenticatedMemoryHandler(server)

	body := []byte(`{"adjudications":[{"finding_id":"F-1-1-1","resolution":"overruled","rationale":"safe"}],"approve_if_cleared":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/adjudicate-findings?workspace_id=demo", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST adjudicate-findings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Task core.Task `json:"task"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Task.State != core.TaskApproved {
		t.Fatalf("expected approved state, got %s", resp.Task.State)
	}
	if resp.Task.ApprovedHeadSHA != "reviewed-head-sha-1" {
		t.Fatalf("expected ApprovedHeadSHA=reviewed-head-sha-1, got %q", resp.Task.ApprovedHeadSHA)
	}
}

type failingFindingLedgerStore struct {
	store.Store
	listErr       error
	adjudicateErr error
	applyErr      error
}

func (f *failingFindingLedgerStore) ListTaskFindings(ctx context.Context, taskID string) ([]core.FindingLedgerEntry, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.Store.ListTaskFindings(ctx, taskID)
}

func (f *failingFindingLedgerStore) AdjudicateFindingsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, adjudications []core.FindingAdjudication, approveIfCleared bool) (core.Task, error) {
	if f.adjudicateErr != nil {
		return core.Task{}, f.adjudicateErr
	}
	return f.Store.AdjudicateFindingsCommand(ctx, lease, taskID, adjudications, approveIfCleared)
}

func (f *failingFindingLedgerStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, taskID string, cmd taskops.Command) (core.Task, error) {
	if f.applyErr != nil {
		return core.Task{}, f.applyErr
	}
	return f.Store.ApplyTaskCommand(ctx, lease, taskID, cmd)
}

func TestAdjudicateFindingsBackendFailuresReturnGeneric500(t *testing.T) {
	setup := func(t *testing.T) (store.Store, core.Task) {
		t.Helper()
		st := store.NewMemory()
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "usr-op", Role: core.ActorUser}), "demo")
		task := core.Task{
			ID: "task-adj-err", Workspace: "demo", Repo: "conveyor",
			Title: "Adjudicate error handling", Branch: "conveyor/task-adj-err", BaseBranch: "main",
			State: core.TaskAwaiting, GateKind: core.GateKindFindingDispute, NextStage: core.StageImplement,
			ReviewedHeadSHA: "reviewed-head-1", CreatedAt: time.Now().UTC(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, core.Job{ID: "job-rev-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
			ID: "order-rev-1", TaskID: task.ID, JobID: "job-rev-1", Stage: core.StageReview,
			State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1,
		}); err != nil {
			t.Fatal(err)
		}
		plane := taskops.New(st)
		if err := plane.AcceptReviewDecision(ctx, core.ReviewDecision{
			TaskID: task.ID, JobID: "job-rev-1", ReviewWorkOrderID: "order-rev-1",
			ReviewRound: 1, ReviewSeat: 1, Verdict: "changes_requested", ReasonCode: "bug",
			Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "disputed p1", RequestedFix: "fix"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := plane.RecordFindingDispositions(ctx, task.ID, []core.FindingDisposition{
			{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "safe"},
		}); err != nil {
			t.Fatal(err)
		}
		return st, task
	}

	t.Run("listTaskFindings backend failure", func(t *testing.T) {
		base, task := setup(t)
		wrapped := &failingFindingLedgerStore{Store: base, listErr: errors.New("secret db connection failed")}
		server := NewServer(wrapped)
		server.Workspace = "demo"
		handler := authenticatedMemoryHandler(server)

		req := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/findings?workspace_id=demo", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d want 500 body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "secret db connection failed") {
			t.Fatalf("raw backend error leaked in response: %q", rec.Body.String())
		}
	})

	t.Run("adjudicateTaskFindings command backend failure", func(t *testing.T) {
		base, task := setup(t)
		wrapped := &failingFindingLedgerStore{Store: base, adjudicateErr: fmt.Errorf("db write failed: %w", store.ErrBackendOperation)}
		server := NewServer(wrapped)
		server.Workspace = "demo"
		handler := authenticatedMemoryHandler(server)

		body := []byte(`{"adjudications":[{"finding_id":"F-1-1-1","resolution":"overruled","rationale":"safe"}],"approve_if_cleared":true}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/adjudicate-findings?workspace_id=demo", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d want 500 body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "db write failed") {
			t.Fatalf("raw backend error leaked in response: %q", rec.Body.String())
		}
	})

	t.Run("adjudicateTaskFindings approval Perform backend failure", func(t *testing.T) {
		base, task := setup(t)
		wrapped := &failingFindingLedgerStore{Store: base, applyErr: fmt.Errorf("perform failed: %w", store.ErrBackendOperation)}
		server := NewServer(wrapped)
		server.Workspace = "demo"
		handler := authenticatedMemoryHandler(server)

		body := []byte(`{"adjudications":[{"finding_id":"F-1-1-1","resolution":"overruled","rationale":"safe"}],"approve_if_cleared":true}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/adjudicate-findings?workspace_id=demo", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d want 500 body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "perform failed") {
			t.Fatalf("raw backend error leaked in response: %q", rec.Body.String())
		}
	})
}

func TestAdjudicateFindingsRetryClearedApproval(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "usr-op", Role: core.ActorUser}), "demo")
	task := core.Task{
		ID: "task-retry-approve", Workspace: "demo", Repo: "conveyor",
		Title: "Retry cleared approval", Branch: "conveyor/task-retry-approve", BaseBranch: "main",
		State: core.TaskAwaiting, GateKind: core.GateKindFindingDispute, NextStage: core.StageImplement,
		ReviewedHeadSHA: "reviewed-head-1", CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "job-rev-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
		ID: "order-rev-1", TaskID: task.ID, JobID: "job-rev-1", Stage: core.StageReview,
		State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1,
	}); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(st)
	if err := plane.AcceptReviewDecision(ctx, core.ReviewDecision{
		TaskID: task.ID, JobID: "job-rev-1", ReviewWorkOrderID: "order-rev-1",
		ReviewRound: 1, ReviewSeat: 1, Verdict: "changes_requested", ReasonCode: "bug",
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "disputed p1", RequestedFix: "fix"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := plane.RecordFindingDispositions(ctx, task.ID, []core.FindingDisposition{
		{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "safe"},
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	handler := authenticatedMemoryHandler(server)

	// Empty adjudications before any operator_decided finding exists must still refuse (409).
	retryBody := []byte(`{"adjudications":[],"approve_if_cleared":true}`)
	reqBefore := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/adjudicate-findings?workspace_id=demo", bytes.NewReader(retryBody))
	reqBefore.Header.Set("Content-Type", "application/json")
	recBefore := httptest.NewRecorder()
	handler.ServeHTTP(recBefore, reqBefore)
	if recBefore.Code != http.StatusConflict {
		t.Fatalf("expected 409 when retrying with no operator_decided findings yet, got %d body=%s", recBefore.Code, recBefore.Body.String())
	}

	// Record the operator decision (leaving task in awaiting_human, e.g., if approval step failed).
	if _, err := plane.AdjudicateFindings(ctx, task.ID, []core.FindingAdjudication{{
		FindingID:  "F-1-1-1",
		Resolution: core.AdjudicationOverruled,
		Rationale:  "safe",
	}}, true); err != nil {
		t.Fatal(err)
	}

	// Now retrying with empty adjudications and approve_if_cleared=true approves the task.
	reqAfter := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/adjudicate-findings?workspace_id=demo", bytes.NewReader(retryBody))
	reqAfter.Header.Set("Content-Type", "application/json")
	recAfter := httptest.NewRecorder()
	handler.ServeHTTP(recAfter, reqAfter)
	if recAfter.Code != http.StatusOK {
		t.Fatalf("expected 200 on retry-cleared approval, got %d body=%s", recAfter.Code, recAfter.Body.String())
	}
	var resp struct {
		Task core.Task `json:"task"`
	}
	if err := json.Unmarshal(recAfter.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Task.State != core.TaskApproved {
		t.Fatalf("expected task state approved, got %s", resp.Task.State)
	}
}
