package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// replyLinkFixture binds a fresh workspace with one open crate.
func replyLinkFixture(t *testing.T, st *Store, prefix string) (context.Context, string, store.Crate) {
	t.Helper()
	ws := prefix + "-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws}); err != nil {
		t.Fatal(err)
	}
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Replies"})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, ws, crate
}

func countReplyLinkRows(t *testing.T, st *Store, ws string) int {
	t.Helper()
	var count int
	if err := st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM crate_reply_links WHERE workspace_id=?`, ws).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func countReplyLinkEvents(t *testing.T, st *Store, ws string) int {
	t.Helper()
	var count int
	if err := st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind LIKE 'crate.reply_link_%'`, ws).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestReplyLinkMigrationIntegration proves migration 0056
// (feature-production-feedback-people PE-2, plan version 4; component-persistence
// invariants 35 and 36). A start that stopped before the step resumes: the
// step adds the missing columns, and a watcher report stored before them
// keeps its environment and starts at revision 0. A second run changes
// nothing, and environment_id keeps its definition. A reply_link report with
// no environment, stored as the empty string, and a valid message_type fits
// beside the watcher report, and the watcher report still deduplicates by its
// environment and problem key.
func TestReplyLinkMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "replies"), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "replies"}); err != nil {
		t.Fatal(err)
	}
	// An interrupted start: the file committed, and the step's two columns
	// did not.
	for _, column := range []string{"message_type", "revision"} {
		if _, err := st.db.ExecContext(ctx, "ALTER TABLE feedback_reports DROP COLUMN "+column); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if err := st.migrateReplyLinks(context.Background()); err != nil {
			t.Errorf("restore the step's columns: %v", err)
		}
	})
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	arrived := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	record := func() {
		t.Helper()
		if err := st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: arrived,
			Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash"}}}); err != nil {
			t.Fatal(err)
		}
	}
	record()
	for range 2 {
		if err := st.migrateReplyLinks(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct{ name, columnType, nullable, defaultValue string }{
		{"environment_id", "varchar(64)", "NO", ""},
		{"message_type", "varchar(16)", "YES", ""},
		{"revision", "bigint", "NO", "0"},
	} {
		var columnType, nullable string
		var defaultValue sql.NullString
		if err := st.db.QueryRowContext(ctx, `SELECT LOWER(COLUMN_TYPE), IS_NULLABLE, COLUMN_DEFAULT FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND column_name=?`, want.name).Scan(&columnType, &nullable, &defaultValue); err != nil {
			t.Fatalf("column %s: %v", want.name, err)
		}
		if !strings.HasPrefix(columnType, want.columnType) || nullable != want.nullable || defaultValue.String != want.defaultValue {
			t.Fatalf("column %s = %s nullable=%s default=%v", want.name, columnType, nullable, defaultValue)
		}
	}
	var environmentID string
	var revision int64
	var messageType sql.NullString
	if err := st.db.QueryRowContext(ctx, `SELECT environment_id, revision, message_type FROM feedback_reports WHERE workspace_id='replies'`).Scan(&environmentID, &revision, &messageType); err != nil {
		t.Fatal(err)
	}
	if environmentID != environment.ID || revision != 0 || messageType.Valid {
		t.Fatalf("stored report environment=%s revision=%d message_type=%v, want its environment, 0, and NULL", environmentID, revision, messageType)
	}
	// A reply_link report with no environment, stored as the empty string,
	// fits beside the watcher report. Each message keys by its own report ID.
	for _, messageType := range []string{"problem", "request"} {
		if _, err := st.db.ExecContext(ctx, `INSERT INTO feedback_reports (workspace_id,id,environment_id,key_digest,problem_key,kind,summary,summary_redactions,service,occurrence_count,first_seen,last_seen,first_entry_seen,file,first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,state,in_inbox,source,source_label,actor_id,created_at,message_type)
VALUES ('replies',?,'',?,'reply','message','Hello','{}','',1,?,?,?,'','','','','','','','open',1,'reply_link','reply_x','system',?,?)`,
			"rpt-reply-"+messageType, strings.Repeat(messageType[:1], 64), arrived, arrived, arrived, arrived, messageType); err != nil {
			t.Fatalf("a %s report with no environment: %v", messageType, err)
		}
	}
	// The watcher key still deduplicates.
	record()
	reports, err := st.ListEnvironmentFeedbackReports(ctx, environment.ID)
	if err != nil || len(reports) != 1 || reports[0].Count != 2 {
		t.Fatalf("reports after a second entry = %+v err=%v, want one with count 2", reports, err)
	}
	var replies, watchers int
	if err := st.db.QueryRowContext(ctx, `SELECT SUM(environment_id='' AND source='reply_link' AND revision=0), SUM(environment_id=? AND revision=0) FROM feedback_reports WHERE workspace_id='replies'`, environment.ID).Scan(&replies, &watchers); err != nil || replies != 2 || watchers != 1 {
		t.Fatalf("reports with no environment = %d, watcher reports = %d err=%v, want 2 and 1", replies, watchers, err)
	}
}

// TestReplyLinkMigrationRefusesAnUnknownDefinition proves that the step stops
// on a column whose stored definition is not its final form.
func TestReplyLinkMigrationRefusesAnUnknownDefinition(t *testing.T) {
	for _, c := range []struct {
		column             replyLinkReportColumn
		columnType, isNull string
		defaultValue       sql.NullString
		fails              bool
	}{
		{replyLinkReportColumns[0], "varchar(16)", "YES", sql.NullString{}, false},
		{replyLinkReportColumns[0], "varchar(16)", "NO", sql.NullString{}, true},
		{replyLinkReportColumns[0], "varchar(64)", "YES", sql.NullString{}, true},
		{replyLinkReportColumns[1], "bigint(20)", "NO", sql.NullString{String: "0", Valid: true}, false},
		{replyLinkReportColumns[1], "bigint", "NO", sql.NullString{String: "0", Valid: true}, false},
		{replyLinkReportColumns[1], "bigint(20)", "YES", sql.NullString{}, true},
		{replyLinkReportColumns[1], "bigint(20)", "NO", sql.NullString{String: "1", Valid: true}, true},
		{replyLinkReportColumns[1], "int(11)", "NO", sql.NullString{String: "0", Valid: true}, true},
	} {
		if err := c.column.check(c.columnType, c.isNull, c.defaultValue); (err != nil) != c.fails {
			t.Errorf("%s %s nullable=%s: err=%v, want fails=%v", c.column.name, c.columnType, c.isNull, err, c.fails)
		}
	}
}

// TestReplyLinkStoredRowHoldsNoValueIntegration proves that the stored row
// holds the SHA-256 of the value and no part of the value
// (component-reply-links invariant 3; req-security-boundaries AC-2.8).
func TestReplyLinkStoredRowHoldsNoValueIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, crate := replyLinkFixture(t, st, "reply-row")
	issued, err := st.CreateReplyLink(ctx, crate.ID)
	if err != nil {
		t.Fatal(err)
	}
	var id, crateID, createdBy string
	var digest []byte
	var revision int64
	if err := st.db.QueryRowContext(ctx, `SELECT id, crate_id, digest, created_by, revision FROM crate_reply_links WHERE workspace_id=?`, ws).Scan(&id, &crateID, &digest, &createdBy, &revision); err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimPrefix(issued.Value, store.ReplyLinkPrefix+issued.ID+"_")
	if id != issued.ID || crateID != crate.ID || string(digest) != string(store.ReplyLinkDigest(issued.Value)) || revision != 1 {
		t.Fatalf("stored row id=%s crate=%s revision=%d", id, crateID, revision)
	}
	for _, field := range []string{id, crateID, createdBy, string(digest)} {
		if strings.Contains(field, secret) || strings.Contains(field, issued.Value) {
			t.Fatalf("a stored field holds the value: %q", field)
		}
	}
	if holder := claimHolder(t, st, replyLinkClaimKey(ws, crate.ID)); holder != replyLinkHolder(issued.ID, 1) {
		t.Fatalf("claim holder = %q, want the new row at revision 1", holder)
	}
	if _, err := st.RevokeReplyLink(ctx, crate.ID); err != nil {
		t.Fatal(err)
	}
	if holder := claimHolder(t, st, replyLinkClaimKey(ws, crate.ID)); holder != replyLinkHolder(issued.ID, 2) {
		t.Fatalf("claim holder after revoke = %q, want the revoked row at revision 2", holder)
	}
}

