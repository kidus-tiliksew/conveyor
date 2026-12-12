package storetest

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runRepositoryInstall(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	cfg := *x.Config
	cfg.Repos = append([]config.Repo(nil), cfg.Repos...)
	// The install opt-in is a write-time request: an update that carries
	// true, false, or nothing stores none, and no read returns one
	// (req-repository-onboarding AC-3.1; component-http-api invariant 31).
	for _, choice := range []*bool{config.InstallSwitch(true), config.InstallSwitch(false), nil} {
		current, err := st.WorkspaceConfig(ctx)
		requireOK(t, err)
		cfg.Repos[0].InstallConveyor = choice
		receipt, err := st.UpdateWorkspaceConfig(ctx, current.Version, &cfg)
		requireOK(t, err)
		saved, err := st.WorkspaceConfig(ctx)
		requireOK(t, err)
		runtime, err := st.RuntimeConfig(ctx, x.Config)
		requireOK(t, err)
		if receipt.Document.Repos[0].InstallConveyor != nil || saved.Document.Repos[0].InstallConveyor != nil || runtime.Repos[0].InstallConveyor != nil {
			t.Fatalf("install opt-in %v was stored or read back", choice)
		}
		if cfg.Repos[0].InstallConveyor != choice {
			t.Fatal("update changed the caller's configuration")
		}
	}
	runRepositoryInstallLock(t, x)
	repo := cfg.Repos[0].Name
	create := func(attempt int) core.Task {
		id := core.NewTaskID()
		return core.Task{ID: id, Workspace: x.Workspace, Source: core.RepositoryRegistrationSource, IntakeKey: store.RepositoryInstallKey(x.Workspace, repo, attempt), RepositoryInstallAttempt: attempt, Title: "Install Conveyor", Body: "Run conveyor repo init", Repo: repo, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}
	}
	first := create(1)
	requireOK(t, st.CreateTaskWithDependenciesAndContext(ctx, first, nil, store.TaskContextInput{}))
	attempts, err := st.ListRepositoryInstallTasks(ctx, repo)
	requireOK(t, err)
	if len(attempts) != 1 || attempts[0].TaskID != first.ID || attempts[0].Attempt != 1 || attempts[0].State != core.TaskQueued {
		t.Fatalf("mapping=%+v", attempts)
	}
	duplicate := create(1)
	if err := st.CreateTaskWithDependenciesAndContext(ctx, duplicate, nil, store.TaskContextInput{}); err == nil {
		t.Fatal("duplicate attempt accepted")
	}
	if _, err := st.GetTask(ctx, duplicate.ID); err == nil {
		t.Fatal("failed mapping left a task")
	}
	foreign, err := st.ListRepositoryInstallTasks(store.WithWorkspace(ctx, "other"), repo)
	requireOK(t, err)
	if len(foreign) != 0 {
		t.Fatal("mapping leaked workspace")
	}
	events, err := st.ListEvents(ctx, first.ID)
	requireOK(t, err)
	found := false
	for _, event := range events {
		if event.Kind != "task.created" {
			continue
		}
		// Every task.created joins the task to its own blueprint and nothing
		// else (component-lineage); registration adds no other edge.
		projection := store.ProjectLineageEvent(x.Workspace, event)
		if len(projection.Links) != 1 || projection.Links[0].Kind != "plans" ||
			projection.Links[0].SrcType != core.LineageBlueprint || projection.Links[0].SrcID != first.ID ||
			projection.Links[0].DstType != core.LineageTask || projection.Links[0].DstID != first.ID {
			t.Fatalf("registration fabricated lineage links: %+v", projection.Links)
		}
		found = true
	}
	if !found {
		t.Fatal("missing task creation event")
	}
	_, err = st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "repository registration replay", RequestID: core.NewTaskID()})
	requireOK(t, err)
	_, err = taskops.New(st).Cancel(ctx, core.Intervention{TaskID: first.ID, Action: core.InterventionCancel, ReasonCode: "operator_cancel"})
	requireOK(t, err)
	second := create(2)
	requireOK(t, st.CreateTaskWithDependenciesAndContext(ctx, second, nil, store.TaskContextInput{}))
	attempts, err = st.ListRepositoryInstallTasks(ctx, repo)
	requireOK(t, err)
	if len(attempts) != 2 || attempts[0].State != core.TaskClosed || attempts[1].TaskID != second.ID {
		t.Fatalf("retry mapping=%+v", attempts)
	}
}

// runRepositoryInstallLock proves the lock that configuration saves and
// explicit install actions share: a second client waits on the same
// workspace and key, and another workspace's key is independent
// (component-http-api invariant 34; component-persistence invariant 6).
func runRepositoryInstallLock(t *testing.T, x Fixture) {
	t.Helper()
	const key = "repository-registration"
	first := x.Backend
	second := store.Store(x.Backend)
	if x.ReopenVerification != nil {
		second = x.ReopenVerification(t)
	}
	ctx := x.Context
	var mu sync.Mutex
	var order []string
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, event)
	}
	locked, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- first.WithTaskSideEffectLock(ctx, key, func(context.Context) error {
			record("first-enter")
			close(locked)
			<-release
			record("first-exit")
			return nil
		})
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("repository registration lock was not acquired")
	}
	other := make(chan error, 1)
	go func() {
		other <- second.WithTaskSideEffectLock(store.WithWorkspace(ctx, x.Workspace+"-other"), key, func(context.Context) error {
			record("other-workspace")
			return nil
		})
	}()
	select {
	case err := <-other:
		requireOK(t, err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("another workspace waited on the repository registration lock")
	}
	waiting := make(chan error, 1)
	go func() {
		waiting <- second.WithTaskSideEffectLock(ctx, key, func(context.Context) error {
			record("second-enter")
			return nil
		})
	}()
	select {
	case err := <-waiting:
		close(release)
		t.Fatalf("a second client entered the held repository registration lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	for name, done := range map[string]chan error{"holder": held, "waiter": waiting} {
		select {
		case err := <-done:
			requireOK(t, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("repository registration lock %s did not finish", name)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(order, []string{"first-enter", "other-workspace", "first-exit", "second-enter"}) {
		t.Fatalf("repository registration lock order = %v", order)
	}
}
