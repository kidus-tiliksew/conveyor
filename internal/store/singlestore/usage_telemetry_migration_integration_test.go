package singlestore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// TestUsageTelemetryMigrationIntegration drops the version-68 columns, creates
// a job and an order through the store on that older schema, and upgrades. The
// rows read as zero counts, no resolved model, and no cost, except a
// historical nonzero cost, which stays known. A rerun after an interrupted
// startup adds only what is missing and keeps stored figures
// (component-persistence invariant 36; req-usage-telemetry AC-2.1, AC-2.4).
func TestUsageTelemetryMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws := seedCrateIntegrationWorkspace(t, st, "usage-telemetry")
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	t.Cleanup(func() {
		if err := st.migrate(store.WithActor(context.Background(), store.SystemActor())); err != nil {
			t.Errorf("restore migration 0068: %v", err)
		}
	})
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, usageTelemetryMigrationVersion)
	for _, column := range usageTelemetryColumns {
		exec(`ALTER TABLE ` + column.table + ` DROP COLUMN ` + column.name)
	}
	create := func(tokens int64) core.WorkOrder {
		t.Helper()
		task := core.Task{ID: core.NewTaskID(), Workspace: ws, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		task.Branch = "conveyor/task-" + task.ID
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{ID: task.ID + "-implement-1", TaskID: task.ID, JobID: task.ID + "-implement-1", Stage: core.StageImplement, TokensIn: tokens}
		if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending, TokensIn: tokens}); err != nil {
			t.Fatalf("create a job before migration 0068: %v", err)
		}
		// The insert every order creation shares. The command around it also
		// reads the task's other orders with the current column list, which
		// no older schema serves.
		if err := st.taskTx(ctx, task.ID, func(tx *sql.Tx) error { return st.insertOrderTx(ctx, tx, orderDefaults(order), true) }); err != nil {
			t.Fatalf("create an order before migration 0068: %v", err)
		}
		return order
	}
	plain, costed := create(17), create(23)
	exec(`UPDATE work_orders SET cost_usd=1.25 WHERE id=?`, costed.ID)
	exec(`UPDATE jobs SET cost_usd=1.25 WHERE id=?`, costed.JobID)

	requireSchema := func(label string) {
		t.Helper()
		var ledger int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, usageTelemetryMigrationVersion).Scan(&ledger); err != nil || ledger != 1 {
			t.Fatalf("%s: ledger rows = %d err=%v, want 1", label, ledger, err)
		}
		for _, column := range usageTelemetryColumns {
			if exists, err := st.columnExists(ctx, column.table, column.name); err != nil || !exists {
				t.Fatalf("%s: %s.%s exists=%t err=%v", label, column.table, column.name, exists, err)
			}
		}
	}
	require := func(label string, order core.WorkOrder, want core.WorkOrder, cost float64, known bool) {
		t.Helper()
		got, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		stored := got.KnownCostUSD()
		if got.TokensIn != order.TokensIn || got.CacheReadTokens != want.CacheReadTokens || got.CacheWriteTokens != want.CacheWriteTokens || got.ResolvedModel != want.ResolvedModel ||
			(stored != nil) != known || (known && *stored != cost) {
			t.Fatalf("%s: order = %+v", label, got)
		}
		job, ok, err := st.GetLatestJob(ctx, order.TaskID)
		if err != nil || !ok || job.TokensIn != order.TokensIn || job.CacheReadTokens != 0 || job.CacheWriteTokens != 0 {
			t.Fatalf("%s: job = %+v ok=%t err=%v", label, job, ok, err)
		}
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	requireSchema("upgrade")
	require("upgrade", plain, core.WorkOrder{}, 0, false)
	require("upgrade", costed, core.WorkOrder{}, 1.25, true)

	stored, err := st.GetWorkOrder(ctx, plain.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := core.WorkOrder{CacheReadTokens: 9, CacheWriteTokens: 4, ResolvedModel: "resolved-model"}
	stored.CacheReadTokens, stored.CacheWriteTokens, stored.ResolvedModel, stored.CostReported = want.CacheReadTokens, want.CacheWriteTokens, want.ResolvedModel, true
	if err := storetest.UpdateWorkOrder(ctx, st, stored, taskops.WorkOrderMetadataCommand); err != nil {
		t.Fatal(err)
	}
	// An interrupted startup leaves some columns without the ledger row.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, usageTelemetryMigrationVersion)
	exec(`ALTER TABLE jobs DROP COLUMN cache_write_tokens`)
	if err := st.migrate(ctx); err != nil {
		t.Fatalf("a second run of the step: %v", err)
	}
	requireSchema("rerun")
	require("rerun", plain, want, 0, true)
	require("rerun", costed, core.WorkOrder{}, 1.25, true)
}
