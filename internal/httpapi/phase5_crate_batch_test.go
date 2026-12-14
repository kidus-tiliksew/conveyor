package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestTaskIntakeExplicitTitleSkipsLLM(t *testing.T) {
	st := store.NewMemory()
	llmCalls := 0
	s := &Server{
		Store: st,
		GenerateTaskTitle: func(context.Context, core.Task) (string, error) {
			llmCalls++
			return "LLM generated", nil
		},
	}
	ctx := store.WithActor(context.Background(), store.Actor{ID: "op-1", Role: core.ActorHuman})
	explicit := "Fast batch task title"
	req := createTaskReq{
		Body: "Do the work.",
		Repo: "api",
		plan: intakePlanInput{Title: &explicit},
	}
	res, err := s.createTaskRecord(ctx, req, "", "api")
	if err != nil {
		t.Fatalf("createTaskRecord: %v", err)
	}
	if llmCalls != 0 {
		t.Fatalf("expected 0 LLM calls, got %d", llmCalls)
	}
	if res.Task.Title != "Fast batch task title" {
		t.Fatalf("title = %q, want %q", res.Task.Title, "Fast batch task title")
	}
}

func TestTaskIntakePlanReviewSeats(t *testing.T) {
	st := store.NewMemory()
	s := &Server{
		Store: st,
		GenerateTaskTitle: func(context.Context, core.Task) (string, error) {
			return "Planned task", nil
		},
	}
	ctx := store.WithActor(context.Background(), store.Actor{ID: "op-1", Role: core.ActorHuman})
	ctx = store.WithCredential(ctx, core.AuthenticatedCredential{
		ID:          "cred-1",
		Kind:        core.CredentialUser,
		OwnerUserID: "op-1",
		Scope:       core.CredentialScopeOperator,
	})

	payload := []byte(`{
		"body": "Implement feature.",
		"repo": "api",
		"plan": "## Approach\nA.\n\n## Files touched\n- a.go\n\n## Ordering\n1. A.\n\n## Risks\n- None.\n\n## Done criteria\n- A holds.",
		"plan_approved": true,
		"plan_review_seats": 2
	}`)
	var req createTaskReq
	if err := json.Unmarshal(payload, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	res, err := s.createTaskRecord(ctx, req, "", "api")
	if err != nil {
		t.Fatalf("createTaskRecord: %v", err)
	}
	spec, found, err := st.GetApprovedSpecVersion(ctx, res.Task.ID)
	if err != nil || !found {
		t.Fatalf("GetApprovedSpecVersion: found=%v err=%v", found, err)
	}
	if spec.ReviewSeats == nil || *spec.ReviewSeats != 2 {
		t.Fatalf("spec.ReviewSeats = %v, want 2", spec.ReviewSeats)
	}

	// plan_review_seats without plan is refused.
	var badReq createTaskReq
	if err := json.Unmarshal([]byte(`{"body":"x","repo":"api","plan_review_seats":2}`), &badReq); err != nil {
		t.Fatalf("unmarshal bad: %v", err)
	}
	if _, err := s.createTaskRecord(ctx, badReq, "", "api"); err == nil {
		t.Fatal("expected error for plan_review_seats without plan")
	}
}

func TestApproveCratePlans(t *testing.T) {
	st := store.NewMemory()
	crates := st.(store.CrateStore)
	ctx := store.WithActor(context.Background(), store.Actor{ID: "op-1", Role: core.ActorHuman})
	crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Batch Crate"})
	if err != nil {
		t.Fatalf("CreateCrate: %v", err)
	}
	s := &Server{
		Store: st,
		GenerateTaskTitle: func(context.Context, core.Task) (string, error) {
			return "Task", nil
		},
	}
	validPlan := "## Approach\nA.\n\n## Files touched\n- a.go\n\n## Ordering\n1. A.\n\n## Risks\n- None.\n\n## Done criteria\n- A holds."
	plan1 := validPlan
	t1, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Task 1", Repo: "api", CrateID: crate.ID,
		plan: intakePlanInput{Plan: &plan1},
	}, "", "api")
	if err != nil {
		t.Fatalf("create t1: %v", err)
	}
	t2, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Task 2", Repo: "api", CrateID: crate.ID,
		plan: intakePlanInput{Plan: &plan1},
	}, "", "api")
	if err != nil {
		t.Fatalf("create t2: %v", err)
	}
	notReq := string(core.PlanNotRequired)
	if _, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Task 3", Repo: "api", CrateID: crate.ID,
		plan: intakePlanInput{PlanState: &notReq},
	}, "", "api"); err != nil {
		t.Fatalf("create t3: %v", err)
	}

	router := chi.NewRouter()
	router.Post("/v1/crates/{id}/approve-plans", s.approveCratePlans)
	req := httptest.NewRequest(http.MethodPost, "/v1/crates/"+crate.ID+"/approve-plans", bytes.NewBufferString(`{"reason":"lgtm"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp approveCratePlansResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.CrateID != crate.ID || len(resp.ApprovedTaskIDs) != 2 || resp.SkippedCount != 1 {
		t.Fatalf("response = %+v", resp)
	}
	for _, id := range []string{t1.Task.ID, t2.Task.ID} {
		spec, found, err := st.GetApprovedSpecVersion(ctx, id)
		if err != nil || !found || !spec.Approved {
			t.Fatalf("task %s spec not approved: found=%v err=%v", id, found, err)
		}
	}
}

func TestTaskIntakeDeclarativeBranchAndConsolidation(t *testing.T) {
	st := store.NewMemory()
	crates := st.(store.CrateStore)
	ctx := store.WithActor(context.Background(), store.Actor{ID: "op-1", Role: core.ActorHuman})
	crateBranch := "crate/demo"
	crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Mode C", Branch: &crateBranch})
	if err != nil {
		t.Fatalf("CreateCrate: %v", err)
	}
	s := &Server{
		Store: st,
		GenerateTaskTitle: func(context.Context, core.Task) (string, error) {
			return "Task", nil
		},
	}

	// Leaf task merges into crate/demo.
	leaf, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Leaf work", Repo: "api", CrateID: crate.ID,
	}, "", "api")
	if err != nil {
		t.Fatalf("create leaf: %v", err)
	}
	if leaf.Task.BaseBranch != "crate/demo" {
		t.Fatalf("leaf base_branch = %q, want crate/demo", leaf.Task.BaseBranch)
	}

	// Consolidation task defaults branch to crate.Branch and targets develop (not crate/demo).
	consolidateFlag := true
	consolidation, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Consolidate crate/demo into develop", Repo: "api", BaseBranch: "develop", CrateID: crate.ID,
		plan: intakePlanInput{Consolidation: &consolidateFlag},
	}, "", "api")
	if err != nil {
		t.Fatalf("create consolidation: %v", err)
	}
	if consolidation.Task.Branch != "crate/demo" || consolidation.Task.BaseBranch != "develop" {
		t.Fatalf("consolidation branch=%q base=%q, want crate/demo -> develop", consolidation.Task.Branch, consolidation.Task.BaseBranch)
	}
	rec, err := crates.GetCrate(ctx, crate.ID)
	if err != nil {
		t.Fatalf("GetCrate: %v", err)
	}
	if rec.ConsolidationTaskID == nil || *rec.ConsolidationTaskID != consolidation.Task.ID {
		t.Fatalf("ConsolidationTaskID = %v, want %s", rec.ConsolidationTaskID, consolidation.Task.ID)
	}

	// Reject branch == base_branch.
	sameBranch := "develop"
	if _, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Bad branch", Repo: "api", BaseBranch: "develop",
		plan: intakePlanInput{Branch: &sameBranch},
	}, "", "api"); err == nil {
		t.Fatal("expected error when branch == base_branch")
	}

	// Reject branch already held by an open task.
	dupBranch := "crate/demo"
	if _, err := s.createTaskRecord(ctx, createTaskReq{
		Body: "Dup branch", Repo: "api", BaseBranch: "develop",
		plan: intakePlanInput{Branch: &dupBranch},
	}, "", "api"); err == nil {
		t.Fatal("expected conflict when branch is already held by open task")
	}

	// Shipped semantics via ApplyCrateMembers: leaf merged alone does NOT make crate.Shipped true
	// while consolidation task is open; it becomes true ONLY when consolidation task is merged.
	cCopy := rec.Crate
	store.ApplyCrateMembers(&cCopy, []store.CrateMember{
		{CrateID: crate.ID, TaskID: leaf.Task.ID, State: core.TaskMerged},
		{CrateID: crate.ID, TaskID: consolidation.Task.ID, State: core.TaskQueued},
	})
	if cCopy.Shipped {
		t.Fatal("expected crate.Shipped=false before consolidation task merges")
	}
	store.ApplyCrateMembers(&cCopy, []store.CrateMember{
		{CrateID: crate.ID, TaskID: leaf.Task.ID, State: core.TaskMerged},
		{CrateID: crate.ID, TaskID: consolidation.Task.ID, State: core.TaskMerged},
	})
	if !cCopy.Shipped {
		t.Fatal("expected crate.Shipped=true once consolidation task is merged")
	}

	// CloseCrateForConsolidationTask closes the open crate and is idempotent.
	closedID, closed, err := crates.CloseCrateForConsolidationTask(ctx, consolidation.Task.ID)
	if err != nil || !closed || closedID != crate.ID {
		t.Fatalf("CloseCrateForConsolidationTask = (%q, %v, %v), want (%q, true, nil)", closedID, closed, err, crate.ID)
	}
	rec, err = crates.GetCrate(ctx, crate.ID)
	if err != nil || rec.State != store.CrateClosed {
		t.Fatalf("crate state after close = %q (err=%v), want closed", rec.State, err)
	}
	if closedID2, closed2, err := crates.CloseCrateForConsolidationTask(ctx, consolidation.Task.ID); err != nil || closed2 || closedID2 != "" {
		t.Fatalf("second CloseCrateForConsolidationTask = (%q, %v, %v), want (\"\", false, nil)", closedID2, closed2, err)
	}
}
