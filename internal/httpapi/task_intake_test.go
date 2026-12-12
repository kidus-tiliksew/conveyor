package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type taskContextReadErrorStore struct{ store.Store }

type countingRoundTripper struct {
	n atomic.Int32
}

func (c *countingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("github must not be called")
}

func (s taskContextReadErrorStore) ListCompactEvents(context.Context, string) ([]core.Event, error) {
	return nil, fmt.Errorf("context read unavailable")
}

type intakeRaceContextReadErrorStore struct {
	store.Store
	intakeLookups int
}

func (s *intakeRaceContextReadErrorStore) GetTaskByIntakeKey(ctx context.Context, key string) (core.Task, bool, error) {
	s.intakeLookups++
	if s.intakeLookups == 1 {
		return core.Task{}, false, nil
	}
	return s.Store.GetTaskByIntakeKey(ctx, key)
}

func (s *intakeRaceContextReadErrorStore) CreateTaskWithDependenciesAndContext(context.Context, core.Task, []string, store.TaskContextInput) error {
	return fmt.Errorf("duplicate intake key")
}

func (s *intakeRaceContextReadErrorStore) ListCompactEvents(context.Context, string) ([]core.Event, error) {
	return nil, fmt.Errorf("context read unavailable")
}

func TestTaskIntakeRetryUsesCreateTimeContextAfterLaterEdits(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	for _, id := range []string{"req-original", "req-later"} {
		requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{
			Content: "# " + id, Origin: core.RequirementOriginOperator,
			Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: id}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Stable contextual task", nil }
	req := createTaskReq{Body: "same request", Repo: "api", RequirementIDs: []string{"req-original"}}
	first, err := server.createTaskRecord(ctx, req, "stable-context", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.UpdateTaskContext(ctx, first.Task.ID, store.TaskContextChange{
		Add:    store.TaskContextInput{RequirementIDs: []string{"req-later"}},
		Remove: store.TaskContextInput{RequirementIDs: []string{"req-original"}},
	}); err != nil {
		t.Fatal(err)
	}
	retry, err := server.createTaskRecord(ctx, req, "stable-context", "mcp")
	if err != nil || retry.Created || retry.Task.ID != first.Task.ID {
		t.Fatalf("retry=%+v err=%v", retry, err)
	}
	if len(retry.Task.Context.Requirements) != 1 || retry.Task.Context.Requirements[0].ID != "req-later" {
		t.Fatalf("retry response did not retain live context: %+v", retry.Task.Context)
	}
	liveContextRequest := req
	liveContextRequest.RequirementIDs = []string{"req-later"}
	if _, err = server.createTaskRecord(ctx, liveContextRequest, "stable-context", "mcp"); err == nil || !strings.Contains(err.Error(), "different task") {
		t.Fatalf("live context incorrectly replaced intake authority: %v", err)
	}
}

func TestTaskIntakeRetriesPropagateContextReadErrors(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Retry context", nil }
	req := createTaskReq{Body: "same request", Repo: "api"}
	if _, err := server.createTaskRecord(ctx, req, "context-error", "mcp"); err != nil {
		t.Fatal(err)
	}

	server.Store = taskContextReadErrorStore{Store: st}
	if _, err := server.createTaskRecord(ctx, req, "context-error", "mcp"); err == nil || !strings.Contains(err.Error(), "context read unavailable") {
		t.Fatalf("normal retry context error=%v", err)
	}

	server.Store = &intakeRaceContextReadErrorStore{Store: st}
	if _, err := server.createTaskRecord(ctx, req, "context-error", "mcp"); err == nil || !strings.Contains(err.Error(), "context read unavailable") {
		t.Fatalf("concurrent retry context error=%v", err)
	}
}

func crateText(value string) *string { return &value }

func TestTaskIntakeDefaultsBaseBranchFromCrate(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	crates := st.(store.CrateStore)
	crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Wave", Branch: crateText("feature/wave")})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "api", Base: "develop"}}}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Crate branch task", nil }
	req := createTaskReq{Body: "crate branch default", Repo: "api", CrateID: crate.ID}
	result, err := server.createTaskRecord(ctx, req, "", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if result.Task.BaseBranch != "feature/wave" {
		t.Fatalf("base branch = %q, want crate branch", result.Task.BaseBranch)
	}
}

func TestTaskIntakeKeepsExplicitBaseBranchWithCrate(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	crates := st.(store.CrateStore)
	crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Wave", Branch: crateText("feature/wave")})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "api", Base: "develop"}}}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Explicit base", nil }
	req := createTaskReq{Body: "explicit base", Repo: "api", CrateID: crate.ID, BaseBranch: "explicit"}
	result, err := server.createTaskRecord(ctx, req, "", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if result.Task.BaseBranch != "explicit" {
		t.Fatalf("base branch = %q, want explicit", result.Task.BaseBranch)
	}
}

func TestTaskIntakeUsesRepoBaseWhenCrateHasNoBranch(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	crates := st.(store.CrateStore)
	crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Wave"})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "api", Base: "develop"}}}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Repo base", nil }
	req := createTaskReq{Body: "no crate branch", Repo: "api", CrateID: crate.ID}
	result, err := server.createTaskRecord(ctx, req, "", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if result.Task.BaseBranch != "develop" {
		t.Fatalf("base branch = %q, want repo base", result.Task.BaseBranch)
	}
}

// A crate branch edit compares each member with its own repository's
// configured base (api on main, ui on trunk) and makes no GitHub request
// (req-crates AC-7.2; component-crates invariant 40; DEC-155(7)).
func TestCrateBranchEditRetargetsMember(t *testing.T) {
	f := newCrateFixture(t)
	f.server.Repos = []string{"api", "ui"}
	transport := &countingRoundTripper{}
	f.server.GitHubApps = githubtrigger.NewAppClient(&http.Client{Transport: transport}, "https://github.invalid")
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Wave", "branch": "feature/wave"})
	member := func(repo, base string) core.Task {
		task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: repo, Title: "Retarget member", Body: "Retarget member.", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(), PlanState: core.PlanNotRequired, BaseBranch: base}
		task.Branch = "conveyor/task-" + task.ID
		task.Crate = &core.TaskCrate{ID: crate.ID}
		if err := f.store.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	apiOnBase := member("api", "main")
	uiOnBase := member("ui", "trunk")
	uiOnMain := member("ui", "main")
	status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+crate.ID, map[string]any{"branch": "feature/other"})
	if status != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", status, raw)
	}
	for _, want := range []struct {
		task core.Task
		base string
	}{{apiOnBase, "feature/other"}, {uiOnBase, "feature/other"}, {uiOnMain, "main"}} {
		got, err := f.store.GetTask(f.ctx, want.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.BaseBranch != want.base {
			t.Fatalf("%s member on %q: base branch after crate edit = %q, want %q", want.task.Repo, want.task.BaseBranch, got.BaseBranch, want.base)
		}
	}
	if transport.n.Load() != 0 {
		t.Fatalf("github transport calls=%d, want 0", transport.n.Load())
	}
}

func TestTaskIntakeRetryReturnsRetargetedBaseAfterCrateBranchChange(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	crates := st.(store.CrateStore)
	crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Wave", Branch: crateText("feature/wave")})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Idempotent crate base", nil }
	req := createTaskReq{Body: "idempotent crate base", Repo: "api", CrateID: crate.ID}
	first, err := server.createTaskRecord(ctx, req, "crate-base-key", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := crates.UpdateCrate(ctx, crate.ID, store.CratePatch{BranchSet: true, Branch: crateText("feature/other")}); err != nil {
		t.Fatal(err)
	}
	if _, err := crates.UpdateCrate(ctx, crate.ID, store.CratePatch{BranchSet: true, Branch: nil}); err != nil {
		t.Fatal(err)
	}
	retry, err := server.createTaskRecord(ctx, req, "crate-base-key", "mcp")
	if err != nil || retry.Created || retry.Task.ID != first.Task.ID {
		t.Fatalf("retry=%+v err=%v", retry, err)
	}
	if retry.Task.BaseBranch != "feature/other" {
		t.Fatalf("retry base branch = %q", retry.Task.BaseBranch)
	}
}

func TestTaskIntakeMissingCrateRefusesBeforeTitle(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	titles := 0
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) {
		titles++
		return "Should not run", nil
	}
	req := createTaskReq{Body: "missing crate", Repo: "api", CrateID: "crate-000000-000000"}
	_, err := server.createTaskRecord(ctx, req, "", "mcp")
	var refused *taskCreateError
	if !errors.As(err, &refused) || refused.Code != "crate_not_found" || titles != 0 {
		t.Fatalf("err=%v titles=%d", err, titles)
	}
}
