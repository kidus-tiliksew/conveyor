package singlestore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestCrateMigrationIntegration replays migration 0045 and its column hook
// over a task stored at the previous ledger version, when tasks had no
// crate_id column (feature-crates CR-1; component-crates). The column
// arrives NULL with no backfill, so the task reads with no crate and keeps
// every other field. A restart after the column add, before the ledger row,
// adds nothing twice, and the task can then join a crate through the store.
func TestCrateMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	base := store.WithActor(t.Context(), store.SystemActor())
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(base, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	crateColumn := func() bool {
		t.Helper()
		exists, err := st.columnExists(base, "tasks", "crate_id")
		if err != nil {
			t.Fatal(err)
		}
		return exists
	}
	ledgerRows := func() int {
		t.Helper()
		var rows int
		if err := st.db.QueryRowContext(base, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, crateMigrationVersion).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if !crateColumn() || ledgerRows() != 1 {
		t.Fatal("a fresh schema lacks tasks.crate_id or its ledger row")
	}

	// The previous ledger version: neither table nor column exists. The
	// cleanup is registered first, so a failed drop still restores the schema.
	t.Cleanup(func() {
		if err := st.migrate(store.WithActor(context.Background(), store.SystemActor())); err != nil {
			t.Errorf("restore migration 0045: %v", err)
		}
	})
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateMigrationVersion)
	// Migration 0058 adds crates.branch. The replay recreates crates without
	// it, so drop its ledger row too and the replay adds the column again.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateBranchMigrationVersion)
	// Migration 0067 adds crates.consolidation_task_id in the same way.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateConsolidationMigrationVersion)
	// Migration 0047's key covers crate_id. Drop the key and its ledger row
	// first, so the replay adds the column and then the key again.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateMemberKeyMigrationVersion)
	exec(`ALTER TABLE tasks DROP KEY ` + crateMemberKey.name)
	exec(`ALTER TABLE tasks DROP COLUMN crate_id`)
	exec(`DROP TABLE IF EXISTS crate_requirements`)
	exec(`DROP TABLE IF EXISTS crates`)
	workspace := "crate-migration-" + core.NewTaskID()
	exec(`INSERT INTO workspaces(id, name) VALUES(?, ?)`, workspace, workspace)
	legacyID := core.NewTaskID()
	exec(`INSERT INTO tasks
		(id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval,policy_version,plan_state)
		VALUES(?,?,'test','Legacy task','Legacy body.','','','conveyor','main',?,'queued',?,'',false,true,1,'not_required')`,
		legacyID, workspace, "conveyor/task-"+legacyID, time.Now().UTC())

	ctx := store.WithWorkspace(base, workspace)
	assertLegacy := func(label string) {
		t.Helper()
		if !crateColumn() || ledgerRows() != 1 {
			t.Fatalf("%s: crate column present=%t ledger rows=%d", label, crateColumn(), ledgerRows())
		}
		task, err := st.GetTask(ctx, legacyID)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if task.Title != "Legacy task" || task.State != core.TaskQueued || task.PlanState != core.PlanNotRequired || !task.MergeApproval {
			t.Fatalf("%s: legacy task = %+v", label, task)
		}
	}
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertLegacy("upgrade")
	if task, err := st.GetTask(ctx, legacyID); err != nil || task.Crate != nil {
		t.Fatalf("legacy task crate = %+v err=%v, want none", task.Crate, err)
	}
	// A restart after the column add but before the ledger row adds nothing.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateMigrationVersion)
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertLegacy("restart after the column add")
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertLegacy("replay")

	date := "2027-02-28"
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "After the upgrade", TargetDate: &date})
	if err != nil {
		t.Fatal(err)
	}
	joined, err := st.SetTaskCrate(ctx, legacyID, crate.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if joined.TaskCrateID() != crate.ID {
		t.Fatalf("joined task crate = %+v", joined.Crate)
	}
	listed, err := st.ListTasksFiltered(ctx, store.TaskFilter{Crate: crate.ID})
	if err != nil || len(listed) != 1 || listed[0].TaskCrateID() != crate.ID {
		t.Fatalf("crate filter after migration = %+v err=%v", listed, err)
	}
	record, err := st.GetCrate(ctx, crate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.TargetDate == nil || *record.TargetDate != date || len(record.TaskIDs) != 1 || record.TaskIDs[0] != legacyID {
		t.Fatalf("crate after migration = %+v", record)
	}
}

// TestCrateBranchMigrationIntegration replays the version-58 Go step that
// adds crates.branch. SingleStore DDL commits implicitly and has no ADD
// COLUMN IF NOT EXISTS, so the step checks information_schema and a rerun
// after an interrupted startup adds nothing (req-crates AC-7.1; DEC-155(7);
// component-crates invariants 40 and 41).
func TestCrateBranchMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	// An interrupted startup leaves the column without its ledger row, so
	// the next startup runs the migration file and its Go step again.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateBranchMigrationVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatalf("a second run of the step: %v", err)
	}
	var ledger int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, crateBranchMigrationVersion).Scan(&ledger); err != nil || ledger != 1 {
		t.Fatalf("ledger rows for %d = %d err=%v, want 1", crateBranchMigrationVersion, ledger, err)
	}
	var columns int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='crates' AND column_name='branch'`).Scan(&columns); err != nil || columns != 1 {
		t.Fatalf("crates.branch count=%d err=%v, want 1", columns, err)
	}
}

// TestCrateConsolidationMigrationIntegration replays the version-67 Go step
// that adds crates.consolidation_task_id over a crate stored before it. The
// column arrives NULL, the crate keeps every field, and a rerun after an
// interrupted startup adds nothing and keeps a stored link (req-crates
// AC-7.8; component-crates; component-persistence).
func TestCrateConsolidationMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws := seedCrateIntegrationWorkspace(t, st, "crate-consolidation")
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	t.Cleanup(func() {
		if err := st.migrate(store.WithActor(context.Background(), store.SystemActor())); err != nil {
			t.Errorf("restore migration 0067: %v", err)
		}
	})
	branch := "crate/legacy"
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Before the upgrade", Branch: &branch})
	if err != nil {
		t.Fatal(err)
	}
	member := newCrateIntegrationTask(ws, crate.ID, "")
	if err := st.CreateTask(ctx, member); err != nil {
		t.Fatal(err)
	}
	requireCrate := func(label, link string) {
		t.Helper()
		var ledger, columns int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, crateConsolidationMigrationVersion).Scan(&ledger); err != nil || ledger != 1 {
			t.Fatalf("%s: ledger rows = %d err=%v, want 1", label, ledger, err)
		}
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='crates' AND column_name='consolidation_task_id'`).Scan(&columns); err != nil || columns != 1 {
			t.Fatalf("%s: column count = %d err=%v, want 1", label, columns, err)
		}
		record, err := st.GetCrate(ctx, crate.ID)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		got := ""
		if record.ConsolidationTaskID != nil {
			got = *record.ConsolidationTaskID
		}
		if got != link || record.Name != "Before the upgrade" || record.Branch == nil || *record.Branch != branch || !slices.Equal(record.TaskIDs, []string{member.ID}) {
			t.Fatalf("%s: crate = %+v, want link %q", label, record, link)
		}
	}
	requireCrate("fresh schema", "")
	// The previous ledger version has neither the column nor the row.
	exec(`ALTER TABLE crates DROP COLUMN consolidation_task_id`)
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateConsolidationMigrationVersion)
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	requireCrate("upgrade", "")
	if _, err := st.UpdateCrate(ctx, crate.ID, store.CratePatch{ConsolidationTaskIDSet: true, ConsolidationTaskID: &member.ID}); err != nil {
		t.Fatal(err)
	}
	// An interrupted startup leaves the column without its ledger row.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, crateConsolidationMigrationVersion)
	if err := st.migrate(ctx); err != nil {
		t.Fatalf("a second run of the step: %v", err)
	}
	requireCrate("rerun", member.ID)
}

