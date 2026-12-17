package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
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
