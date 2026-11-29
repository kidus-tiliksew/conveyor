package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestFeedbackReportFixCheckMigrationIntegration proves migration 185
// (feature-production-feedback-fixes FX-1): the taskless event check admits
// feedback_report.came_back beside every kind migration 182 admits, the four
// columns and the index by fix task exist, a stored row decodes once at the
// boundary with a malformed check proving nothing, and the activity
// signature leaves out the columns only the check writes and keeps the
// arrival time and came_back_at. A second run changes nothing.
func TestFeedbackReportFixCheckMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 124)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "fixes"), store.SystemActor())
	for range 2 {
		if err := Migrate(ctx, st.pool); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "fixes"}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range append([]string{"feedback_report.came_back", store.EnvironmentCreatedEvent, store.CrateCreatedEvent, "config.updated"}, store.FeedbackReportEventKinds...) {
		if _, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,kind,actor_id,actor_role,payload_json) VALUES('fixes',$1,'system','system','{}')`, kind); err != nil {
			t.Fatalf("kind %s refused: %v", kind, err)
		}
	}
	var columns int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='feedback_reports'
AND column_name IN ('latest_arrived_at','fix_check_answers','fix_check_next_attempt_at','came_back_at')`).Scan(&columns); err != nil || columns != 4 {
		t.Fatalf("new columns=%d err=%v, want 4", columns, err)
	}
	var index string
	if err := st.pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname='feedback_reports_fix_task_idx'`).Scan(&index); err != nil || index == "" {
		t.Fatalf("index=%q err=%v", index, err)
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
	reports, err := st.ListEnvironmentFeedbackReports(ctx, environment.ID)
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	report := reports[0]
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
		if _, err := st.pool.Exec(ctx, `UPDATE feedback_reports SET `+sql+` WHERE workspace_id='fixes' AND id=$1`, append([]any{report.ID}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	before := signature()
	set(`fix_check_answers='{"entries":[{"stated":"short"}]}'::jsonb, fix_check_next_attempt_at=$2`, arrived.Add(time.Minute))
	if signature() != before {
		t.Fatal("the fix check's columns changed the signature")
	}
	if decoded := readFixCheckReport(t, ctx, st, environment.ID); decoded.FixCheck == nil || len(decoded.FixCheck.Entries) != 0 || decoded.FixCheckNextAttemptAt == nil {
		t.Fatalf("a malformed check decoded to %+v", decoded.FixCheck)
	}
	set(`fix_check_answers='"not a check"'::jsonb`)
	if decoded := readFixCheckReport(t, ctx, st, environment.ID); decoded.FixCheck != nil {
		t.Fatalf("a value that is not a check decoded to %+v", decoded.FixCheck)
	}
	set(`came_back_at=$2`, arrived.Add(time.Hour))
	cameBack := signature()
	if cameBack == before {
		t.Fatal("came_back_at left the signature unchanged")
	}
	set(`latest_arrived_at=$2`, arrived.Add(2*time.Hour))
	if signature() == cameBack {
		t.Fatal("latest_arrived_at left the signature unchanged")
	}
}

func readFixCheckReport(t *testing.T, ctx context.Context, st *Store, environmentID string) store.FeedbackReport {
	t.Helper()
	reports, err := st.ListEnvironmentFeedbackReports(ctx, environmentID)
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	return reports[0]
}
