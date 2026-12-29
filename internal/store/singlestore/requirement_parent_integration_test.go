package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestRequirementParentMigrationIntegration upgrades a stored requirement to a
// root from a startup that stopped between the two columns, and keeps an older
// server's writes working.
func TestRequirementParentMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	const workspaceID = "requirement-parent"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	insert := func(id string) {
		t.Helper()
		exec(`INSERT INTO requirements(workspace_id,id,slug,title,current_version,statement_high_water_mark) VALUES(?,?,?,?,1,1)`, workspaceID, id, id, id)
		exec(`INSERT INTO requirement_versions(workspace_id,requirement_id,version,content,statements_json,origin,confirmed,confirmed_by,confirmed_at)
			VALUES(?,?,1,'# Old','[{"id":"REQ-1","statement":"Old."}]','operator',true,'user:old',now())`, workspaceID, id)
	}
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, requirementParentMigrationVersion)
	exec(`ALTER TABLE requirement_versions DROP COLUMN parent_id`)
	insert("req-old")
	for range 2 {
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	insert("req-older-server")
	for _, id := range []string{"req-old", "req-older-server"} {
		requirement, err := st.GetRequirement(ctx, id)
		if err != nil || requirement.ParentID != "" || requirement.CurrentVersion != 1 {
			t.Fatalf("%s=%+v err=%v, want a root", id, requirement, err)
		}
		version, err := st.GetRequirementVersion(ctx, id, 1)
		if err != nil || version.ParentID != "" || len(version.Statements) != 1 || version.Origin != core.RequirementOriginOperator {
			t.Fatalf("%s v1=%+v err=%v, want an unchanged root", id, version, err)
		}
	}
}
