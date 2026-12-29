package postgres

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const requirementMetadataMigrationVersion = 217

// TestRequirementMetadataMigrationIntegration upgrades a stored requirement to a
// legacy version without links, keeps an older server's writes working, and
// proves that a write of only the metadata advances the activity revision.
func TestRequirementMetadataMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, requirementMetadataMigrationVersion-1)
	workspaceID := "requirement-metadata-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	insert := func(id string) {
		t.Helper()
		exec(`INSERT INTO requirements(workspace_id,id,slug,title,current_version,statement_high_water_mark) VALUES($1,$2,$2,$2,NULL,1)`, workspaceID, id)
		exec(`INSERT INTO requirement_versions(workspace_id,requirement_id,version,content,statements_json,origin,confirmed,confirmed_by,confirmed_at)
			VALUES($1,$2,1,'# Old','[{"id":"REQ-1","statement":"Old."}]','operator',true,'user:old',now())`, workspaceID, id)
		exec(`UPDATE requirements SET current_version=1 WHERE workspace_id=$1 AND id=$2`, workspaceID, id)
	}
	insert("req-old")
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, requirementMetadataMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	insert("req-older-server")
	for _, id := range []string{"req-old", "req-older-server"} {
		version, err := st.GetRequirementVersion(ctx, id, 1)
		if err != nil || !version.RequirementMetadata.Equal(core.RequirementMetadata{Format: core.RequirementFormatLegacy}) {
			t.Fatalf("%s v1=%+v err=%v, want a legacy version without links", id, version, err)
		}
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
	exec(`UPDATE requirement_versions SET requirement_metadata='{"format":"legacy","related_requirement_ids":["req-old"]}' WHERE workspace_id=$1 AND requirement_id='req-older-server'`, workspaceID)
	if after := revision(); after <= before {
		t.Errorf("a write of only the metadata left the activity revision at %d", after)
	}
}
