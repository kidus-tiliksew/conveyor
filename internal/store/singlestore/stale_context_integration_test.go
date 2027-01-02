package singlestore

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestStaleContextBackfillIntegration replays recorded events into empty
// stale-context tables, as the upgrade does, and twice, as a repeated start
// does. A document keeps the version its attachment recorded, a task with a
// past delivery claim ends detection without a saved difference, and a cited
// decision takes the one in effect at the replay.
func TestStaleContextBackfillIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "stale-backfill"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	content := func(version int) string {
		return "# Backfill v" + strconv.Itoa(version) + "\n\n```conveyor:governs\n- repo: stale-backfill-elsewhere\n  paths:\n    - stale/**\n```\n"
	}
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "stale-backfill-design", Title: "Backfill", Category: "Component design"},
		core.SystemDesignVersion{Content: content(1), Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version, 0); err != nil {
		t.Fatal(err)
	}
	decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Backfill.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if decision, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
		t.Fatal(err)
	}
	newTask := func(id, body string) core.Task {
		return core.Task{ID: id, Workspace: workspaceID, Source: "test", Title: id, Body: body, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + id,
			State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	}
	open := newTask("stale-backfill-open", "Cites "+decision.ID+".")
	delivered := newTask("stale-backfill-claimed", "")
	planned := newTask("stale-backfill-planned", "")
	for _, task := range []core.Task{open, delivered, planned} {
		if err = st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err = st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design.ID}}}); err != nil {
			t.Fatal(err)
		}
	}
	claimed := core.WorkOrder{ID: delivered.ID + "-implement-1", TaskID: delivered.ID, Stage: core.StageImplement, AttemptID: "attempt-1"}
	if err = st.AppendEvent(ctx, core.Event{TaskID: delivered.ID, Kind: "work_order.claimed", Payload: store.WorkOrderEventPayload(claimed)}); err != nil {
		t.Fatal(err)
	}
	// A person attached a plan while the design was at version 1.
	if err = st.AppendEvent(ctx, core.Event{TaskID: planned.ID, Kind: "spec.version_created", Payload: core.JSONPayload(map[string]any{"version": 1, "origin": core.PlanOriginOperator})}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: content(2), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, 2, 1); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"task_stale_context_pins", "task_stale_context"} {
		if _, err = st.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_id=?`, workspaceID); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err = st.migrateStaleContext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	pins, err := st.StaleContextPins(ctx, open.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []core.StaleContextPin{{Kind: core.StaleContextDecision, ID: decision.ID, Sources: []string{store.StaleSourceText}}, {Kind: core.StaleContextSystemDesign, ID: design.ID, Version: 1}}
	if !reflect.DeepEqual(pins, want) {
		t.Fatalf("replayed saved versions = %+v, want %+v", pins, want)
	}
	found, err := st.StaleContextForTasks(ctx, []string{open.ID, delivered.ID, planned.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, stale := found[open.ID]; !stale {
		t.Fatal("the open task lost the version change that followed its attachment")
	}
	// The replay keeps the version the attachment recorded, so the plan a
	// person attached before the confirmation accepts nothing later.
	if stale, ok := found[planned.ID]; !ok || len(stale.Changes) != 1 || stale.Changes[0].PinnedVersion != 1 || stale.Changes[0].CurrentVersion != 2 {
		t.Fatalf("the replayed plan attach = %+v %v, want version 1 to 2", stale, ok)
	}
	if _, stale := found[delivered.ID]; stale {
		t.Fatal("a task with a past delivery claim is stale after the replay")
	}
	if _, saved, err := st.StaleContextClaim(ctx, delivered.ID); err != nil || saved {
		t.Fatalf("the replay saved a claim difference: %v %v", saved, err)
	}
}
