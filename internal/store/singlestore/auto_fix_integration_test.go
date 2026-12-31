package singlestore

import (
	"context"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestFeedbackAutoFixMigrationRestartIntegration upgrades a stored report and
// repeats an interrupted start. The old report asks for no automatic fix.
func TestFeedbackAutoFixMigrationRestartIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, _ := seedEnvironmentWorkspace(t, st, "auto-fix-migration")
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: time.Now().UTC(),
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash"}}}); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	t.Cleanup(func() {
		if err := st.migrate(store.WithActor(context.Background(), store.SystemActor())); err != nil {
			t.Errorf("restore migration 0088: %v", err)
		}
	})
	exec(`DROP TABLE feedback_report_auto_fix_attempts`)
	exec(`ALTER TABLE feedback_reports DROP INDEX feedback_reports_auto_fix_idx`)
	for _, column := range feedbackAutoFixColumns {
		exec(`ALTER TABLE feedback_reports DROP COLUMN ` + column.name)
	}
	for range 2 {
		exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, feedbackAutoFixMigrationVersion)
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reports, err := st.ListEnvironmentFeedbackReports(ctx, environment.ID)
	if err != nil || len(reports) != 1 || reports[0].AutoFix != (store.FeedbackAutoFix{}) {
		t.Fatalf("upgraded reports=%+v err=%v, want no automatic fix state", reports, err)
	}
	if due, err := st.ListDueAutoFixes(ctx, time.Now().Add(time.Hour), 10); err != nil || len(due) != 0 {
		t.Fatalf("due=%+v err=%v, want nothing for an old report", due, err)
	}
	if attempts, err := st.ListAutoFixAttempts(ctx, reports[0].ID); err != nil || len(attempts) != 0 {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
}
