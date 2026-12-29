package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestRequirementMetadataMigrationIntegration upgrades a stored requirement to a
// legacy version without links, repeats the startup, and keeps an older server's
// writes working.
func TestRequirementMetadataMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	const workspaceID = "requirement-metadata"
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
	restart := func() {
		t.Helper()
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, requirementMetadataMigrationVersion)
	exec(`ALTER TABLE requirement_versions DROP COLUMN requirement_metadata`)
	insert("req-old")
	restart()
	// A startup that stopped after the column and before the ledger row runs the
	// step again.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, requirementMetadataMigrationVersion)
	restart()
	restart()
	insert("req-older-server")
	for _, id := range []string{"req-old", "req-older-server"} {
		version, err := st.GetRequirementVersion(ctx, id, 1)
		if err != nil || !version.RequirementMetadata.Equal(core.RequirementMetadata{Format: core.RequirementFormatLegacy}) || len(version.Statements) != 1 {
			t.Fatalf("%s v1=%+v err=%v, want an unchanged legacy version", id, version, err)
		}
	}
}
