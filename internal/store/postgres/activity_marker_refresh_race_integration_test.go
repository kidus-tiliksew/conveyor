package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// A newer refresh that holds the task row must not lose to an older refresh
// that starts while that lock is held. The committed marker has to match the
// ledger maximum, not the older event.
func TestConcurrentRefreshKeepsNewerEventTupleIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	workspace := "refresh-race-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{
		Workspace: workspace,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	task := core.Task{
		ID: "race-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/refresh-race", Title: "refresh race", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	newer, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Rollback(ctx)
	if _, err = newer.Exec(ctx, `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'task.noted','system','system','{}',$3)`, workspace, task.ID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = refreshTaskActivityColumns(ctx, newer, task.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		older, beginErr := st.pool.Begin(ctx)
		if beginErr != nil {
			done <- beginErr
			return
		}
		defer older.Rollback(ctx)
		if _, beginErr = older.Exec(ctx, `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'task.noted','system','system','{}',$3)`, workspace, task.ID, now.Add(time.Second)); beginErr != nil {
			done <- beginErr
			return
		}
		refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if beginErr = refreshTaskActivityColumns(refreshCtx, older, task.ID); beginErr != nil {
			done <- beginErr
			return
		}
		done <- older.Commit(ctx)
	}()
	time.Sleep(200 * time.Millisecond)
	if err = newer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	var ledgerAt time.Time
	var ledgerID int64
	if err = st.pool.QueryRow(ctx, `SELECT at, id FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at DESC, id DESC LIMIT 1`, workspace, task.ID).Scan(&ledgerAt, &ledgerID); err != nil {
		t.Fatal(err)
	}
	var markAt time.Time
	var markID int64
	if err = st.pool.QueryRow(ctx, `SELECT last_event_at, last_event_id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace, task.ID).Scan(&markAt, &markID); err != nil {
		t.Fatal(err)
	}
	if !markAt.Equal(ledgerAt) || markID != ledgerID {
		t.Fatalf("marker (%s, %d) != ledger (%s, %d)", markAt, markID, ledgerAt, ledgerID)
	}
}

// Both event inserts finish before either refresh. FOR UPDATE deadlocks with
// the foreign-key KEY SHARE locks. FOR NO KEY UPDATE lets both commits finish,
// and the marker matches the ledger.
func TestConcurrentInsertBeforeRefreshDoesNotDeadlockIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	workspace := "refresh-deadlock-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{
		Workspace: workspace,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	task := core.Task{
		ID: "deadlock-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/refresh-deadlock", Title: "refresh deadlock", State: core.TaskRunning,
		NextStage: core.StageImplement, CreatedAt: now,
	}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	first, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	second, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Rollback(ctx)
	insert := `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'task.noted','system','system','{}',$3)`
	if _, err = first.Exec(ctx, insert, workspace, task.ID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = second.Exec(ctx, insert, workspace, task.ID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	done := make(chan error, 2)
	go func() {
		if refreshErr := refreshTaskActivityColumns(refreshCtx, first, task.ID); refreshErr != nil {
			done <- refreshErr
			return
		}
		done <- first.Commit(ctx)
	}()
	go func() {
		if refreshErr := refreshTaskActivityColumns(refreshCtx, second, task.ID); refreshErr != nil {
			done <- refreshErr
			return
		}
		done <- second.Commit(ctx)
	}()
	for range 2 {
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
	var ledgerAt time.Time
	var ledgerID int64
	if err = st.pool.QueryRow(ctx, `SELECT at, id FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at DESC, id DESC LIMIT 1`, workspace, task.ID).Scan(&ledgerAt, &ledgerID); err != nil {
		t.Fatal(err)
	}
	var markAt time.Time
	var markID int64
	if err = st.pool.QueryRow(ctx, `SELECT last_event_at, last_event_id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace, task.ID).Scan(&markAt, &markID); err != nil {
		t.Fatal(err)
	}
	if !markAt.Equal(ledgerAt) || markID != ledgerID {
		t.Fatalf("marker (%s, %d) != ledger (%s, %d)", markAt, markID, ledgerAt, ledgerID)
	}
}
