package singlestore

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestDecisionMetadataMigrationIntegration upgrades stored decisions of every
// status and origin from a startup that stopped between two columns. Nothing
// stored changes, a confirmed decision stays active and human-owned, and a
// repeated startup changes nothing.
func TestDecisionMetadataMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	const workspaceID = "decision-metadata"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// Leave the first columns in place, as an interrupted startup does.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, decisionMetadataMigrationVersion)
	exec(`ALTER TABLE decisions DROP INDEX decisions_origin_task_lifecycle_idx`)
	for i := len(decisionMetadataColumns) - 1; i >= 3; i-- {
		exec(`ALTER TABLE decisions DROP COLUMN ` + decisionMetadataColumns[i].name)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	insert := `INSERT INTO decisions(workspace_id,id,statement,context,alternatives_rejected,status,origin,origin_session_id,origin_task_id,supersedes,confirmed_by,confirmed_at,dismissed_by,dismissed_at,superseded_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	want := []core.Decision{
		{ID: "DEC-1", Status: core.DecisionSuperseded, Origin: core.DecisionOriginOperator, ConfirmedBy: "user:one", ConfirmedAt: at, SupersededBy: "DEC-2", Lifecycle: core.DecisionLapsed},
		{ID: "DEC-2", Status: core.DecisionConfirmed, Origin: core.DecisionOriginPlanning, OriginSessionID: "session-1", Supersedes: "DEC-1", ConfirmedBy: "user:two", ConfirmedAt: at, Lifecycle: core.DecisionActive},
		{ID: "DEC-3", Status: core.DecisionProposed, Origin: core.DecisionOriginImplementation, OriginTaskID: "task-1", Supersedes: "DEC-2", Lifecycle: core.DecisionPending},
		{ID: "DEC-4", Status: core.DecisionDismissed, Origin: core.DecisionOriginOperator, DismissedBy: "user:three", DismissedAt: at, Lifecycle: core.DecisionLapsed},
	}
	for i := range want {
		d := &want[i]
		d.Statement, d.Context, d.AlternativesRejected, d.CreatedAt = "Statement "+d.ID, "Context "+d.ID, "Rejected "+d.ID, at
		exec(insert, workspaceID, d.ID, d.Statement, d.Context, d.AlternativesRejected, string(d.Status), string(d.Origin), nullString(d.OriginSessionID), nullString(d.OriginTaskID), nullString(d.Supersedes),
			nullString(d.ConfirmedBy), nullDecisionTime(d.ConfirmedAt), nullString(d.DismissedBy), nullDecisionTime(d.DismissedAt), nullString(d.SupersededBy), d.CreatedAt)
	}
	for range 2 {
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// An older server knows none of the new columns.
	exec(insert, workspaceID, "DEC-5", "Old.", "Old.", "Old.", "proposed", "operator", nil, nil, nil, nil, nil, nil, nil, nil, at)
	exec(`UPDATE decisions SET status='confirmed',confirmed_by='user:old',confirmed_at=? WHERE workspace_id=? AND id='DEC-5'`, at, workspaceID)
	want = append(want, core.Decision{ID: "DEC-5", Statement: "Old.", Context: "Old.", AlternativesRejected: "Old.", Status: core.DecisionConfirmed, Origin: core.DecisionOriginOperator, ConfirmedBy: "user:old", ConfirmedAt: at, CreatedAt: at, Lifecycle: core.DecisionActive})
	for _, d := range want {
		got, err := st.GetDecision(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		var stored string
		if err = st.db.QueryRowContext(ctx, `SELECT lifecycle FROM decisions WHERE workspace_id=? AND id=?`, workspaceID, d.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != string(d.Lifecycle) || got.Lifecycle != d.Lifecycle || got.AuthorKind != core.DecisionHuman || got.OwnerKind != core.DecisionHuman ||
			got.Kind != core.DecisionStandard || got.Summary != d.Statement || got.RequirementIDs != nil || got.Governs != nil {
			t.Fatalf("%s after the upgrade=%+v stored lifecycle=%s", d.ID, got, stored)
		}
		if got.Statement != d.Statement || got.Context != d.Context || got.AlternativesRejected != d.AlternativesRejected || got.Status != d.Status || got.Origin != d.Origin ||
			got.OriginSessionID != d.OriginSessionID || got.OriginTaskID != d.OriginTaskID || got.Supersedes != d.Supersedes || got.SupersededBy != d.SupersededBy ||
			got.ConfirmedBy != d.ConfirmedBy || !got.ConfirmedAt.Equal(d.ConfirmedAt) || got.DismissedBy != d.DismissedBy || !got.DismissedAt.Equal(d.DismissedAt) || !got.CreatedAt.Equal(d.CreatedAt) {
			t.Fatalf("%s lost stored data: got %+v want %+v", d.ID, got, d)
		}
	}
	var indexes, ledger int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='decisions' AND index_name='decisions_origin_task_lifecycle_idx'`).Scan(&indexes); err != nil || indexes != 1 {
		t.Fatalf("indexes=%d err=%v", indexes, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, decisionMetadataMigrationVersion).Scan(&ledger); err != nil || ledger != 1 {
		t.Fatalf("ledger rows=%d err=%v", ledger, err)
	}
}
