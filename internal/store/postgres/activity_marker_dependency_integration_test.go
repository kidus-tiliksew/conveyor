package postgres

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Closing a dependency after the dependent already has an activity cursor must
// refresh that dependent's marker in the same transaction. A stale tuple makes
// a later activity read omit task.dependency_unsatisfiable.
func TestDependencyClosureRefreshesDependentActivityMarkerIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	workspace := "dep-marker-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{
		Workspace: workspace,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	dependency := core.Task{
		ID: "dep-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/dep-marker-dependency", Title: "dependency", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	dependent := core.Task{
		ID: "child-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/dep-marker-dependent", Title: "dependent", State: core.TaskQueued,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err = st.CreateTask(ctx, dependency); err != nil {
		t.Fatal(err)
	}
	if err = st.CreateTask(ctx, dependent); err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, `INSERT INTO task_dependencies (workspace_id, task_id, depends_on_task_id) VALUES ($1,$2,$3)`,
		workspace, dependent.ID, dependency.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: dependent.ID, Kind: "task.noted", At: now, Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.New(st).Perform(ctx, dependency.ID, taskops.Command{Kind: core.TaskCancel}); err != nil {
		t.Fatal(err)
	}
	var eventAt time.Time
	var eventID int64
	if err = st.pool.QueryRow(ctx, `SELECT at, id FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at DESC, id DESC LIMIT 1`,
		workspace, dependent.ID).Scan(&eventAt, &eventID); err != nil {
		t.Fatal(err)
	}
	var markAt time.Time
	var markID int64
	if err = st.pool.QueryRow(ctx, `SELECT last_event_at, last_event_id FROM tasks WHERE workspace_id=$1 AND id=$2`,
		workspace, dependent.ID).Scan(&markAt, &markID); err != nil {
		t.Fatal(err)
	}
	if !markAt.Equal(eventAt) || markID != eventID {
		t.Fatalf("marker (%s, %d) != ledger (%s, %d)", markAt, markID, eventAt, eventID)
	}
}
