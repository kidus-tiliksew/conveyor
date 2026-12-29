package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const requirementParentMigrationVersion = 216

// addRequirementParentColumns lets a test write through the current store on a
// schema from before migration 216. It adds the column of migration 217 too,
// because the store reads both. Each migration then finds its columns.
func addRequirementParentColumns(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, table := range []string{"requirements", "requirement_versions"} {
		if _, err := pool.Exec(t.Context(), `ALTER TABLE `+table+` ADD COLUMN parent_id text`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(t.Context(), `ALTER TABLE requirement_versions ADD COLUMN IF NOT EXISTS requirement_metadata jsonb`); err != nil {
		t.Fatal(err)
	}
}

// TestRequirementParentMigrationIntegration upgrades stored requirements to
// roots, keeps an older server's writes working, and proves the two database
// guards: the foreign key and the activity revision of a write that changes
// only the parent.
func TestRequirementParentMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, requirementParentMigrationVersion-1)
	workspaceID := "requirement-parent-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) error {
		_, err := st.pool.Exec(ctx, statement, args...)
		return err
	}
	insert := func(id string) {
		t.Helper()
		if err := exec(`INSERT INTO requirements(workspace_id,id,slug,title,current_version,statement_high_water_mark) VALUES($1,$2,$2,$2,NULL,1)`, workspaceID, id); err != nil {
			t.Fatal(err)
		}
		if err := exec(`INSERT INTO requirement_versions(workspace_id,requirement_id,version,content,statements_json,origin,confirmed,confirmed_by,confirmed_at)
			VALUES($1,$2,1,'# Old','[{"id":"REQ-1","statement":"Old."}]','operator',true,'user:old',now())`, workspaceID, id); err != nil {
			t.Fatal(err)
		}
		if err := exec(`UPDATE requirements SET current_version=1 WHERE workspace_id=$1 AND id=$2`, workspaceID, id); err != nil {
			t.Fatal(err)
		}
	}
	insert("req-old")
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, requirementParentMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	insert("req-older-server")
	// The store reads the column of the next migration too.
	if _, err := st.pool.Exec(ctx, `ALTER TABLE requirement_versions ADD COLUMN IF NOT EXISTS requirement_metadata jsonb`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"req-old", "req-older-server"} {
		requirement, err := st.GetRequirement(ctx, id)
		if err != nil || requirement.ParentID != "" || requirement.CurrentVersion != 1 {
			t.Fatalf("%s=%+v err=%v, want a root", id, requirement, err)
		}
		if version, err := st.GetRequirementVersion(ctx, id, 1); err != nil || version.ParentID != "" {
			t.Fatalf("%s v1=%+v err=%v, want a root", id, version, err)
		}
	}

	for _, table := range []string{"requirements", "requirement_versions"} {
		var refused *pgconn.PgError
		if err := exec(`UPDATE `+table+` SET parent_id='req-absent' WHERE workspace_id=$1`, workspaceID); !errors.As(err, &refused) || refused.Code != "23503" {
			t.Errorf("%s accepts a missing parent: %v", table, err)
		}
		revision := func() (n int64) {
			t.Helper()
			if err := st.pool.QueryRow(ctx, `SELECT COALESCE(SUM(revision),0) FROM (
				SELECT revision FROM workspace_activity_revision_pending WHERE counter_key=$1
				UNION ALL SELECT revision FROM workspace_activity_revisions WHERE workspace_id=$1) r`, workspaceID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := revision()
		id := "id"
		if table == "requirement_versions" {
			id = "requirement_id"
		}
		if err := exec(`UPDATE `+table+` SET parent_id='req-old' WHERE workspace_id=$1 AND `+id+`='req-older-server'`, workspaceID); err != nil {
			t.Fatal(err)
		}
		if after := revision(); after <= before {
			t.Errorf("%s: a write of only the parent left the activity revision at %d", table, after)
		}
	}
	if err := exec(`DELETE FROM requirements WHERE workspace_id=$1`, workspaceID); err != nil {
		t.Fatalf("a whole tree cannot be deleted together: %v", err)
	}
}
