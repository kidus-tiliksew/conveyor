package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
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

// TestTaskIntakeRefusesSecondRepositoryInBranchedCrate: JSON, multipart, and
// consolidation intake of a task from a second repository into a crate with a
// branch answer 409 crate_repository_conflict and record no task. The same
// repository and a crate without a branch still take the task.
func TestTaskIntakeRefusesSecondRepositoryInBranchedCrate(t *testing.T) {
	f := newCrateFixture(t)
	branched := f.createCrate(t, f.editor, map[string]any{"name": "API only", "branch": "crate/api-intake"})
	open := f.createCrate(t, f.editor, map[string]any{"name": "Any repository"})
	f.taskInRepo(t, "api", branched.ID)
	f.taskInRepo(t, "api", open.ID)
	before := f.recorded(t)
	for _, tc := range []struct {
		name   string
		fields map[string]any
	}{
		{"json", map[string]any{"body": "Second repository.", "repo": "ui", "crate_id": branched.ID}},
		{"consolidation", map[string]any{"body": "Second repository consolidation.", "repo": "ui", "crate_id": branched.ID, "consolidation": true}},
	} {
		refused := f.postTaskJSON(t, f.editor, tc.fields)
		if refused.status != http.StatusConflict || refused.code() != "crate_repository_conflict" || !strings.Contains(refused.body, branched.ID) {
			t.Fatalf("%s intake status=%d body=%s", tc.name, refused.status, refused.body)
		}
	}
	multipart := f.postTaskMultipart(t, f.editor, map[string]any{"body": "Second repository upload.", "repo": "ui", "crate_id": branched.ID}, "second-repository")
	if multipart.status != http.StatusConflict || multipart.code() != "crate_repository_conflict" {
		t.Fatalf("multipart intake status=%d body=%s", multipart.status, multipart.body)
	}
	if after := f.recorded(t); after != before {
		t.Fatalf("refused intake recorded state:\nbefore %s\nafter  %s", before, after)
	}
	if same := f.postTaskJSON(t, f.editor, map[string]any{"body": "Same repository.", "repo": "api", "crate_id": branched.ID}); same.status != http.StatusCreated || same.task.TaskCrateID() != branched.ID {
		t.Fatalf("same repository intake status=%d body=%s", same.status, same.body)
	}
	if mixed := f.postTaskJSON(t, f.editor, map[string]any{"body": "Crate without a branch.", "repo": "ui", "crate_id": open.ID}); mixed.status != http.StatusCreated || mixed.task.TaskCrateID() != open.ID {
		t.Fatalf("intake into a crate without a branch status=%d body=%s", mixed.status, mixed.body)
	}
}

// A settings save without a base branch reads back main, and a task filed for
// that repository without a base branch has main too.
func TestTaskIntakeUsesMainAfterSaveWithoutBase(t *testing.T) {
	for _, base := range []string{"", " \t"} {
		f := newBoundsFixture(t)
		// Intake reads the saved settings, as it does on a running server.
		f.server.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
			return f.st.RuntimeConfig(ctx, f.server.Deployment)
		}
		handler := f.server.Handler()
		call := func(method, path string, body any, version string, want int) string {
			t.Helper()
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(method, path, strings.NewReader(string(data)))
			request.Header.Set("Authorization", "Bearer "+boundsOwnerToken)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("If-Match", version)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != want {
				t.Fatalf("base %q: %s %s: status %d: %s", base, method, path, response.Code, response.Body)
			}
			return response.Body.String()
		}
		document := contextualWorkspaceDocument()
		document.Repos = []config.Repo{{Name: "api", URL: "https://github.com/example/api", Base: base}, {Name: "web", URL: "https://github.com/example/web", Base: "develop"}}
		call(http.MethodPut, "/v1/workspaces/demo/config", map[string]any{"document": document}, "1", http.StatusOK)

		var read config.VersionedDocument
		if err := json.Unmarshal([]byte(call(http.MethodGet, "/v1/workspaces/demo/config", nil, "", http.StatusOK)), &read); err != nil {
			t.Fatal(err)
		}
		stored, err := f.st.WorkspaceConfig(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for path, record := range map[string]config.VersionedDocument{"read": read, "stored": stored} {
			if repos := record.Document.Repos; record.Version != 2 || len(repos) != 2 || repos[0].Base != "main" || repos[1].Base != "develop" {
				t.Fatalf("base %q: %s version %d with repositories %+v, want version 2 with main and develop", base, path, record.Version, repos)
			}
		}
		for repo, want := range map[string]string{"api": "main", "web": "develop"} {
			var filed struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(call(http.MethodPost, "/v1/tasks?workspace_id=demo", map[string]any{"body": "Work without a stated base", "repo": repo}, "", http.StatusCreated)), &filed); err != nil {
				t.Fatal(err)
			}
			task, err := f.st.GetTask(f.ctx, filed.ID)
			if err != nil {
				t.Fatal(err)
			}
			if task.Repo != repo || task.BaseBranch != want {
				t.Fatalf("base %q: the task for %s has repository %q and base %q, want base %q", base, repo, task.Repo, task.BaseBranch, want)
			}
		}
	}
}

