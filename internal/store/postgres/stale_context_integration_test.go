package postgres

import (
	"context"
	"errors"
	"io/fs"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestStaleContextPolicyKindDelta proves that the stale-context migration adds
// its one event kind to the rule before it and keeps every other kind.
func TestStaleContextPolicyKindDelta(t *testing.T) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	var previous, current string
	for _, name := range names {
		text, err := fs.ReadFile(migrationFiles, name)
		if err != nil {
			t.Fatal(err)
		}
		found := eventsScopeCheck.FindSubmatch(text)
		if strings.HasSuffix(name, "_stale_context.sql") {
			if found == nil {
				t.Fatalf("%s does not replace the event rule", name)
			}
			current = string(found[1])
			break
		}
		if found != nil {
			previous = string(found[1])
		}
	}
	const last = "'environment.proposed','environment.proposal_approved','environment.proposal_rejected'"
	if want := strings.Replace(previous, last, last+",\n    '"+store.StaleContextPolicyChangedEvent+"'", 1); previous == "" || current != want {
		t.Fatal("the migration changes more of the event rule than the one kind")
	}
}

// TestStaleContextBackfillIntegration replays recorded events into empty
// stale-context tables, as the upgrade does, and twice, as a repeated start
// does. A document keeps the version its attachment recorded, a task with a
// past delivery claim ends detection without a saved difference, and a cited
// decision takes the one in effect at the replay.
func TestStaleContextBackfillIntegration(t *testing.T) {
	st := conformanceStore(t)
	workspaceID := "stale-backfill-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "stale-backfill-design", Title: "Backfill", Category: "Component design"},
		core.SystemDesignVersion{Content: staleBackfillDesign(1), Origin: core.SystemDesignOriginOperator})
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
	open := isolationTask(workspaceID, "stale-backfill-open-"+core.NewTaskID())
	open.State, open.Body = core.TaskQueued, "Cites "+decision.ID+"."
	delivered := isolationTask(workspaceID, "stale-backfill-claimed-"+core.NewTaskID())
	delivered.State = core.TaskQueued
	planned := isolationTask(workspaceID, "stale-backfill-planned-"+core.NewTaskID())
	planned.State = core.TaskQueued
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
	if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: staleBackfillDesign(2), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, 2, 1); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"task_stale_context_pins", "task_stale_context"} {
		if _, err = st.pool.Exec(ctx, `DELETE FROM `+table+` WHERE workspace_id=$1`, workspaceID); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err = backfillInTx(ctx, st); err != nil {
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

func staleBackfillDesign(version int) string {
	return "# Backfill v" + string(rune('0'+version)) + "\n\n```conveyor:governs\n- repo: stale-backfill-elsewhere\n  paths:\n    - stale/**\n```\n"
}

func backfillInTx(ctx context.Context, st *Store) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = backfillStaleContext(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TestStaleContextClaimRecheckIntegration forces a confirmation between the
// claim's early check and its design repin, under both policies.
func TestStaleContextClaimRecheckIntegration(t *testing.T) {
	st := conformanceStore(t)
	workspaceID := "stale-recheck-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	setHook := func(fn func()) {
		if fn == nil {
			staleClaimAdmittedHook = nil
			return
		}
		staleClaimAdmittedHook = func(context.Context, core.WorkOrder) { fn() }
	}
	staleRecheckCase(t, ctx, st, core.StaleContextBlock, "block", "repo", setHook)
	staleRecheckCase(t, ctx, st, core.StaleContextWarn, "warn", "repo", setHook)
}

// staleRecheckCase claims an implement order while a confirmation commits
// between the claim's early stale-context check and the step that moves the
// task's design versions. Under block the claim is refused and changes
// nothing. Under warn the claim goes ahead and saves the version it took.
func staleRecheckCase(t *testing.T, ctx context.Context, st staleRecheckStore, policy core.StaleContextPolicy, name, repo string, setHook func(func())) {
	t.Helper()
	designID := "stale-recheck-" + name
	content := func(version int) string {
		return "# Recheck v" + strconv.Itoa(version) + "\n\n```conveyor:governs\n- repo: stale-recheck-elsewhere\n  paths:\n    - recheck/**\n```\n"
	}
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: designID, Title: designID, Category: "Component design"}, core.SystemDesignVersion{Content: content(1), Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version, 0); err != nil {
		t.Fatal(err)
	}
	workspaceID, _ := store.WorkspaceFromContext(ctx)
	taskID := "stale-recheck-" + name + "-" + core.NewTaskID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	task := core.Task{ID: taskID, Workspace: workspaceID, Source: "test", Title: taskID, Repo: repo, BaseBranch: "main", Branch: "conveyor/" + taskID, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: now}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err = st.UpdateTaskContext(ctx, taskID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{designID}}}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: taskID + "-implement-1", TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: taskID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	if _, err = storetest.CreateStageWorkOrder(ctx, st, job, order); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: designID, Content: content(2), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SetStaleContextPolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	fired := false
	setHook(func() {
		if fired {
			return
		}
		fired = true
		if _, _, confirmErr := st.ConfirmSystemDesignVersion(ctx, designID, 2, 1); confirmErr != nil {
			t.Errorf("confirm between the claim's reads: %v", confirmErr)
		}
	})
	defer setHook(nil)
	claimed, claimErr := storetest.ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "run:recheck", SessionID: "recheck-" + taskID, ClientToken: "recheck-token-" + taskID, Lease: time.Hour, ExecutionTimeout: time.Hour})
	if !fired {
		t.Fatal("the confirmation never ran between the claim's reads")
	}
	record, saved, err := st.StaleContextClaim(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetWorkOrder(ctx, order.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := core.StaleContextChange{Kind: core.StaleContextSystemDesign, ID: designID, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}
	if policy == core.StaleContextBlock {
		var refusal *core.Refusal
		if !errors.As(claimErr, &refusal) || refusal.Code != core.StaleContextRefusalCode {
			t.Fatalf("block claim after a confirmation = %v, want %s", claimErr, core.StaleContextRefusalCode)
		}
		if saved || stored.State != core.WorkOrderQueued || stored.AttemptID != "" {
			t.Fatalf("a refused claim saved %v or changed the order: %+v", saved, stored)
		}
		found, err := st.StaleContextForTasks(ctx, []string{taskID})
		if err != nil {
			t.Fatal(err)
		}
		if stale, ok := found[taskID]; !ok || len(stale.Changes) != 1 || stale.Changes[0] != want {
			t.Fatalf("stale context after the refused claim = %+v %v", stale, ok)
		}
		return
	}
	if claimErr != nil {
		t.Fatalf("warn claim after a confirmation: %v", claimErr)
	}
	if !saved || record.AttemptID != claimed.AttemptID || len(record.Changes) != 1 || record.Changes[0] != want {
		t.Fatalf("warn claim saved %+v %v, want the version it took", record, saved)
	}
	governance, err := store.GovernanceForTask(ctx, st, taskID, repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, delivered := range governance.Designs {
		if delivered.ID == designID && delivered.Version != 2 {
			t.Fatalf("the claim delivered %s v%d, want v2", designID, delivered.Version)
		}
	}
}

type staleRecheckStore interface {
	store.Store
}
