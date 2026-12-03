package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// RecordReplyMessage implements store.ReplyMessageStore in one transaction.
// It first takes the workspace environment claim that every writer of a
// report takes, and waits until the last report write under it is visible.
// It then takes the crate's locks in the order of every reply-link writer:
// the crate-state claim and the crate row, the crate's reply-link claim with
// its visibility check, and the link row. The workspace claim serializes
// every reply message of the workspace across a replaced link, so the count
// for the limit of 50 sees every earlier message. The new report row is the
// claim's witness: it is stamped with the claim's next revision and named on
// the claim in the same transaction. A wait that runs out returns
// store.ErrRetryable with nothing written (component-feedback-reports
// invariant 35; component-reply-links invariants 5 and 11;
// component-persistence invariant 8; feature-production-feedback-people
// PE-3).
func (s *Store) RecordReplyMessage(ctx context.Context, message store.ReplyMessage) (store.FeedbackReport, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordReplyMessage")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.FeedbackReport{}, err
	}
	prepared, err := store.PrepareReplyMessage(ctx, s, message)
	if err != nil {
		return store.FeedbackReport{}, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.FeedbackReport{}, err
	}
	var stored store.FeedbackReport
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimEnvironments(ctx, tx, ws)
		if err != nil {
			return err
		}
		var crateID string
		err = tx.QueryRowContext(ctx, `SELECT crate_id FROM crate_reply_links WHERE workspace_id=? AND id=?`, ws, prepared.LinkID).Scan(&crateID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: reply link %s", store.ErrNotFound, prepared.LinkID)
		}
		if err != nil {
			return err
		}
		// A link never changes its crate, so the crate read before the
		// locks is the crate the locked link names.
		if _, err := lockReplyLinkCrateTx(ctx, tx, ws, crateID); err != nil {
			return err
		}
		if _, err := awaitReplyLinkClaimTx(ctx, tx, ws, crateID); err != nil {
			return err
		}
		var revokedAt sql.NullTime
		err = tx.QueryRowContext(ctx, `SELECT revoked_at FROM crate_reply_links WHERE workspace_id=? AND id=? FOR UPDATE`, ws, prepared.LinkID).Scan(&revokedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: reply link %s", store.ErrNotFound, prepared.LinkID)
		}
		if err != nil {
			return err
		}
		if revokedAt.Valid {
			return store.ErrReplyLinkRevoked
		}
		var inInbox int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback_reports r JOIN crate_reply_links l ON l.workspace_id=r.workspace_id AND l.id=r.source_label
WHERE r.workspace_id=? AND r.source='reply_link' AND r.state='open' AND r.in_inbox AND l.crate_id=?`, ws, crateID).Scan(&inInbox); err != nil {
			return err
		}
		if inInbox >= store.MaxReplyMessagesInInbox {
			return store.ErrReplyMessageLimit
		}
		// Report IDs are unique in the workspace, and the workspace claim
		// serializes every report write, so the answer holds until the
		// commit (component-feedback-reports invariant 6).
		taken := func(id string) (bool, error) {
			var count int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback_reports WHERE workspace_id=? AND id=?`, ws, id).Scan(&count)
			return count > 0, err
		}
		link := store.ReplyLinkRecord{ReplyLink: store.ReplyLink{ID: prepared.LinkID, CrateID: crateID}, Workspace: ws}
		write, err := store.PlanReplyMessage(ctx, prepared, link, taken)
		if err != nil {
			return err
		}
		r := write.Report
		// This backend stores no environment as the empty string, which no
		// read returns, serves, or writes to an event
		// (feature-production-feedback-people PE-2).
		if _, err := activityExec(ctx, tx, ws, `INSERT INTO feedback_reports (workspace_id,id,environment_id,key_digest,problem_key,kind,summary,summary_redactions,service,occurrence_count,
first_seen,last_seen,first_entry_seen,file,line,first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,
state,in_inbox,source,source_label,actor_id,created_at,linking_ended_at,message_type,revision) VALUES (?,?,'',?,?,?,?,?,'',?,?,?,?,'',NULL,'','','','','','',?,?,?,?,?,?,?,?,?)`,
			ws, r.ID, store.FeedbackReportKeyDigest(r.Key), r.Key, r.Kind, r.Summary, store.FeedbackReportRedactionsJSON(r.SummaryRedactions), r.Count,
			r.FirstSeen, r.LastSeen, r.FirstEntrySeen, r.State, r.InInbox, r.Origin.Source, r.Origin.Label, r.Origin.Actor, r.CreatedAt, *r.LinkingEndedAt, r.MessageType, claim.next()); err != nil {
			return err
		}
		l := write.Link
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedback_report_links (workspace_id,id,report_id,task_id,crate_id,state,evidence,created_at,created_by,confirmed_by,confirmed_at) VALUES (?,?,?,NULL,?,?,?,?,?,?,?)`,
			ws, l.ID, l.ReportID, l.CrateID, l.State, store.FeedbackReportEvidenceJSON(l.Evidence), l.CreatedAt, l.CreatedBy, l.ConfirmedBy, l.ConfirmedAt); err != nil {
			return err
		}
		if err := insertWorkspaceEvent(ctx, tx, write.Event); err != nil {
			return err
		}
		if err := claim.record(ctx, tx, feedbackReportWitness, r.ID); err != nil {
			return err
		}
		stored = r
		return nil
	})
	if err != nil {
		return store.FeedbackReport{}, err
	}
	return stored, nil
}
