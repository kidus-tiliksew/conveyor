package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// usageTelemetryMigration adds the cache token counts, the cost marker, and
// the resolved model (req-usage-telemetry AC-2.4).
const usageTelemetryMigration = 199

// TestUsageTelemetryMigrationIntegration creates jobs and orders through the
// store on the schema before the migration, which the inserts must still
// admit, then upgrades. Existing rows read as zero counts, no resolved model,
// and no cost, except a historical nonzero cost, which stays known. A replay
// changes nothing, and the checks refuse a negative count
// (component-persistence; req-usage-telemetry AC-2.1, AC-2.3).
func TestUsageTelemetryMigrationIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "usage_telemetry_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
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
	if err = migrateControlPlaneToVersion(base, pool, usageTelemetryMigration-1); err != nil {
		t.Fatalf("migrate to %d: %v", usageTelemetryMigration-1, err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(base, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	workspace := "usage-" + core.NewTaskID()
	exec(`INSERT INTO workspaces(id, name) VALUES ($1, $1)`, workspace)
	exec(`INSERT INTO repos(workspace_id, name, url, default_base) VALUES ($1, 'conveyor', 'https://example.test/conveyor', 'main')`, workspace)
	// CreateTask reads today's task row. Migration 203's statements are safe
	// to replay, so the ledger stays at usageTelemetryMigration-1 and the upgrade applies it again.
	polish, err := migrationFiles.ReadFile("migrations/203_advisory_polish_fast_close.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(polish))

	st := newStore(pool)
	ctx := store.WithWorkspace(base, workspace)
	create := func(tokens int64) core.WorkOrder {
		t.Helper()
		task := core.Task{ID: core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		task.Branch = "conveyor/task-" + task.ID
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{ID: task.ID + "-implement-1", TaskID: task.ID, JobID: task.ID + "-implement-1", Stage: core.StageImplement, TokensIn: tokens}
		if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending, TokensIn: tokens}); err != nil {
			t.Fatalf("create a job before migration %d: %v", usageTelemetryMigration, err)
		}
		if err := storetest.CreateWorkOrder(ctx, st, order); err != nil {
			t.Fatalf("create an order before migration %d: %v", usageTelemetryMigration, err)
		}
		return order
	}
	plain, costed := create(17), create(23)
	exec(`UPDATE work_orders SET cost_usd=1.25 WHERE id=$1`, costed.ID)
	exec(`UPDATE jobs SET cost_usd=1.25 WHERE id=$1`, costed.JobID)

	requireLegacy := func(label string) {
		t.Helper()
		for _, want := range []struct {
			order  core.WorkOrder
			tokens int64
			cost   *float64
		}{{plain, 17, nil}, {costed, 23, floatRef(1.25)}} {
			got, err := st.GetWorkOrder(ctx, want.order.ID)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			if got.TokensIn != want.tokens || got.CacheReadTokens != 0 || got.CacheWriteTokens != 0 || got.ResolvedModel != "" || got.CostReported || !sameCost(got.KnownCostUSD(), want.cost) {
				t.Fatalf("%s: order = %+v", label, got)
			}
			job, ok, err := st.GetLatestJob(ctx, want.order.TaskID)
			if err != nil || !ok {
				t.Fatalf("%s: job ok=%t err=%v", label, ok, err)
			}
			if job.TokensIn != want.tokens || job.CacheReadTokens != 0 || job.CacheWriteTokens != 0 || !sameCost(job.CostUSD, want.cost) {
				t.Fatalf("%s: job = %+v", label, job)
			}
		}
	}
	for _, label := range []string{"upgrade", "replay"} {
		if err = migrateControlPlane(base, pool); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		requireLegacy(label)
	}

	stored, err := st.GetWorkOrder(ctx, plain.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.CacheReadTokens, stored.CacheWriteTokens, stored.CostReported, stored.ResolvedModel = 9, 4, true, "resolved-model"
	if err = storetest.UpdateWorkOrder(ctx, st, stored, taskops.WorkOrderMetadataCommand); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetWorkOrder(ctx, plain.ID)
	if err != nil || got.CacheReadTokens != 9 || got.CacheWriteTokens != 4 || !sameCost(got.KnownCostUSD(), floatRef(0)) || got.ResolvedModel != "resolved-model" {
		t.Fatalf("upgraded order = %+v err=%v", got, err)
	}
	for _, statement := range []string{
		`UPDATE work_orders SET cache_read_tokens=-1 WHERE id=$1`, `UPDATE work_orders SET cache_write_tokens=-1 WHERE id=$1`,
		`UPDATE jobs SET cache_read_tokens=-1 WHERE id=$1`, `UPDATE jobs SET cache_write_tokens=-1 WHERE id=$1`,
	} {
		if _, err := pool.Exec(base, statement, plain.ID); err == nil {
			t.Fatalf("accepted: %s", statement)
		}
	}
}

func floatRef(value float64) *float64 { return &value }

func sameCost(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
