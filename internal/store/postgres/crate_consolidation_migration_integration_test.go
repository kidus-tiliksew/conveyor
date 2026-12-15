package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// crateConsolidationMigration adds crates.consolidation_task_id and its
// workspace-scoped foreign key (req-crates AC-7.8).
const crateConsolidationMigration = 197

// TestCrateConsolidationMigrationIntegration upgrades a ledger from the
// version before the migration. A crate stored before it keeps every field
// and names no consolidation task, and a replay changes nothing. The foreign
// key refuses a task of another workspace, and deleting the linked task
// clears only the link, so the crate row and its workspace stay
// (component-persistence; req-crates AC-7.8).
func TestCrateConsolidationMigrationIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "crate_consolidation_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	base := store.WithActor(t.Context(), store.SystemActor())
	if err = migrateControlPlaneToVersion(base, pool, crateConsolidationMigration-1); err != nil {
		t.Fatalf("migrate to %d: %v", crateConsolidationMigration-1, err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(base, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	workspace, other := "consolidation-"+core.NewTaskID(), "consolidation-other-"+core.NewTaskID()
	crateID := store.NewCrateID()
	taskIn := map[string]string{}
	for _, ws := range []string{workspace, other} {
		exec(`INSERT INTO workspaces(id, name) VALUES ($1, $1)`, ws)
		exec(`INSERT INTO repos(workspace_id, name, url, default_base) VALUES ($1, 'conveyor', 'https://example.test/conveyor', 'main')`, ws)
		id := core.NewTaskID()
		taskIn[ws] = id
		exec(`INSERT INTO tasks
			(id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval,policy_version,plan_state)
			VALUES ($1,$2,'test','Legacy task','Legacy body.','','','conveyor','main',$3,'queued',$4,'',false,true,1,'not_required')`,
			id, ws, "conveyor/task-"+id, time.Now().UTC())
	}
	exec(`INSERT INTO crates (workspace_id, id, name, target_date, state, created_by, created_at, branch)
		VALUES ($1, $2, 'Before the upgrade', '2027-02-28', 'open', 'operator', $3, 'crate/legacy')`, workspace, crateID, time.Now().UTC())
	exec(`UPDATE tasks SET crate_id=$1 WHERE id=$2`, crateID, taskIn[workspace])

	st := newStore(pool)
	ctx := store.WithWorkspace(base, workspace)
	requireCrate := func(label string, link *string, members int) {
		t.Helper()
		record, err := st.GetCrate(ctx, crateID)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if record.Name != "Before the upgrade" || record.TargetDate == nil || *record.TargetDate != "2027-02-28" || record.Branch == nil || *record.Branch != "crate/legacy" ||
			record.State != store.CrateOpen || record.CreatedBy != "operator" || len(record.TaskIDs) != members {
			t.Fatalf("%s: crate = %+v", label, record)
		}
		if (record.ConsolidationTaskID == nil) != (link == nil) || (link != nil && *record.ConsolidationTaskID != *link) {
			t.Fatalf("%s: consolidation task = %v, want %v", label, record.ConsolidationTaskID, link)
		}
	}
	if err = migrateControlPlane(base, pool); err != nil {
		t.Fatal(err)
	}
	requireCrate("upgrade", nil, 1)
	if err = migrateControlPlane(base, pool); err != nil {
		t.Fatal(err)
	}
	requireCrate("replay", nil, 1)

	if _, err = pool.Exec(base, `UPDATE crates SET consolidation_task_id=$1 WHERE workspace_id=$2 AND id=$3`, taskIn[other], workspace, crateID); err == nil {
		t.Fatal("crates.consolidation_task_id accepted a task of another workspace")
	}
	if _, err = pool.Exec(base, `UPDATE crates SET consolidation_task_id='261118-ffffff' WHERE workspace_id=$1 AND id=$2`, workspace, crateID); err == nil {
		t.Fatal("crates.consolidation_task_id accepted a task that does not exist")
	}
	link := taskIn[workspace]
	if _, err = st.UpdateCrate(ctx, crateID, store.CratePatch{ConsolidationTaskIDSet: true, ConsolidationTaskID: &link}); err != nil {
		t.Fatal(err)
	}
	requireCrate("linked", &link, 1)
	exec(`DELETE FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace, link)
	requireCrate("linked task deleted", nil, 0)
}

// TestCrateConsolidationLinkWaitsForNoTaskLockIntegration holds the task row
// as a membership move does. The crate edit does not wait on it while it holds
// the crate: it retries, answers store.ErrRetryable, and changes nothing. Once
// the holder ends, the same edit links the task (component-crates invariant
// 40; req-crates AC-7.8).
func TestCrateConsolidationLinkWaitsForNoTaskLockIntegration(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	base := store.WithActor(t.Context(), store.SystemActor())
	if err = migrateControlPlane(base, pool); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	ctx, workspace, crateID, taskID := seedCrateRetargetLockMember(t, st, base)
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background()) //nolint:errcheck
	var locked string
	if err = holder.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace, taskID).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	patch := store.CratePatch{ConsolidationTaskIDSet: true, ConsolidationTaskID: &taskID}
	if _, err = st.UpdateCrate(ctx, crateID, patch); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("edit against a locked member err = %v, want store.ErrRetryable", err)
	}
	if err = holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if record, err := st.GetCrate(ctx, crateID); err != nil || record.ConsolidationTaskID != nil {
		t.Fatalf("crate after the refused edit = %+v err=%v", record, err)
	}
	linked, err := st.UpdateCrate(ctx, crateID, patch)
	if err != nil || linked.ConsolidationTaskID == nil || *linked.ConsolidationTaskID != taskID {
		t.Fatalf("edit after the holder ended = %+v err=%v", linked, err)
	}
}
