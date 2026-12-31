package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// closeFeedbackReport writes one stored report as closed at the given time.
// Closing belongs to a sibling task, so the conformance entry point supplies
// this as Fixture.CloseFeedbackReport.
func closeFeedbackReport(t *testing.T, ctx context.Context, st *Store, reportID string, at time.Time) {
	t.Helper()
	tag, err := st.pool.Exec(ctx, `UPDATE feedback_reports SET state='closed', in_inbox=false, closed_at=$3, closed_by='usr-closer', close_reason='fixed' WHERE workspace_id=$1 AND id=$2`, workspace(ctx), reportID, at)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("close feedback report: rows=%d err=%v", tag.RowsAffected(), err)
	}
}

// seedFeedbackReportLink writes one stored link as given. Confirming and
// removing belong to a sibling task, so the conformance entry point supplies
// this as Fixture.SeedFeedbackReportLink.
func seedFeedbackReportLink(t *testing.T, ctx context.Context, st *Store, link store.FeedbackReportLink) {
	t.Helper()
	var confirmedBy, removedBy *string
	if link.ConfirmedAt != nil {
		confirmedBy = &link.ConfirmedBy
	}
	if link.RemovedAt != nil {
		removedBy = &link.RemovedBy
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO feedback_report_links (workspace_id, id, report_id, task_id, state, evidence, created_at, created_by, confirmed_by, confirmed_at, removed_by, removed_at)
VALUES ($1, $2, $3, $4, $5, $6::text::jsonb, $7, $8, $9, $10, $11, $12)`, workspace(ctx), link.ID, link.ReportID, link.TaskID, link.State, store.FeedbackReportEvidenceJSON(link.Evidence),
		link.CreatedAt, link.CreatedBy, confirmedBy, link.ConfirmedAt, removedBy, link.RemovedAt); err != nil {
		t.Fatalf("seed feedback report link: %v", err)
	}
}

// TestFeedbackReportMigrationIntegration proves migration 182: the taskless
// event CHECK admits the seven report kinds and every kind migration 177
// admits, refuses an unknown one, and each of the four new tables is keyed to
// its workspace and cascades with it (component-feedback-reports invariant
// 20; component-persistence invariants 21 and 34). A second run changes
// nothing.
func TestFeedbackReportMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 124)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "reports"), store.SystemActor())
	for range 2 {
		if err := Migrate(ctx, st.pool); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "reports"}); err != nil {
		t.Fatal(err)
	}
	insertEvent := func(kind string) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,kind,actor_id,actor_role,payload_json) VALUES('reports',$1,'system','system','{}')`, kind)
		return err
	}
	for _, kind := range append([]string{store.EnvironmentCreatedEvent, store.EnvironmentSuggestionIgnoredEvent, store.CrateCreatedEvent, "config.updated"}, store.FeedbackReportEventKinds...) {
		if err := insertEvent(kind); err != nil {
			t.Fatalf("kind %s refused: %v", kind, err)
		}
	}
	var pgErr *pgconn.PgError
	if err := insertEvent("feedback_report.deleted"); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("an unknown report kind err=%v, want SQLSTATE 23514", err)
	}
	rows, err := st.pool.Query(ctx, `SELECT c.conrelid::regclass::text FROM pg_constraint c
WHERE c.contype='f' AND c.confrelid='workspaces'::regclass AND c.confdeltype='c'
AND c.conrelid IN ('feedback_reports'::regclass, 'feedback_report_links'::regclass, 'feedback_report_notes'::regclass, 'feedback_report_line_reads'::regclass)
ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	var keyed []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		keyed = append(keyed, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"feedback_report_line_reads", "feedback_report_links", "feedback_report_notes", "feedback_reports"}
	if len(keyed) != len(want) {
		t.Fatalf("tables keyed to workspaces with a cascade=%v, want %v", keyed, want)
	}
	for i := range want {
		if keyed[i] != want[i] {
			t.Fatalf("tables keyed to workspaces with a cascade=%v, want %v", keyed, want)
		}
	}
}

// TestFeedbackAutoFixMigrationIntegration upgrades a stored report, which then
// asks for no automatic fix, repeats the start, and proves that the schema keeps
// one attempt for each occurrence and task and settles each attempt whole.
func TestFeedbackAutoFixMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 223)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "autofix"), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "autofix"}); err != nil {
		t.Fatal(err)
	}
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO feedback_reports (workspace_id,id,environment_id,key_digest,problem_key,kind,summary,summary_redactions,service,occurrence_count,first_seen,last_seen,first_entry_seen,file,first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,state,in_inbox,source,source_label,actor_id,created_at)
VALUES ('autofix','rpt-stored',$1,$2,'crash','error','Crash','{}'::jsonb,'',1,now(),now(),now(),'','','','','','','','open',true,'report','watcher','conveyor',now())`, environment.ID, store.FeedbackReportKeyDigest("crash")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Migrate(ctx, st.pool); err != nil {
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
	insert := func(occurrence int, task, outcome string, settled any) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO feedback_report_auto_fix_attempts (workspace_id,report_id,occurrence,task_id,outcome,created_at,settled_at) VALUES ('autofix','rpt-stored',$1,$2,$3,now(),$4)`, occurrence, task, outcome, settled)
		return err
	}
	if err := insert(1, "task-1", "", nil); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"second task of an occurrence": insert(1, "task-2", "", nil),
		"second occurrence of a task":  insert(2, "task-1", "", nil),
		"unknown outcome":              insert(3, "task-3", "failed", time.Now()),
		"outcome without its time":     insert(4, "task-4", "closed", nil),
	} {
		if err == nil {
			t.Errorf("%s: the table took the row", name)
		}
	}
	for _, kind := range store.FeedbackAutoFixEventKinds {
		if _, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,kind,actor_id,actor_role,payload_json) VALUES('autofix',$1,'system','system','{}')`, kind); err != nil {
			t.Errorf("kind %s refused: %v", kind, err)
		}
	}
}
