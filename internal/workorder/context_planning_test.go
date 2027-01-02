package workorder

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// A claimed order lists the planning files of its task and its crate apart
// from lineage artifacts, reads their exact bytes, and cannot read another
// task's planning file.
func TestWorkOrderListsAndReadsTaskAndCratePlanningFiles(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "demo")
	st := store.NewMemory()
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {Execution: config.ExecutionMCP, TimeoutText: "4h", Timeout: 4 * time.Hour}}}}
	crate, err := st.(store.CrateStore).CreateCrate(ctx, store.CrateInput{Name: "Planning crate"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Pack: p, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	orders := map[string]string{}
	for _, id := range []string{"planning-member", "planning-other"} {
		task := core.Task{ID: id, Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		if id == "planning-member" {
			task.Crate = &core.TaskCrate{ID: crate.ID, Name: crate.Name}
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: id + "-implement-1", TaskID: id, Stage: core.StageImplement, State: core.JobPending}
		if _, err := storetest.CreateStageWorkOrder(ctx, st, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: task.CreatedAt}); err != nil {
			t.Fatal(err)
		}
		orders[id] = job.ID
	}
	suite := []byte(`{"cases":[{"id":"CASE-1"}]}`)
	mockup := []byte("<html><body><script>alert(1)</script></body></html>")
	onTask, err := st.AttachPlanningArtifact(ctx, core.Artifact{Name: "suite.cases.json", ContentType: "application/json", TaskID: "planning-member"}, suite)
	if err != nil {
		t.Fatal(err)
	}
	onCrate, err := st.AttachPlanningArtifact(ctx, core.Artifact{Name: "mockup.html", ContentType: "text/html", CrateID: crate.ID}, mockup)
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.AttachPlanningArtifact(ctx, core.Artifact{Name: "other.md", ContentType: "text/markdown", TaskID: "planning-other"}, []byte("# other task"))
	if err != nil {
		t.Fatal(err)
	}
	for id, orderID := range orders {
		if _, err := storetest.For(st).ClaimWorkOrder(ctx, orderID, core.WorkOrderClaim{SessionID: id + "-session", ClientToken: "secret-" + id, Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}

	contract, err := s.Get(ctx, orders["planning-member"], "planning-member-session")
	if err != nil {
		t.Fatal(err)
	}
	if contract.PlanningArtifactsTruncated || len(contract.PlanningArtifacts) != 2 {
		t.Fatalf("planning artifacts = %+v truncated=%v", contract.PlanningArtifacts, contract.PlanningArtifactsTruncated)
	}
	wantScopes := map[string]string{onTask.ID: PlanningArtifactScopeTask, onCrate.ID: PlanningArtifactScopeCrate}
	for _, reference := range contract.PlanningArtifacts {
		if wantScopes[reference.ID] != reference.Scope || reference.SHA256 != reference.ID || reference.Role != core.ArtifactRolePlanningContext || reference.ReadTool != "read_artifact" || reference.WorkOrderID != orders["planning-member"] {
			t.Fatalf("planning reference = %+v", reference)
		}
	}
	for _, reference := range contract.Artifacts {
		if reference.Role == core.ArtifactRolePlanningContext {
			t.Fatalf("a planning file entered lineage artifacts: %+v", reference)
		}
	}
	encoded, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "alert(1)") || strings.Contains(string(encoded), "CASE-1") {
		t.Fatal("the work order carried planning file bytes")
	}

	for _, want := range []struct {
		id      string
		content []byte
	}{{onTask.ID, suite}, {onCrate.ID, mockup}} {
		read, err := s.ReadArtifact(ctx, orders["planning-member"], "planning-member-session", want.id)
		if err != nil {
			t.Fatalf("read %s: %v", want.id, err)
		}
		decoded, err := base64.StdEncoding.DecodeString(read.Data)
		if err != nil || string(decoded) != string(want.content) {
			t.Fatalf("read %s = %q, %v", want.id, decoded, err)
		}
	}
	if _, err := s.ReadArtifact(ctx, orders["planning-member"], "planning-member-session", other.ID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("cross-task planning read err = %v", err)
	}
	if _, err := s.ReadArtifact(ctx, orders["planning-other"], "planning-other-session", onCrate.ID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("a task outside the crate read its planning file: %v", err)
	}
	outside, err := s.Get(ctx, orders["planning-other"], "planning-other-session")
	if err != nil {
		t.Fatal(err)
	}
	if len(outside.PlanningArtifacts) != 1 || outside.PlanningArtifacts[0].ID != other.ID {
		t.Fatalf("other task planning artifacts = %+v", outside.PlanningArtifacts)
	}
}

// The order lists at most the bound, task files first, and says when it
// left files out.
func TestSelectPlanningArtifactsBoundsAndOrdersByOwner(t *testing.T) {
	var links []core.Artifact
	for i := range store.MaxPlanningArtifacts + 5 {
		links = append(links, core.Artifact{ID: fmt.Sprintf("crate-%02d", i), Role: core.ArtifactRolePlanningContext, CrateID: "crate"})
	}
	links = append(links,
		core.Artifact{ID: "task-file", Role: core.ArtifactRolePlanningContext, TaskID: "task"},
		core.Artifact{ID: "context-file", Role: core.ArtifactRoleTaskContext, TaskID: "task"},
		core.Artifact{ID: "foreign-file", Role: core.ArtifactRolePlanningContext, TaskID: "other"},
	)
	selected, more := store.SelectPlanningArtifacts(links, "task", "crate")
	if !more || len(selected) != store.MaxPlanningArtifacts || selected[0].ID != "task-file" {
		t.Fatalf("selected %d more=%v first=%+v", len(selected), more, selected[0])
	}
	for _, artifact := range selected {
		if artifact.ID == "context-file" || artifact.ID == "foreign-file" {
			t.Fatalf("selected %s", artifact.ID)
		}
	}
	if selected, more := store.SelectPlanningArtifacts(links[:3], "task", "crate"); more || len(selected) != 3 {
		t.Fatalf("small selection = %d more=%v", len(selected), more)
	}
}