// A crate branch edit compares each member with its own repository's
// configured base (api on main, ui on trunk), retargets open matching members
// including claimed and PR-recorded ones, and makes no GitHub request
// (req-crates AC-7.2; component-crates invariant 40; DEC-155(7)).
func TestCrateBranchEditRetargetsMember(t *testing.T) {
	f := newCrateFixture(t)
	f.server.Repos = []string{"api", "ui"}
	transport := &countingRoundTripper{}
	f.server.GitHubApps = githubtrigger.NewAppClient(&http.Client{Transport: transport}, "https://github.invalid")
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Wave", "branch": "feature/wave"})
	member := func(repo, base string, state core.TaskState) core.Task {
		task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: repo, Title: "Retarget member", Body: "Retarget member.", State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(), PlanState: core.PlanNotRequired, BaseBranch: base}
		task.Branch = "conveyor/task-" + task.ID
		task.Crate = &core.TaskCrate{ID: crate.ID}
		if err := f.store.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	// A crate with a branch holds tasks from one repository, so every member
	// is a ui task. The ui base branch is trunk, so a member on main keeps it.
	uiOnBase := member("ui", "trunk", core.TaskQueued)
	uiOnMain := member("ui", "main", core.TaskQueued)
	now := time.Now().UTC()
	claimed := member("ui", "trunk", core.TaskRunning)
	job := core.Job{ID: claimed.ID + "-implement-1", TaskID: claimed.ID, Stage: core.StageImplement, State: core.JobPending}
	if _, err := storetest.CreateStageWorkOrder(f.ctx, f.store, job, core.WorkOrder{
		ID: job.ID, JobID: job.ID, TaskID: claimed.ID, Stage: core.StageImplement,
		State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(f.ctx, f.store, job.ID, core.WorkOrderClaim{
		ClaimantID: "worker", SessionID: "crate-retarget", ClientToken: "crate-retarget",
		Lease: time.Hour, ExecutionTimeout: time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	withPR := member("ui", "trunk", core.TaskQueued)
	if err := f.store.AppendEvent(f.ctx, core.Event{
		TaskID: withPR.ID, Kind: "pull_request.opened", ActorRole: core.ActorSystem,
		At: now, Payload: core.JSONPayload(map[string]any{"number": 12}),
	}); err != nil {
		t.Fatal(err)
	}
	status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+crate.ID, map[string]any{"branch": "feature/other"})
	if status != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", status, raw)
	}
	for _, want := range []struct {
		task core.Task
		base string
	}{
		{uiOnBase, "feature/other"},
		{uiOnMain, "main"},
		{claimed, "feature/other"},
		{withPR, "feature/other"},
	} {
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

// A crate branch edit reads workspace configuration once so branch refusal
// and member retargeting use the same snapshot (req-crates AC-7.2;
// component-crates invariant 40).
func TestCrateBranchEditUsesSingleConfigRead(t *testing.T) {
	f := newCrateFixture(t)
	crate := f.createCrate(t, f.editor, map[string]any{"name": "Wave", "branch": "feature/wave"})
	member := func(repo, base string) core.Task {
		task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: repo, Title: "Snapshot member", Body: "Snapshot member.", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(), PlanState: core.PlanNotRequired, BaseBranch: base}
		task.Branch = "conveyor/task-" + task.ID
		task.Crate = &core.TaskCrate{ID: crate.ID}
		if err := f.store.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	apiOnMain := member("api", "main")
	apiOnDevelop := member("api", "develop")

	var calls atomic.Int32
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) {
		if calls.Add(1) == 1 {
			return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "api", Base: "main"}, {Name: "ui", Base: "trunk"}}}, nil
		}
		return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "api", Base: "develop"}, {Name: "ui", Base: "trunk"}}}, nil
	}

	status, raw := f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+crate.ID, map[string]any{"branch": "feature/other"})
	if status != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", status, raw)
	}
	if calls.Load() != 1 {
		t.Fatalf("config provider calls=%d, want 1", calls.Load())
	}
	gotMain, err := f.store.GetTask(f.ctx, apiOnMain.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotMain.BaseBranch != "feature/other" {
		t.Fatalf("apiOnMain base=%q, want feature/other", gotMain.BaseBranch)
	}
	gotDevelop, err := f.store.GetTask(f.ctx, apiOnDevelop.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDevelop.BaseBranch != "develop" {
		t.Fatalf("apiOnDevelop base=%q, want develop", gotDevelop.BaseBranch)
	}

	calls.Store(0)
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) {
		if calls.Add(1) == 1 {
			return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "api", Base: "feature/next"}}}, nil
		}
		return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "api", Base: "main"}}}, nil
	}
	status, raw = f.do(t, f.editor, http.MethodPatch, "/v1/crates/"+crate.ID, map[string]any{"branch": "feature/next"})
	if status != http.StatusBadRequest {
		t.Fatalf("refused patch status=%d body=%s", status, raw)
	}
	if calls.Load() != 1 {
		t.Fatalf("refused config provider calls=%d, want 1", calls.Load())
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

// TestTaskIntakeExactKeyAndKeyConflictMarker proves the two intake changes
// a Forum graduation relies on: only a request that asks for the exact key
// keeps surrounding spaces, so every other caller still trims; only the 409
// of a key that holds another input is marked as a key conflict, and its
// answer is unchanged; and a keyed lookup reads only the request's
// workspace (component-forum invariants 9 and 13; component-task-lifecycle
// invariant 17).
func TestTaskIntakeExactKeyAndKeyConflictMarker(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	server := NewServer(st)
	server.Workspace, server.Repos = "demo", []string{"api"}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Keyed", nil }
	trimmed, err := server.createTaskRecord(ctx, createTaskReq{Body: "trimmed", Repo: "api"}, "  key  ", "mcp")
	if err != nil || trimmed.Task.IntakeKey != "key" {
		t.Fatalf("trimmed = %+v err=%v", trimmed.Task, err)
	}
	exactly := intakeOptions{exactKey: true}
	exact, err := server.createTaskRecordWithOptions(ctx, createTaskReq{Body: "exact", Repo: "api"}, "  key  ", "forum", core.TaskQueued, exactly)
	if err != nil || !exact.Created || exact.Task.IntakeKey != "  key  " || exact.Task.ID == trimmed.Task.ID {
		t.Fatalf("exact = %+v err=%v", exact.Task, err)
	}
	replay, err := server.createTaskRecordWithOptions(ctx, createTaskReq{Body: "exact", Repo: "api"}, "  key  ", "forum", core.TaskQueued, exactly)
	if err != nil || replay.Created || replay.Task.ID != exact.Task.ID {
		t.Fatalf("replay = %+v err=%v", replay, err)
	}
	_, err = server.createTaskRecordWithOptions(ctx, createTaskReq{Body: "changed", Repo: "api"}, "  key  ", "forum", core.TaskQueued, exactly)
	var typed *taskCreateError
	if !errors.As(err, &typed) || typed.Status != http.StatusConflict || !typed.keyConflict || typed.Code != "" || typed.Message != "idempotency_key is already used by a different task" {
		t.Fatalf("conflict = %#v", err)
	}
	_, err = server.createTaskRecordWithOptions(ctx, createTaskReq{Body: "x", Repo: "nowhere"}, "other", "forum", core.TaskQueued, exactly)
	if !errors.As(err, &typed) || typed.keyConflict || typed.Status != http.StatusBadRequest {
		t.Fatalf("unknown repo = %#v", err)
	}
	// A keyed lookup is scoped to the context workspace.
	if _, found, err := st.GetTaskByIntakeKey(store.WithWorkspace(ctx, "elsewhere"), "key"); err != nil || found {
		t.Fatalf("foreign lookup found=%v err=%v", found, err)
	}
	if task, found, err := st.GetTaskByIntakeKey(ctx, "key"); err != nil || !found || task.ID != trimmed.Task.ID {
		t.Fatalf("own lookup = %+v found=%v err=%v", task, found, err)
	}
}

// issueSourceCase is one caller source: stored is what a filed task records,
// and is empty when intake refuses the source.
type issueSourceCase struct {
	source string
	stored string
}

var issueSourceCases = []issueSourceCase{
	{"github:org/api#7", ""},
	{"GitHub:Org/Api#7", ""},
	{" github:org/api#7 ", ""},
	{"https://github.com/org/api/issues/7", ""},
	{"https://github.com/org/api/ISSUES/7", ""},
	{"//github.com/org/api/issues/7", ""},
	{"http://GITHUB.com/org/api/issues/7", ""},
	{"github:release", "github:release"},
	{"github:org/api#0", "github:org/api#0"},
	{"github:org/api#x", "github:org/api#x"},
	{"https://github.com/org/api/pull/7", "https://github.com/org/api/pull/7"},
	{"https://example.com/org/api/issues/7", "https://example.com/org/api/issues/7"},
	{"mcp:issue-7", "mcp:issue-7"},
	{"cli", "cli"},
	{"github:org/api#+7", ""},
	{"github:org/api#007", ""},
	{"github:release#7", "github:release#7"},
	{"github:/api#7", "github:/api#7"},
	{"github:org/#7", "github:org/#7"},
	{"github:org/api/extra#7", "github:org/api/extra#7"},
	{"custom://github.com/org/api/issues/7", ""},
	{"github:other/api#7", ""},
	{"https://github.com/other/api/issues/7", ""},
	// Surrounding space goes, and the letter case of a label stays.
	{"  GitHub:Release ", "GitHub:Release"},
}

const issueSourceRefusal = "Only GitHub issue intake can set source to a GitHub issue."

// intakeRecord is every task of the workspace with its complete event list.
type intakeRecord struct {
	tasks  []core.Task
	events map[string][]core.Event
}

func (f *sessionIntakeFixture) record(t *testing.T) intakeRecord {
	t.Helper()
	ctx := store.WithWorkspace(t.Context(), "alpha")
	tasks, err := f.store.ListTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	record := intakeRecord{tasks: tasks, events: map[string][]core.Event{}}
	for _, task := range tasks {
		if record.events[task.ID], err = f.store.ListEvents(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	return record
}

// requireNothingRecorded asserts a refused request left every task and every
// event as they were.
func (f *sessionIntakeFixture) requireNothingRecorded(t *testing.T, before intakeRecord) {
	t.Helper()
	if after := f.record(t); !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused request changed the record:\n got %+v\nwant %+v", after, before)
	}
}

// requireOneNewTask asserts exactly one new task with the stored source and one
// task.created event, and no change to the tasks before it.
func (f *sessionIntakeFixture) requireOneNewTask(t *testing.T, before intakeRecord, taskID, source string) {
	t.Helper()
	after := f.record(t)
	if len(after.tasks) != len(before.tasks)+1 {
		t.Fatalf("tasks=%d, want %d", len(after.tasks), len(before.tasks)+1)
	}
	if _, existed := before.events[taskID]; existed || taskID == "" {
		t.Fatalf("task %q is not new", taskID)
	}
	for id, events := range before.events {
		if !reflect.DeepEqual(after.events[id], events) {
			t.Fatalf("filing changed the events of task %s", id)
		}
	}
	stored, err := f.store.GetTask(store.WithWorkspace(t.Context(), "alpha"), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Source != source {
		t.Fatalf("stored source=%q, want %q", stored.Source, source)
	}
	if created := f.createdEvents(t, taskID); len(created) != 1 {
		t.Fatalf("task.created events=%d, want 1", len(created))
	}
}

// TestRESTIssueSource files each source through both REST routes. Only issue
// intake records a GitHub issue source, and the refusal names the field
// (req-intake-and-triage REQ-4; component-task-lifecycle).
func TestRESTIssueSource(t *testing.T) {
	token := humanIntakeToken(core.WorkspaceRoleMaintainer)
	for _, route := range []struct {
		name string
		post func(*sessionIntakeFixture, *testing.T, map[string]any) restIntakeResult
	}{
		{"json", func(f *sessionIntakeFixture, t *testing.T, fields map[string]any) restIntakeResult {
			return f.postTaskJSON(t, token, fields)
		}},
		{"multipart", func(f *sessionIntakeFixture, t *testing.T, fields map[string]any) restIntakeResult {
			return f.postTaskMultipart(t, token, fields, "")
		}},
	} {
		file := func(t *testing.T, f *sessionIntakeFixture, repo string, source any) restIntakeResult {
			t.Helper()
			fields := map[string]any{"body": "Filed work", "repo": repo}
			if source != nil {
				fields["source"] = source
			}
			return route.post(f, t, fields)
		}
		accept := func(t *testing.T, f *sessionIntakeFixture, repo string, source any, stored string) {
			t.Helper()
			before := f.record(t)
			result := file(t, f, repo, source)
			if result.status != http.StatusCreated || result.task.Source != stored {
				t.Fatalf("status=%d body=%s, want 201 with source %q", result.status, result.body, stored)
			}
			f.requireOneNewTask(t, before, result.task.ID, stored)
		}
		refuse := func(t *testing.T, repo, source string) {
			t.Helper()
			f := newSessionIntakeFixture(t)
			accept(t, f, repo, nil, "api")
			before := f.record(t)
			result := file(t, f, repo, source)
			var payload struct{ Error, Message string }
			if result.status != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s, want 400 invalid_source", result.status, result.body)
			}
			if err := json.Unmarshal([]byte(result.body), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Error != "invalid_source" || payload.Message != issueSourceRefusal {
				t.Fatalf("body=%s, want invalid_source with %q", result.body, issueSourceRefusal)
			}
			f.requireNothingRecorded(t, before)
			accept(t, f, repo, " mcp:issue-7 ", "mcp:issue-7")
		}
		for _, tc := range issueSourceCases {
			t.Run(route.name+" "+tc.source, func(t *testing.T) {
				if tc.stored == "" {
					refuse(t, "api", tc.source)
					return
				}
				accept(t, newSessionIntakeFixture(t), "api", tc.source, tc.stored)
			})
		}
		t.Run(route.name+" another task repository", func(t *testing.T) {
			refuse(t, "ui", "github:org/api#7")
		})
		t.Run(route.name+" default source", func(t *testing.T) {
			for _, blank := range []any{nil, "", "  "} {
				accept(t, newSessionIntakeFixture(t), "api", blank, "api")
			}
		})
	}
}
