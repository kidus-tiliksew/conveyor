package postgres

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const decisionModesMigrationVersion = 218

// TestDecisionModesMigrationIntegration upgrades a stored workspace to Ask with
// no setup, keeps the values that the table refuses out of it, and proves that a
// failed event takes the setting back with it.
func TestDecisionModesMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, decisionModesMigrationVersion-1)
	workspaceID := "decision-modes-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-mode", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, decisionModesMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	target := store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: workspaceID}
	expect := func(step string, mode core.DecisionMode, source store.DecisionModeSource) {
		t.Helper()
		if got, err := st.GetDecisionMode(ctx, target); err != nil || got.EffectiveMode != mode || got.Source != source {
			t.Fatalf("%s: %+v, %v, want %s from %s", step, got, err, mode, source)
		}
	}
	expect("upgraded workspace", core.DecisionModeAsk, "default")

	for name, args := range map[string][]any{
		"unknown mode":      {workspaceID, "workspace", workspaceID, "free"},
		"unknown level":     {workspaceID, "requirement", "req", "ask"},
		"foreign workspace": {workspaceID, "workspace", "another", "ask"},
	} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO decision_modes (workspace_id, scope_kind, scope_id, mode) VALUES ($1, $2, $3, $4)`, args...); err == nil {
			t.Errorf("%s: the table took the row", name)
		}
	}

	if _, err := st.SetDecisionMode(ctx, target, core.DecisionModeAuto); err != nil {
		t.Fatal(err)
	}
	// PostgreSQL refuses a NUL in text, so the event insert fails after the
	// setting's update.
	broken := store.WithActor(ctx, store.Actor{ID: "user:\x00", Role: core.ActorHuman})
	if _, err := st.SetDecisionMode(broken, target, core.DecisionModeProductOnly); err == nil {
		t.Fatal("a write without its event succeeded")
	}
	expect("after a failed event", core.DecisionModeAuto, "workspace")
}
