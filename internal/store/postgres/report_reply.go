package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// RecordReplyMessage implements store.ReplyMessageStore in one transaction.
// It locks the crate row of the link's crate, then the reply-link row, as
// every writer of reply-link rows does, and takes no environment, task, or
// order lock (component-persistence). The crate row lock serializes the
// messages of one crate across a replaced link, so the count for the limit
// of 50 sees every earlier message of the crate. The report ID lock of
// feedbackReportIDTaken comes last (component-feedback-reports invariant 35;
// component-reply-links invariants 5 and 11).
func (s *Store) RecordReplyMessage(ctx context.Context, message store.ReplyMessage) (store.FeedbackReport, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordReplyMessage")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.FeedbackReport{}, err
	}
	prepared, err := store.PrepareReplyMessage(ctx, s, message)
	if err != nil {
		return store.FeedbackReport{}, err
	}
	workspaceID := workspace(ctx)
	var stored store.FeedbackReport
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var crateID string
		err := tx.QueryRow(ctx, `SELECT crate_id FROM crate_reply_links WHERE workspace_id=$1 AND id=$2`, workspaceID, prepared.LinkID).Scan(&crateID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: reply link %s", store.ErrNotFound, prepared.LinkID)
		}
		if err != nil {
			return err
		}
		// A link never changes its crate, so the crate read before the lock
		// is the crate the locked link names.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM crates WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, crateID); err != nil {
			return err
		}
		link := store.ReplyLinkRecord{ReplyLink: store.ReplyLink{ID: prepared.LinkID, CrateID: crateID}, Workspace: workspaceID}
		var revokedAt pgtype.Timestamptz
		if err := tx.QueryRow(ctx, `SELECT revoked_at FROM crate_reply_links WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, prepared.LinkID).Scan(&revokedAt); err != nil {
			return err
		}
		if revokedAt.Valid {
			return store.ErrReplyLinkRevoked
		}
		var inInbox int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM feedback_reports r JOIN crate_reply_links l ON l.workspace_id=r.workspace_id AND l.id=r.source_label
WHERE r.workspace_id=$1 AND r.source='reply_link' AND r.state='open' AND r.in_inbox AND l.crate_id=$2`, workspaceID, crateID).Scan(&inInbox); err != nil {
			return err
		}
		if inInbox >= store.MaxReplyMessagesInInbox {
			return store.ErrReplyMessageLimit
		}
		write, err := store.PlanReplyMessage(ctx, prepared, link, feedbackReportIDTaken(ctx, tx, workspaceID))
		if err != nil {
			return err
		}
		r := write.Report
		if _, err := tx.Exec(ctx, `INSERT INTO feedback_reports (workspace_id, id, environment_id, key_digest, problem_key, kind, summary, summary_redactions, service, occurrence_count,
first_seen, last_seen, first_entry_seen, file, line, first_repository, first_commit, first_version, latest_repository, latest_commit, latest_version,
state, in_inbox, source, source_label, actor_id, created_at, linking_ended_at, message_type)
VALUES ($1, $2, NULL, $3, $4, $5, $6, $7::text::jsonb, '', $8, $9, $10, $11, '', NULL, '', '', '', '', '', '', $12, $13, $14, $15, $16, $17, $18, $19)`,
			workspaceID, r.ID, store.FeedbackReportKeyDigest(r.Key), r.Key, r.Kind, r.Summary, store.FeedbackReportRedactionsJSON(r.SummaryRedactions), r.Count,
			r.FirstSeen, r.LastSeen, r.FirstEntrySeen, r.State, r.InInbox, r.Origin.Source, r.Origin.Label, r.Origin.Actor, r.CreatedAt, r.LinkingEndedAt, r.MessageType); err != nil {
			return err
		}
		l := write.Link
		if _, err := tx.Exec(ctx, `INSERT INTO feedback_report_links (workspace_id, id, report_id, task_id, crate_id, state, evidence, created_at, created_by, confirmed_by, confirmed_at)
VALUES ($1, $2, $3, NULL, $4, $5, $6::text::jsonb, $7, $8, $9, $10)`,
			workspaceID, l.ID, l.ReportID, l.CrateID, l.State, store.FeedbackReportEvidenceJSON(l.Evidence), l.CreatedAt, l.CreatedBy, l.ConfirmedBy, l.ConfirmedAt); err != nil {
			return err
		}
		if err := insertWorkspaceEvent(ctx, q, write.Event); err != nil {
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