// TestReplyLinkWaitsForItsWitnessIntegration proves invariant 8 of
// component-persistence for the reply-link claim: a create whose claim names
// a row it cannot see yet waits, and once the row is visible it revokes that
// row and stores the new link.
func TestReplyLinkWaitsForItsWitnessIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, crate := replyLinkFixture(t, st, "reply-wait")
	const hidden = "reply_hiddenwitness00"
	nameClaim(t, st, ctx, replyLinkClaimKey(ws, crate.ID), replyLinkHolder(hidden, 1))
	waitCtx, obs := observeClaimedRecordWait(ctx)
	type outcome struct {
		issued store.IssuedReplyLink
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		issued, err := st.CreateReplyLink(waitCtx, crate.ID)
		done <- outcome{issued, err}
	}()
	awaitClaimWait(t, obs)
	select {
	case o := <-done:
		t.Fatalf("the create returned before its witness was visible: %+v", o)
	default:
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO crate_reply_links (workspace_id, id, crate_id, digest, created_by, created_at, revision) VALUES (?, ?, ?, ?, 'system', ?, 1)`,
		ws, hidden, crate.ID, store.ReplyLinkDigest("cv_reply_"+hidden+"_witness"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	o := <-done
	if o.err != nil || o.issued.Revoked != hidden {
		t.Fatalf("create after the witness = %+v err=%v, want it to revoke %s", o.issued, o.err, hidden)
	}
	if rows := countReplyLinkRows(t, st, ws); rows != 2 {
		t.Fatalf("%d link rows, want 2", rows)
	}
}

// TestReplyLinkWitnessTimeoutWritesNothingIntegration proves that a wait that
// runs out returns ErrRetryable with nothing written: no link, no event, and
// the claim holder unchanged. A revoke with no link also writes no lock row.
func TestReplyLinkWitnessTimeoutWritesNothingIntegration(t *testing.T) {
	st := integrationStore(t)
	shortClaimWait(t)
	ctx, ws, crate := replyLinkFixture(t, st, "reply-timeout")
	missing := replyLinkHolder("reply_neverwritten000", 1)
	nameClaim(t, st, ctx, replyLinkClaimKey(ws, crate.ID), missing)
	if _, err := st.CreateReplyLink(ctx, crate.ID); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("create with an invisible witness = %v, want ErrRetryable", err)
	}
	if _, err := st.RevokeReplyLink(ctx, crate.ID); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("revoke with an invisible witness = %v, want ErrRetryable", err)
	}
	closed := store.CrateClosed
	if _, err := st.UpdateCrate(ctx, crate.ID, store.CratePatch{State: &closed}); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("close with an invisible witness = %v, want ErrRetryable", err)
	}
	if rows, events := countReplyLinkRows(t, st, ws), countReplyLinkEvents(t, st, ws); rows != 0 || events != 0 {
		t.Fatalf("a timed-out write left %d rows and %d events", rows, events)
	}
	if holder := claimHolder(t, st, replyLinkClaimKey(ws, crate.ID)); holder != missing {
		t.Fatalf("claim holder = %q, want it unchanged", holder)
	}
	if read, err := st.GetCrate(ctx, crate.ID); err != nil || read.State != store.CrateOpen {
		t.Fatalf("crate after a timed-out close = %+v err=%v, want open", read.Crate, err)
	}
	// A revoke of a crate with no link and no claim writes no lock row.
	other, err := st.CreateCrate(ctx, store.CrateInput{Name: "Quiet"})
	if err != nil {
		t.Fatal(err)
	}
	if revoked, err := st.RevokeReplyLink(ctx, other.ID); err != nil || revoked != "" {
		t.Fatalf("revoke with no link = %q err=%v", revoked, err)
	}
	var lockRows int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM conveyor_locks WHERE `key`=?", lockRowKey(replyLinkClaimKey(ws, other.ID))).Scan(&lockRows); err != nil || lockRows != 0 {
		t.Fatalf("a revoke with no link wrote %d lock rows err=%v", lockRows, err)
	}
}
