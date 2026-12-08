package singlestore

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestFeedbackReportFixCheckMigrationIntegration proves migration 0055
// (feature-production-feedback-fixes FX-1): its Go step runs again after an
// interrupted start with no change, the four columns and the index by fix
// task exist, a stored row decodes once at the boundary with a malformed
// check proving nothing, and a write through the covered-write path
// (activityExec) leaves the activity signature unchanged for the columns only
// the check writes and changes it for the arrival time and came_back_at.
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
	if err := ingestErr(st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: arrived,
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash", Commit: "abcdef0"}}})); err != nil {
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
		if _, err := activityExec(ctx, st.db, "fixes", `UPDATE feedback_reports SET `+sql+` WHERE workspace_id='fixes' AND id=?`, append(args, report.ID)...); err != nil {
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

// TestFeedbackFixCheckContendedIntegration proves that a claim and a save
// that wait for the workspace environment claim decide and record at the
// moment they hold it: the next attempt time is a minute after a moment no
// earlier than the end of the wait, and the saved entry's time is no earlier
// than it.
func TestFeedbackFixCheckContendedIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "contended"), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "contended", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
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
	arrived := time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC)
	if err := ingestErr(st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: arrived,
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash", Commit: "abcdef0"}}})); err != nil {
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
	merge := "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	taskID := core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "contended", Repo: "app", Title: "Fix", Body: "Fix.", State: core.TaskMerged, NextStage: core.StageImplement, CreatedAt: arrived, Branch: "conveyor/task-" + taskID}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "merge.confirmed", At: arrived, Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "merge_commit_sha": merge})}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordFeedbackReportAct(store.WithActor(ctx, store.Actor{ID: "user:usr-operator", Role: core.ActorUser}), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: taskID, At: arrived}); err != nil {
		t.Fatal(err)
	}
	report = read()
	const held = 300 * time.Millisecond
	contended := func(call func()) {
		t.Helper()
		tx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := claimEnvironments(ctx, tx, "contended"); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			call()
		}()
		time.Sleep(held)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		<-done
	}
	now := time.Date(2026, 11, 25, 12, 0, 0, 123456789, time.UTC)
	var claimed store.FeedbackReport
	var ok bool
	var claimErr error
	contended(func() {
		claimed, ok, claimErr = st.ClaimFeedbackFixCheck(ctx, store.FeedbackFixCheckClaim{ReportID: report.ID, FixTaskID: taskID, MergeCommit: merge, Now: now})
	})
	if claimErr != nil || !ok || claimed.FixCheckNextAttemptAt == nil || claimed.FixCheckNextAttemptAt.Before(now.Add(time.Minute+held)) {
		t.Fatalf("contended claim next attempt=%v ok=%v err=%v, want no earlier than %v", claimed.FixCheckNextAttemptAt, ok, claimErr, now.Add(time.Minute+held))
	}
	var applied bool
	var saveErr error
	contended(func() {
		applied, saveErr = st.SaveFeedbackFixCheck(ctx, store.FeedbackFixCheckSave{ReportID: report.ID, Latest: report.Latest, FixTaskID: taskID, MergeCommit: merge, Reason: "forge_status", At: now})
	})
	stored := read()
	if saveErr != nil || !applied || stored.FixCheck == nil || len(stored.FixCheck.Entries) != 1 || stored.FixCheck.Entries[0].At.Before(store.EnvironmentTime(now.Add(held))) {
		t.Fatalf("contended save applied=%v err=%v check=%+v, want a time no earlier than %v", applied, saveErr, stored.FixCheck, now.Add(held))
	}
}
