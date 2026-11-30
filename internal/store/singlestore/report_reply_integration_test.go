package singlestore

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// replyMessageFixture binds a fresh workspace with one crate and its active
// reply link.
func replyMessageFixture(t *testing.T, st *Store, prefix string) (context.Context, string, store.IssuedReplyLink) {
	t.Helper()
	ctx, ws, crate := replyLinkFixture(t, st, prefix)
	link, err := st.CreateReplyLink(ctx, crate.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, ws, link
}

func replyMessage(link store.IssuedReplyLink, text string) store.ReplyMessage {
	return store.ReplyMessage{LinkID: link.ID, Type: store.ReplyMessageProblem, Text: text, ArrivedAt: time.Now().UTC()}
}

func countReportRows(t *testing.T, st *Store, ws string) (reports, links, events int) {
	t.Helper()
	for _, c := range []struct {
		query  string
		target *int
	}{
		{`SELECT COUNT(*) FROM feedback_reports WHERE workspace_id=?`, &reports},
		{`SELECT COUNT(*) FROM feedback_report_links WHERE workspace_id=?`, &links},
		{`SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind LIKE 'feedback_report.%'`, &events},
	} {
		if err := st.db.QueryRowContext(t.Context(), c.query, ws).Scan(c.target); err != nil {
			t.Fatal(err)
		}
	}
	return reports, links, events
}

func reportRevision(t *testing.T, st *Store, ws, reportID string) int64 {
	t.Helper()
	var revision int64
	if err := st.db.QueryRowContext(t.Context(), `SELECT revision FROM feedback_reports WHERE workspace_id=? AND id=?`, ws, reportID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

func reportWitness(reportID string, revision int64) string {
	return feedbackReportWitness + ":" + reportID + ":" + strconv.FormatInt(revision, 10)
}

// TestReplyMessageStampsItsReportRowIntegration proves the witness of the
// workspace claim for a reply message: the write stores the empty string as
// the environment, stamps the new report row with the claim's next revision,
// and names that row on the claim, and an act on the message stamps the row
// again with no environment row (component-persistence invariant 8;
// feature-production-feedback-people PE-3). No read serves the empty
// environment.
func TestReplyMessageStampsItsReportRowIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, link := replyMessageFixture(t, st, "reply-witness")
	key := environmentClaimKey(ws)
	report, err := st.RecordReplyMessage(ctx, replyMessage(link, "Hello"))
	if err != nil {
		t.Fatal(err)
	}
	var environmentID, messageType string
	if err := st.db.QueryRowContext(ctx, `SELECT environment_id, message_type FROM feedback_reports WHERE workspace_id=? AND id=?`, ws, report.ID).Scan(&environmentID, &messageType); err != nil {
		t.Fatal(err)
	}
	if environmentID != "" || messageType != store.ReplyMessageProblem {
		t.Fatalf("stored environment=%q type=%q", environmentID, messageType)
	}
	revision := reportRevision(t, st, ws, report.ID)
	if revision < 1 {
		t.Fatalf("report revision = %d, want the claim's next revision", revision)
	}
	if holder := claimHolder(t, st, key); holder != reportWitness(report.ID, revision) {
		t.Fatalf("claim holder = %q, want the report row at revision %d", holder, revision)
	}
	result, err := st.RecordFeedbackReportAct(ctx, store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: report.ID, Reason: "Answered", At: time.Now().UTC()})
	if err != nil || !result.Changed {
		t.Fatalf("close = %+v err=%v", result, err)
	}
	if after := reportRevision(t, st, ws, report.ID); after != revision+1 {
		t.Fatalf("revision after the act = %d, want %d", after, revision+1)
	}
	if holder := claimHolder(t, st, key); holder != reportWitness(report.ID, revision+1) {
		t.Fatalf("claim holder after the act = %q", holder)
	}
	// An act that changes nothing leaves the row and the holder as they are.
	if result, err := st.RecordFeedbackReportAct(ctx, store.FeedbackReportAct{Kind: store.FeedbackReportActRemoveLink, ReportID: report.ID, LinkID: "lnk:missing", At: time.Now().UTC()}); err == nil || result.Changed {
		t.Fatalf("a refused act = %+v err=%v", result, err)
	}
	if holder := claimHolder(t, st, key); holder != reportWitness(report.ID, revision+1) {
		t.Fatalf("a refused act changed the claim holder to %q", holder)
	}
	read, details, err := st.ReadFeedbackReport(ctx, report.ID)
	if err != nil || read.EnvironmentID != "" || len(details.Environments) != 0 || details.Replies[link.ID].LinkID != link.ID {
		t.Fatalf("read = %+v details=%+v err=%v", read, details, err)
	}
}

// TestReplyMessageWaitsForItsWitnessIntegration proves that a reply write
// whose workspace claim names a report revision it cannot see yet waits
// before it counts the crate's messages, so no admission rests on a stale
// count, and stores the message once the revision is visible. A list read
// waits the same way (component-persistence invariant 8;
// component-reply-links invariant 11).
func TestReplyMessageWaitsForItsWitnessIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, link := replyMessageFixture(t, st, "reply-wait")
	first, err := st.RecordReplyMessage(ctx, replyMessage(link, "First"))
	if err != nil {
		t.Fatal(err)
	}
	ahead := reportRevision(t, st, ws, first.ID) + 5
	nameClaim(t, st, ctx, environmentClaimKey(ws), reportWitness(first.ID, ahead))
	waitCtx, obs := observeClaimedRecordWait(ctx)
	type outcome struct {
		report store.FeedbackReport
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		report, err := st.RecordReplyMessage(waitCtx, replyMessage(link, "Second"))
		done <- outcome{report, err}
	}()
	awaitClaimWait(t, obs)
	select {
	case o := <-done:
		t.Fatalf("the write returned before its witness was visible: %+v", o)
	default:
	}
	if reports, _, _ := countReportRows(t, st, ws); reports != 1 {
		t.Fatalf("%d reports while the write waits, want 1", reports)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE feedback_reports SET revision=? WHERE workspace_id=? AND id=?`, ahead, ws, first.ID); err != nil {
		t.Fatal(err)
	}
	o := <-done
	if o.err != nil || o.report.ID == "" {
		t.Fatalf("write after the witness = %+v err=%v", o.report, o.err)
	}
	if revision := reportRevision(t, st, ws, o.report.ID); revision != ahead+1 {
		t.Fatalf("new report revision = %d, want %d", revision, ahead+1)
	}
	if reports, links, events := countReportRows(t, st, ws); reports != 2 || links != 2 || events != 2 {
		t.Fatalf("after the wait: %d reports, %d links, %d events", reports, links, events)
	}
}

// TestReplyMessageWitnessTimeoutWritesNothingIntegration proves that a wait
// that runs out returns ErrRetryable with nothing written: no report, no
// link, no event, and the claim holder unchanged. A read under the same claim
// answers ErrRetryable too and serves no stale page.
func TestReplyMessageWitnessTimeoutWritesNothingIntegration(t *testing.T) {
	st := integrationStore(t)
	shortClaimWait(t)
	ctx, ws, link := replyMessageFixture(t, st, "reply-timeout")
	first, err := st.RecordReplyMessage(ctx, replyMessage(link, "First"))
	if err != nil {
		t.Fatal(err)
	}
	missing := reportWitness(first.ID, reportRevision(t, st, ws, first.ID)+100)
	nameClaim(t, st, ctx, environmentClaimKey(ws), missing)
	reports, links, events := countReportRows(t, st, ws)
	if _, err := st.RecordReplyMessage(ctx, replyMessage(link, "Second")); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("write with an invisible witness = %v, want ErrRetryable", err)
	}
	if _, err := st.RecordFeedbackReportAct(ctx, store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: first.ID, Reason: "Answered", At: time.Now().UTC()}); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("act with an invisible witness = %v, want ErrRetryable", err)
	}
	if _, err := st.ListFeedbackReports(ctx, store.FeedbackReportQuery{State: store.FeedbackReportOpen, Limit: 10, NoEnvironment: store.FeedbackReportNoEnvironment(true)}); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("read with an invisible witness = %v, want ErrRetryable", err)
	}
	if r, l, e := countReportRows(t, st, ws); r != reports || l != links || e != events {
		t.Fatalf("a timed-out write left %d reports, %d links, %d events (was %d, %d, %d)", r, l, e, reports, links, events)
	}
	if holder := claimHolder(t, st, environmentClaimKey(ws)); holder != missing {
		t.Fatalf("claim holder = %q, want it unchanged", holder)
	}
}