func awaitCrateBlockedQuery(t *testing.T, ctx context.Context, st *Store, fragments ...string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	pattern := "%" + strings.Join(fragments, "%") + "%"
	for {
		var n int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.MV_BLOCKED_QUERIES WHERE QUERY_TEXT LIKE ?`, pattern).Scan(&n); err != nil {
			t.Fatalf("read blocked queries: %v", err)
		}
		if n > 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no blocked statement matching %q: %v", pattern, ctx.Err())
		case <-ticker.C:
		}
	}
}

func seedCrateIntegrationWorkspace(t *testing.T, st *Store, prefix string) (context.Context, string) {
	t.Helper()
	ws := prefix + "-" + core.NewTaskID()
	base := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "operator", Role: core.ActorHuman}), ws)
	ctx, cancel := context.WithTimeout(base, 30*time.Second)
	t.Cleanup(cancel)
	if _, err := st.CreateWorkspace(ctx, ws, ws, &config.Config{
		Workspace: ws,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}); err != nil {
		t.Fatal(err)
	}
	return ctx, ws
}

func newCrateIntegrationTask(ws, crateID, parentID string) core.Task {
	id := core.NewTaskID()
	var crate *core.TaskCrate
	if crateID != "" {
		crate = &core.TaskCrate{ID: crateID}
	}
	return core.Task{
		ID: id, Workspace: ws, Repo: "conveyor", Title: "Crate task " + id,
		Body: "Task body.", State: core.TaskRunning, NextStage: core.StageImplement,
		CreatedAt: time.Now().UTC(), BaseBranch: "main", Branch: "conveyor/task-" + id,
		ParentTaskID: parentID, Crate: crate,
	}
}

// TestCrateUpdateBranchRequirementLockOrderIntegration verifies that
// UpdateCrate with both a branch change and a requirement patch takes sorted
// member operation and row locks before validateTaskContextTx locks
// requirements, avoiding a lock-order cycle with UpdateTaskContext.
func TestCrateUpdateBranchRequirementLockOrderIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws := seedCrateIntegrationWorkspace(t, st, "crate-lock-order")
	reqID := "req-" + core.NewTaskID()
	if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: reqID, Title: "Lock order"}, core.RequirementVersion{
		Content: "# Lock order", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep task before requirement."}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmRequirementVersion(ctx, reqID, 1); err != nil {
		t.Fatal(err)
	}
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Lock order"})
	if err != nil {
		t.Fatal(err)
	}
	parent := newCrateIntegrationTask(ws, crate.ID, "")
	if err := st.CreateTask(ctx, parent); err != nil {
		t.Fatal(err)
	}
	child := newCrateIntegrationTask(ws, crate.ID, parent.ID)
	if err := st.CreateTask(ctx, child); err != nil {
		t.Fatal(err)
	}

	holderTx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holderTx.Rollback() //nolint:errcheck
	if err := st.lockTaskOperation(ctx, holderTx, ws, parent.ID); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := holderTx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, parent.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}

	branch := "feature/lock-order"
	type outcome struct {
		crate store.Crate
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		updated, err := st.UpdateCrate(ctx, crate.ID, store.CratePatch{
			BranchSet:      true,
			Branch:         &branch,
			RequirementIDs: &[]string{reqID},
			RepoBases:      map[string]string{"conveyor": "main"},
		})
		done <- outcome{updated, err}
	}()

	awaitCrateBlockedQuery(t, ctx, st, "conveyor_locks", lockRowKey("task-operation:"+ws+":"+parent.ID))
	select {
	case o := <-done:
		t.Fatalf("UpdateCrate finished while task operation lock was held: %+v", o)
	default:
	}

	// Simulate UpdateTaskContext's final lock step while UpdateCrate waits on
	// the member operation lock. Because UpdateCrate has not locked
	// requirements yet, this cannot deadlock.
	if _, err := validateTaskContextTx(ctx, holderTx, ws, store.TaskContextInput{RequirementIDs: []string{reqID}}); err != nil {
		t.Fatal(err)
	}
	if err := holderTx.Commit(); err != nil {
		t.Fatal(err)
	}

	o := <-done
	if o.err != nil {
		t.Fatalf("UpdateCrate: %v", o.err)
	}
	if o.crate.Branch == nil || *o.crate.Branch != branch || !slices.Equal(o.crate.RequirementIDs, []string{reqID}) {
		t.Fatalf("updated crate = %+v, want branch %q and requirements [%s]", o.crate, branch, reqID)
	}
	for _, id := range []string{parent.ID, child.ID} {
		got, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.BaseBranch != branch {
			t.Fatalf("task %s base_branch=%q, want %q", id, got.BaseBranch, branch)
		}
	}
}

// TestCrateMembershipClaimWitnessDischargeIntegration verifies that every
// membership claim writer discharges any previous visibility witness before
// overwriting the claim holder, preserves sorted crate-ID lock order, and
// lets a subsequent UpdateCrate see all earlier members across partitions.
func TestCrateMembershipClaimWitnessDischargeIntegration(t *testing.T) {
	st := integrationStore(t)

	checkWriters := func(t *testing.T, intake bool) {
		ctx, ws := seedCrateIntegrationWorkspace(t, st, "crate-witness")
		crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Move witness"})
		if err != nil {
			t.Fatal(err)
		}
		taskA := newCrateIntegrationTask(ws, "", "")
		taskB := newCrateIntegrationTask(ws, "", "")
		if err := st.CreateTask(ctx, taskA); err != nil {
			t.Fatal(err)
		}
		if intake {
			taskB.Crate = &core.TaskCrate{ID: crate.ID}
		} else {
			if err := st.CreateTask(ctx, taskB); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.SetTaskCrate(ctx, taskA.ID, crate.ID, nil); err != nil {
			t.Fatal(err)
		}
		if got := claimHolder(t, st, crateMemberClaimKey(ws, crate.ID)); got != taskA.ID+":"+crateMemberJoined {
			t.Fatalf("claim holder after A = %q", got)
		}
		// Stand in for A's committed crate_id not yet visible across partitions.
		if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET crate_id=NULL WHERE workspace_id=? AND id=?`, ws, taskA.ID); err != nil {
			t.Fatal(err)
		}

		waitCtx, obs := observeClaimedRecordWait(ctx)
		done := make(chan error, 1)
		go func() {
			if intake {
				done <- st.CreateTask(waitCtx, taskB)
				return
			}
			_, err := st.SetTaskCrate(waitCtx, taskB.ID, crate.ID, nil)
			done <- err
		}()
		awaitClaimWait(t, obs)
		select {
		case err := <-done:
			t.Fatalf("second writer returned before A's membership became visible: %v", err)
		default:
		}

		if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET crate_id=? WHERE workspace_id=? AND id=?`, crate.ID, ws, taskA.ID); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("second membership write: %v", err)
		}
		if got := claimHolder(t, st, crateMemberClaimKey(ws, crate.ID)); got != taskB.ID+":"+crateMemberJoined {
			t.Fatalf("claim holder after B = %q", got)
		}

		branch := "feature/witness-move"
		if _, err := st.UpdateCrate(ctx, crate.ID, store.CratePatch{
			BranchSet: true,
			Branch:    &branch,
			RepoBases: map[string]string{"conveyor": "main"},
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{taskA.ID, taskB.ID} {
			got, err := st.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.BaseBranch != branch {
				t.Fatalf("task %s base_branch=%q, want %q", id, got.BaseBranch, branch)
			}
		}
	}
	t.Run("join waits for prior join", func(t *testing.T) { checkWriters(t, false) })
	t.Run("intake waits for prior join", func(t *testing.T) { checkWriters(t, true) })

	t.Run("moveTaskCrate across crates preserves sorted order and discharges leave witness", func(t *testing.T) {
		ctx, ws := seedCrateIntegrationWorkspace(t, st, "crate-witness-sorted")
		c1, err := st.CreateCrate(ctx, store.CrateInput{Name: "Crate one"})
		if err != nil {
			t.Fatal(err)
		}
		c2, err := st.CreateCrate(ctx, store.CrateInput{Name: "Crate two"})
		if err != nil {
			t.Fatal(err)
		}
		lowID, highID := c1.ID, c2.ID
		if lowID > highID {
			lowID, highID = highID, lowID
		}
		taskA := newCrateIntegrationTask(ws, highID, "")
		taskB := newCrateIntegrationTask(ws, highID, "")
		if err := st.CreateTask(ctx, taskB); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateTask(ctx, taskA); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClearTaskCrate(ctx, taskA.ID); err != nil {
			t.Fatal(err)
		}
		if got := claimHolder(t, st, crateMemberClaimKey(ws, highID)); got != taskA.ID+":"+crateMemberLeft {
			t.Fatalf("claim holder after A leave = %q", got)
		}
		// Stand in for A's leave not yet visible on tasks.
		if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET crate_id=? WHERE workspace_id=? AND id=?`, highID, ws, taskA.ID); err != nil {
			t.Fatal(err)
		}

		holderTx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer holderTx.Rollback() //nolint:errcheck
		if _, err := claimKey(ctx, holderTx, crateMemberClaimKey(ws, lowID)); err != nil {
			t.Fatal(err)
		}

		waitCtx, obs := observeClaimedRecordWait(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := st.SetTaskCrate(waitCtx, taskB.ID, lowID, nil)
			done <- err
		}()
		// Moving from highID -> lowID must still claim lowID first.
		awaitCrateBlockedQuery(t, ctx, st, "conveyor_locks", lockRowKey(crateMemberClaimKey(ws, lowID)))
		if _, err := claimKey(ctx, holderTx, crateMemberClaimKey(ws, highID)); err != nil {
			t.Fatal(err)
		}
		if err := holderTx.Commit(); err != nil {
			t.Fatal(err)
		}

		awaitClaimWait(t, obs)
		select {
		case err := <-done:
			t.Fatalf("SetTaskCrate returned before A's leave witness became visible: %v", err)
		default:
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET crate_id=NULL WHERE workspace_id=? AND id=?`, ws, taskA.ID); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("SetTaskCrate across crates: %v", err)
		}
		if got := claimHolder(t, st, crateMemberClaimKey(ws, lowID)); got != taskB.ID+":"+crateMemberJoined {
			t.Fatalf("low crate claim holder = %q", got)
		}
		if got := claimHolder(t, st, crateMemberClaimKey(ws, highID)); got != taskB.ID+":"+crateMemberLeft {
			t.Fatalf("high crate claim holder = %q", got)
		}
	})

	t.Run("witness timeout refuses overwrite with ErrRetryable", func(t *testing.T) {
		shortClaimWait(t)
		ctx, ws := seedCrateIntegrationWorkspace(t, st, "crate-witness-timeout")
		crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Witness timeout"})
		if err != nil {
			t.Fatal(err)
		}
		missing := "missing-task:" + crateMemberJoined
		nameClaim(t, st, ctx, crateMemberClaimKey(ws, crate.ID), missing)

		taskB := newCrateIntegrationTask(ws, "", "")
		if err := st.CreateTask(ctx, taskB); err != nil {
			t.Fatal(err)
		}
		if _, err := st.SetTaskCrate(ctx, taskB.ID, crate.ID, nil); !errors.Is(err, store.ErrRetryable) {
			t.Fatalf("SetTaskCrate with unseen witness = %v, want ErrRetryable", err)
		}
		if got, err := st.GetTask(ctx, taskB.ID); err != nil || got.TaskCrateID() != "" {
			t.Fatalf("task B after timed-out join = %+v err=%v, want no crate", got.Crate, err)
		}

		taskC := newCrateIntegrationTask(ws, crate.ID, "")
		if err := st.CreateTask(ctx, taskC); !errors.Is(err, store.ErrRetryable) {
			t.Fatalf("CreateTask with unseen witness = %v, want ErrRetryable", err)
		}
		if _, err := st.GetTask(ctx, taskC.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetTask for timed-out task C = %v, want ErrNotFound", err)
		}
		if got := claimHolder(t, st, crateMemberClaimKey(ws, crate.ID)); got != missing {
			t.Fatalf("claim holder = %q, want %q unchanged", got, missing)
		}
	})
}
