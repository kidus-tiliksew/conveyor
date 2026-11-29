package singlestore

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestFeedbackReportFixCheckMigrationIntegration proves migration 0055
// (feature-production-feedback-fixes FX-1): its Go step runs again after an
// interrupted start with no change, the four columns and the index by fix
// task exist, a stored row decodes once at the boundary with a malformed
// check proving nothing, and the activity signature leaves out the columns
// only the check writes and keeps the arrival time and came_back_at.
func TestFeedbackReportFixCheckMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "fixes"), store.SystemActor())
	if err := st.migrateFeedbackReportFixCheck(ctx); err != nil {
		t.Fatalf("a second run of the step: %v", err)
	}
	var columns, indexes int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='feedback_reports'
AND column_name IN ('latest_arrived_at','fix_check_answers','fix_check_next_attempt_at','came_back_at')`).Scan(&columns); err != nil || columns != 4 {
		t.Fatalf("new columns=%d err=%v, want 4", columns, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND index_name='feedback_reports_fix_task_idx'`).Scan(&indexes); err != nil || indexes != 1 {
		t.Fatalf("index count=%d err=%v, want 1", indexes, err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "fixes"}); err != nil {
		t.Fatal(err)
	}
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	arrived := time.Date(2026, 11, 25, 12, 0, 0, 123456789, time.UTC)
	if err := st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: arrived,
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash", Commit: "abcdef0"}}}); err != nil {
		t.Fatal(err)
	}
	read := func() store.FeedbackReport {
		t.Helper()
		reports, err := st.ListEnvironmentFeedbackReports(ctx, environment.ID)
		if err != nil || len(reports) != 1 {
			t.Fatalf("reports=%+v err=%v", reports, err)
		}
		return reports[0]
	}
	report := read()
	if report.LatestArrivedAt == nil || !report.LatestArrivedAt.Equal(store.EnvironmentTime(arrived)) {
		t.Fatalf("latest arrival=%v", report.LatestArrivedAt)
	}
	signature := func() string {
		t.Helper()
		validation, err := st.ReadActivityValidation(ctx, arrived.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return string(validation.Signature[:])
	}
	set := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, `UPDATE feedback_reports SET `+sql+` WHERE workspace_id='fixes' AND id=?`, append(args, report.ID)...); err != nil {
			t.Fatal(err)
		}
	}
	before := signature()
	set(`fix_check_answers='{"entries":[{"stated":"short"}]}', fix_check_next_attempt_at=?`, arrived.Add(time.Minute))
	if signature() != before {
		t.Fatal("the fix check's columns changed the signature")
	}
	if decoded := read(); decoded.FixCheck == nil || len(decoded.FixCheck.Entries) != 0 || decoded.FixCheckNextAttemptAt == nil {
		t.Fatalf("a malformed check decoded to %+v", decoded.FixCheck)
	}
	set(`fix_check_answers='"not a check"'`)
	if decoded := read(); decoded.FixCheck != nil {
		t.Fatalf("a value that is not a check decoded to %+v", decoded.FixCheck)
	}
	set(`came_back_at=?`, arrived.Add(time.Hour))
	cameBack := signature()
	if cameBack == before {
		t.Fatal("came_back_at left the signature unchanged")
	}
	set(`latest_arrived_at=?`, arrived.Add(2*time.Hour))
	if signature() == cameBack {
		t.Fatal("latest_arrived_at left the signature unchanged")
	}
}
