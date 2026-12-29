package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestDecisionModesIntegration covers what the shared cases cannot: the table is
// added again by an interrupted startup, a second connection reads a committed
// choice at once, an unknown stored value counts as Ask, and a failed event takes
// the setting back with it.
func TestDecisionModesIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "decision-modes-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-mode", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// The previous ledger version: the table does not exist. The second pass
	// repeats a startup that stopped before its ledger row.
	exec(`DROP TABLE decision_modes`)
	for range 2 {
		exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=82`)
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(step string, target store.DecisionModeTarget, mode core.DecisionMode, source store.DecisionModeSource) {
		t.Helper()
		if got, err := st.GetDecisionMode(ctx, target); err != nil || got.EffectiveMode != mode || got.Source != source {
			t.Fatalf("%s: %+v, %v, want %s from %s", step, got, err, mode, source)
		}
	}
	workspaceTarget := store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: workspaceID}
	expect("upgraded workspace", workspaceTarget, core.DecisionModeAsk, "default")

	task := core.Task{ID: core.NewTaskID(), Workspace: workspaceID, Title: "Modes", Repo: "app", BaseBranch: "main", State: core.TaskQueued}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	target := store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: task.ID}
	conn, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, mode := range []core.DecisionMode{core.DecisionModeAuto, core.DecisionModeProductOnly, core.DecisionModeAsk, core.DecisionModeAuto} {
		if _, err := st.SetDecisionMode(ctx, workspaceTarget, mode); err != nil {
			t.Fatal(err)
		}
		modes, err := scanDecisionModes(conn.QueryRowContext(ctx, decisionModeSelects[target.Scope], workspaceID, task.ID), target)
		if err != nil || modes != (core.DecisionModes{Workspace: mode}) {
			t.Fatalf("second connection read %+v, %v, want the workspace's %s", modes, err, mode)
		}
	}

	exec(`INSERT INTO decision_modes (workspace_id, scope_kind, scope_id, mode) VALUES (?, 'task', ?, 'free')`, workspaceID, task.ID)
	expect("unknown stored value", target, core.DecisionModeAsk, "task")
	if _, err := st.SetDecisionMode(ctx, target, core.DecisionModeProductOnly); err != nil {
		t.Fatal(err)
	}
	broken := store.WithActor(ctx, store.Actor{ID: "user:\x00", Role: core.ActorHuman})
	if _, err := st.SetDecisionMode(broken, target, core.DecisionModeAuto); err == nil {
		t.Fatal("a write without its event succeeded")
	}
	expect("after a failed event", target, core.DecisionModeProductOnly, "task")
}
