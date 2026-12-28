package postgres

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const decisionMetadataMigrationVersion = 215

// legacyDecisionRows holds one decision for every status and origin that an
// earlier release could store, as an earlier server inserts it.
const legacyDecisionRows = `INSERT INTO decisions(workspace_id,id,statement,context,alternatives_rejected,status,origin,origin_session_id,origin_task_id,supersedes,confirmed_by,confirmed_at,dismissed_by,dismissed_at,superseded_by,created_at) VALUES
	($1,'DEC-1','First.','C1.','A1.','confirmed','operator',NULL,NULL,NULL,'user:one','2026-01-02T03:04:05.123456Z',NULL,NULL,NULL,'2026-01-01T00:00:00Z'),
	($1,'DEC-2','Second.','C2.','A2.','confirmed','planning_session','session-1',NULL,'DEC-1','user:two','2026-02-02T03:04:05Z',NULL,NULL,NULL,'2026-02-01T00:00:00Z'),
	($1,'DEC-3','Third.','C3.','A3.','proposed','implementation_deliberation',NULL,'task-1','DEC-2',NULL,NULL,NULL,NULL,NULL,'2026-03-01T00:00:00Z'),
	($1,'DEC-4','Fourth.','C4.','A4.','dismissed','operator',NULL,NULL,NULL,NULL,NULL,'user:three','2026-04-02T00:00:00Z',NULL,'2026-04-01T00:00:00Z')`

// TestDecisionMetadataMigrationIntegration upgrades stored decisions of every
// status and origin. Nothing stored changes, a confirmed decision stays active
// and human-owned, and an older server can still write during the upgrade.
func TestDecisionMetadataMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, decisionMetadataMigrationVersion-1)
	workspaceID := "decision-metadata-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) error {
		_, err := st.pool.Exec(ctx, statement, args...)
		return err
	}
	if err := exec(legacyDecisionRows, workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := exec(`UPDATE decisions SET status='superseded',superseded_by='DEC-2' WHERE workspace_id=$1 AND id='DEC-1'`, workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO decision_sequences(workspace_id,high_water_mark) VALUES($1,4)`, workspaceID); err != nil {
		t.Fatal(err)
	}
	const old = `SELECT workspace_id,id,statement,context,alternatives_rejected,status,origin,origin_session_id,origin_task_id,supersedes,confirmed_by,confirmed_at,dismissed_by,dismissed_at,superseded_by,created_at FROM decisions ORDER BY id`
	before := rowsAsJSON(t, ctx, st.pool, old)
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, decisionMetadataMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	if after := rowsAsJSON(t, ctx, st.pool, old); !slices.Equal(after, before) {
		t.Fatalf("the migration changed stored decisions:\nbefore=%v\nafter=%v", before, after)
	}
	want := map[string]core.DecisionLifecycle{"DEC-1": core.DecisionLapsed, "DEC-2": core.DecisionActive, "DEC-3": core.DecisionPending, "DEC-4": core.DecisionLapsed}
	for id, lifecycle := range want {
		got, err := st.GetDecision(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var stored string
		if err = st.pool.QueryRow(ctx, `SELECT lifecycle FROM decisions WHERE workspace_id=$1 AND id=$2`, workspaceID, id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if got.Lifecycle != lifecycle || stored != string(lifecycle) || got.AuthorKind != core.DecisionHuman || got.OwnerKind != core.DecisionHuman ||
			got.Kind != core.DecisionStandard || got.Summary != got.Statement || got.RequirementIDs != nil || got.Governs != nil {
			t.Fatalf("%s after the upgrade=%+v stored lifecycle=%s", id, got, stored)
		}
	}

	// An older server knows none of the new columns.
	if err := exec(strings.NewReplacer("DEC-1", "DEC-11", "DEC-2", "DEC-12", "DEC-3", "DEC-13", "DEC-4", "DEC-14").Replace(legacyDecisionRows), workspaceID); err != nil {
		t.Fatalf("an older insert failed after the upgrade: %v", err)
	}
	if err := exec(`UPDATE decisions SET status='confirmed',confirmed_by='user:old',confirmed_at=now() WHERE workspace_id=$1 AND id='DEC-13'`, workspaceID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetDecision(ctx, "DEC-13"); err != nil || !got.IsActive() || got.Lifecycle != core.DecisionActive {
		t.Fatalf("an older confirmation reads as %+v err=%v", got, err)
	}

	for name, change := range map[string]string{
		"decisions_kind_check":      `kind='major'`,
		"decisions_links_check":     `governs='{}'`,
		"decisions_ownership_check": `owner_kind='factory'`,
	} {
		var refused *pgconn.PgError
		if err := exec(`UPDATE decisions SET `+change+` WHERE workspace_id=$1 AND id='DEC-2'`, workspaceID); !errors.As(err, &refused) || refused.ConstraintName != name {
			t.Errorf("%s: error=%v", name, err)
		}
	}
	for _, kind := range []string{store.DecisionAdoptedEvent, store.DecisionActivatedEvent, store.DecisionLapsedEvent, "decision.confirmed", "workspace.member_recovery_link_sent"} {
		if err := exec(`INSERT INTO events(workspace_id,kind,actor_id,actor_role,payload_json,at) VALUES($1,$2,'system','system','{}',now())`, workspaceID, kind); err != nil {
			t.Errorf("the event rule refuses %s: %v", kind, err)
		}
	}
}
