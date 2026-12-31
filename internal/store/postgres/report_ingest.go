package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.ReportStore = (*Store)(nil)

// feedbackWatcherReportColumns are the columns a watcher's report write
// reads: every column of a report but message_type, which only a reply
// message holds. A watcher's write reads the reports of one environment, and
// a reply message has none, so the write never needs the type.
const feedbackWatcherReportColumns = `id, environment_id, problem_key, kind, summary, summary_redactions::text, service, occurrence_count, first_seen, last_seen, first_entry_seen, file, line,
first_repository, first_commit, first_version, latest_repository, latest_commit, latest_version, state, in_inbox, source, source_label, actor_id, created_at,
closed_at, closed_by, close_reason, reopened_at, reopen_source, reopen_source_label, reopen_actor_id, linking_ended_at, fix_task_id, linking_last_attempt_at, line_progress::text, timing_result::text, fix_task_set_by, fix_task_set_at,
latest_arrived_at, fix_check_answers::text, fix_check_next_attempt_at, came_back_at,
auto_fix_occurrence, auto_fix_status, auto_fix_repository, auto_fix_queued_at, auto_fix_next_at, auto_fix_failures, auto_fix_paused_at, auto_fix_pause_reason`

// feedbackReportColumns are every column a read of a report decodes.
const feedbackReportColumns = feedbackWatcherReportColumns + `, message_type`

func queryFeedbackReports(ctx context.Context, q environmentQuerier, sql string, args ...any) ([]store.FeedbackReport, error) {
	return queryFeedbackReportRows(ctx, q, true, sql, args...)
}

// queryWatcherFeedbackReports reads reports in the order of
// feedbackWatcherReportColumns.
func queryWatcherFeedbackReports(ctx context.Context, q environmentQuerier, sql string, args ...any) ([]store.FeedbackReport, error) {
	return queryFeedbackReportRows(ctx, q, false, sql, args...)
}

func queryFeedbackReportRows(ctx context.Context, q environmentQuerier, withType bool, sql string, args ...any) ([]store.FeedbackReport, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := []store.FeedbackReport{}
	for rows.Next() {
		report, err := decodeFeedbackReport(rows, withType)
		if err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

// decodeFeedbackReportRow decodes the current row in the order of
// feedbackReportColumns. Each extra destination scans one more column that
// follows them.
func decodeFeedbackReportRow(rows pgx.Rows, extra ...any) (store.FeedbackReport, error) {
	return decodeFeedbackReport(rows, true, extra...)
}

// decodeFeedbackReport decodes the current row in the order of
// feedbackReportColumns, or of feedbackWatcherReportColumns when withType
// is false, and then the extra destinations.
func decodeFeedbackReport(rows pgx.Rows, withType bool, extra ...any) (store.FeedbackReport, error) {
	var err error
	var report store.FeedbackReport
	{
		var redactions string
		var line *int32
		var closedAt, reopenedAt, linkingEndedAt, linkingAttemptAt, fixTaskSetAt, latestArrivedAt, fixCheckNextAt, cameBackAt, autoFixQueuedAt, autoFixNextAt, autoFixPausedAt pgtype.Timestamptz
		var closedBy, closeReason, reopenSource, reopenLabel, reopenActor, fixTask, lineProgress, timingResult, fixTaskSetBy, fixCheck *string
		// A reply message holds SQL NULL as its environment and a type; a
		// watcher report holds an environment and no type
		// (component-feedback-reports invariant 35).
		var environmentID, messageType *string
		destinations := []any{&report.ID, &environmentID, &report.Key, &report.Kind, &report.Summary, &redactions, &report.Service, &report.Count,
			&report.FirstSeen, &report.LastSeen, &report.FirstEntrySeen, &report.File, &line,
			&report.First.Repository, &report.First.Commit, &report.First.Version, &report.Latest.Repository, &report.Latest.Commit, &report.Latest.Version,
			&report.State, &report.InInbox, &report.Origin.Source, &report.Origin.Label, &report.Origin.Actor, &report.CreatedAt,
			&closedAt, &closedBy, &closeReason, &reopenedAt, &reopenSource, &reopenLabel, &reopenActor, &linkingEndedAt, &fixTask, &linkingAttemptAt, &lineProgress, &timingResult, &fixTaskSetBy, &fixTaskSetAt,
			&latestArrivedAt, &fixCheck, &fixCheckNextAt, &cameBackAt,
			&report.AutoFix.Occurrence, &report.AutoFix.Status, &report.AutoFix.Repository, &autoFixQueuedAt, &autoFixNextAt, &report.AutoFix.Failures, &autoFixPausedAt, &report.AutoFix.PauseReason}
		if withType {
			destinations = append(destinations, &messageType)
		}
		if err := rows.Scan(append(destinations, extra...)...); err != nil {
			return store.FeedbackReport{}, err
		}
		if environmentID != nil {
			report.EnvironmentID = *environmentID
		}
		if messageType != nil {
			report.MessageType = *messageType
		}
		if err := store.ApplyFeedbackReportRedactions(&report, []byte(redactions)); err != nil {
			return store.FeedbackReport{}, err
		}
		report.FirstSeen, report.LastSeen = store.EnvironmentTime(report.FirstSeen), store.EnvironmentTime(report.LastSeen)
		report.FirstEntrySeen, report.CreatedAt = store.EnvironmentTime(report.FirstEntrySeen), store.EnvironmentTime(report.CreatedAt)
		if line != nil {
			report.Line = int(*line)
		}
		if closedAt.Valid && closedBy != nil && closeReason != nil {
			at := store.EnvironmentTime(closedAt.Time)
			report.ClosedAt, report.ClosedBy, report.CloseReason = &at, *closedBy, *closeReason
		}
		if reopenedAt.Valid && reopenSource != nil && reopenLabel != nil && reopenActor != nil {
			at := store.EnvironmentTime(reopenedAt.Time)
			report.ReopenedAt, report.ReopenOrigin = &at, &store.FeedbackReportOrigin{Source: *reopenSource, Label: *reopenLabel, Actor: *reopenActor}
		}
		if linkingEndedAt.Valid {
			at := store.EnvironmentTime(linkingEndedAt.Time)
			report.LinkingEndedAt = &at
		}
		if linkingAttemptAt.Valid {
			at := store.EnvironmentTime(linkingAttemptAt.Time)
			report.LinkingLastAttemptAt = &at
		}
		// The fix task is read with its actor and time, all three or none,
		// as the table's check keeps them.
		if fixTask != nil && fixTaskSetBy != nil && fixTaskSetAt.Valid {
			at := store.EnvironmentTime(fixTaskSetAt.Time)
			report.FixTaskID, report.FixTaskSetBy, report.FixTaskSetAt = *fixTask, *fixTaskSetBy, &at
		}
		report.LatestArrivedAt = optionalFeedbackReportTime(latestArrivedAt)
		report.FixCheckNextAttemptAt = optionalFeedbackReportTime(fixCheckNextAt)
		report.CameBackAt = optionalFeedbackReportTime(cameBackAt)
		report.AutoFix.QueuedAt, report.AutoFix.NextAt = optionalFeedbackReportTime(autoFixQueuedAt), optionalFeedbackReportTime(autoFixNextAt)
		report.AutoFix.PausedAt = optionalFeedbackReportTime(autoFixPausedAt)
		// The fix check is decoded once here and checked by the shared
		// rule, so a malformed entry proves nothing on every backend.
		if fixCheck != nil {
			report.FixCheck = store.ParseFeedbackFixCheck([]byte(*fixCheck))
		}
		if lineProgress != nil {
			if report.LineProgress, err = store.ParseFeedbackLineProgress([]byte(*lineProgress)); err != nil {
				return store.FeedbackReport{}, err
			}
		}
		if timingResult != nil {
			if report.TimingResult, err = store.ParseFeedbackTimingResult([]byte(*timingResult)); err != nil {
				return store.FeedbackReport{}, err
			}
		}
	}
	return report, nil
}

// optionalFeedbackReportTime is a nullable report time at the stored
// precision.
func optionalFeedbackReportTime(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	at := store.EnvironmentTime(value.Time)
	return &at
}

// CheckFeedbackReportRepositories implements store.ReportStore.
func (s *Store) CheckFeedbackReportRepositories(ctx context.Context, batch store.FeedbackReportBatch) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CheckFeedbackReportRepositories")
	repositories, err := feedbackRepositories(ctx, s.boundary, workspace(ctx))
	if err != nil {
		return translateBackendConflict(err)
	}
	return store.CheckFeedbackReportRepositories(batch, repositories)
}

// RecordFeedbackReports implements store.ReportStore. It takes the
// environment row lock and the key row lock that a signal takes, so the
// report and signal writes of one environment, the first insert included,
// run one at a time, and the open count it reads holds until it commits
// (component-feedback-reports invariants 6 and 8).
func (s *Store) RecordFeedbackReports(ctx context.Context, batch store.FeedbackReportBatch) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFeedbackReports")
	// A request without an actor is refused before any write
	// (component-persistence, Actor context).
	if _, err := store.RequireActor(ctx); err != nil {
		return nil, err
	}
	prepared, err := store.PrepareFeedbackReports(ctx, s, batch)
	if err != nil {
		return nil, err
	}
	workspaceID := workspace(ctx)
	// Only the try that commits sets created, so a retried transaction
	// reports the IDs of the reports it stored.
	var created []string
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		label, err := lockEnvironmentKey(ctx, tx, workspaceID, prepared.EnvironmentID, prepared.KeyID)
		if err != nil {
			return err
		}
		repositories, err := feedbackRepositories(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		if err := store.CheckFeedbackReportRepositories(prepared.FeedbackReportBatch, repositories); err != nil {
			return err
		}
		keys := store.FeedbackReportKeys(prepared)
		digests := make([]string, len(keys))
		for i, key := range keys {
			digests[i] = store.FeedbackReportKeyDigest(key)
		}
		// The stored reports are read under their row locks, the lock a fix
		// check's save, an act, and the linking work take, so the plan rests
		// on the rows as they stand until this request commits: no save or
		// act lands between the read and the write (component-feedback-reports
		// invariants 6 and 32). The environment row lock is taken first, as
		// every report writer that takes both takes them, and the rows are
		// locked in ID order.
		matched, err := queryWatcherFeedbackReports(ctx, tx, `SELECT `+feedbackWatcherReportColumns+` FROM feedback_reports WHERE workspace_id=$1 AND environment_id=$2 AND key_digest=ANY($3::text[]) ORDER BY id FOR UPDATE`,
			workspaceID, prepared.EnvironmentID, digests)
		if err != nil {
			return err
		}
		stored := make(map[string]store.FeedbackReport, len(matched))
		for _, report := range matched {
			stored[report.Key] = report
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM feedback_reports WHERE workspace_id=$1 AND environment_id=$2 AND state='open'`, workspaceID, prepared.EnvironmentID).Scan(&open); err != nil {
			return err
		}
		plan, err := store.PlanFeedbackReports(ctx, prepared, label, stored, open, feedbackReportIDTaken(ctx, tx, workspaceID))
		if err != nil {
			return err
		}
		// The return to the Inbox is decided in the same transaction, with
		// the merge commit of the fix task of each report that may return
		// (invariant 32).
		merges := store.FeedbackFixMerges{}
		for _, taskID := range plan.ReturnFixTasks() {
			merged, commit, err := feedbackFixMerge(ctx, tx, workspaceID, taskID)
			if err != nil {
				return err
			}
			if merged {
				merges[taskID] = commit
			}
		}
		plan.ApplyReturns(merges)
		var autoFix bool
		if err := tx.QueryRow(ctx, `SELECT auto_fix_enabled FROM environments WHERE workspace_id=$1 AND id=$2`, workspaceID, prepared.EnvironmentID).Scan(&autoFix); err != nil {
			return err
		}
		plan.QueueAutoFixes(autoFix, prepared.Entries, repositories)
		created = nil
		for _, change := range plan.Changes {
			if err := writeFeedbackReport(ctx, tx, workspaceID, change); err != nil {
				return err
			}
		}
		for _, event := range plan.Events(prepared.ArrivedAt) {
			if err := insertWorkspaceEvent(ctx, q, event); err != nil {
				return err
			}
		}
		if err := touchEnvironmentKey(ctx, tx, workspaceID, prepared.KeyID); err != nil {
			return err
		}
		created = store.CreatedFeedbackReportIDs(plan)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// feedbackReportIDTaken answers whether a stored report of the workspace
// holds an ID. Report IDs are unique in the workspace, and the environment row
// lock serializes one environment only, so the first check takes a
// transaction lock on the workspace's report IDs. It holds until the commit,
// so a report that another environment's request stores waits for it, and
// the answer stays true for this request (component-feedback-reports
// invariant 6). Every report writer takes the environment row lock first and
// this lock second, so no two writers wait on each other in a cycle.
func feedbackReportIDTaken(ctx context.Context, tx pgx.Tx, workspaceID string) store.FeedbackReportIDTaken {
	locked := false
	return func(id string) (bool, error) {
		if !locked {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "conveyor:feedback-report-ids:"+workspaceID); err != nil {
				return false, err
			}
			locked = true
		}
		var held bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM feedback_reports WHERE workspace_id=$1 AND id=$2)`, workspaceID, id).Scan(&held)
		return held, err
	}
}

// writeFeedbackReport inserts a new report or writes the members that a
// later entry changes: the count, the times, latest and the time it
// arrived, for a reopening the state, the Inbox flag, the closing, and the
// reopening, and for a return the Inbox flag and came_back_at.
func writeFeedbackReport(ctx context.Context, tx pgx.Tx, workspaceID string, change store.FeedbackReportChange) error {
	if err := writeFeedbackReportEntry(ctx, tx, workspaceID, change); err != nil {
		return err
	}
	if (change.New || change.Reopened) && change.Report.AutoFix.Occurrence > 0 {
		if err := writeFeedbackAutoFix(ctx, tx, workspaceID, change.Report); err != nil {
			return err
		}
	}
	if !change.Returned {
		return nil
	}
	return writeFeedbackReportReturn(ctx, tx, workspaceID, change.Report)
}

// writeFeedbackReportReturn writes the two members a return owns: the Inbox
// flag and came_back_at (component-feedback-reports invariant 32).
func writeFeedbackReportReturn(ctx context.Context, tx pgx.Tx, workspaceID string, r store.FeedbackReport) error {
	if r.CameBackAt == nil {
		return fmt.Errorf("return of feedback report %s: no came_back_at", r.ID)
	}
	tag, err := tx.Exec(ctx, `UPDATE feedback_reports SET in_inbox=true, came_back_at=$3 WHERE workspace_id=$1 AND id=$2`, workspaceID, r.ID, *r.CameBackAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("return of feedback report %s: %d rows changed", r.ID, tag.RowsAffected())
	}
	return nil
}

func writeFeedbackReportEntry(ctx context.Context, tx pgx.Tx, workspaceID string, change store.FeedbackReportChange) error {
	r := change.Report
	if change.New {
		var line *int
		if r.Line > 0 {
			line = &r.Line
		}
		_, err := tx.Exec(ctx, `INSERT INTO feedback_reports (workspace_id, id, environment_id, key_digest, problem_key, kind, summary, summary_redactions, service, occurrence_count,
first_seen, last_seen, first_entry_seen, file, line, first_repository, first_commit, first_version, latest_repository, latest_commit, latest_version,
state, in_inbox, source, source_label, actor_id, created_at, latest_arrived_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::text::jsonb, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28)`,
			workspaceID, r.ID, r.EnvironmentID, store.FeedbackReportKeyDigest(r.Key), r.Key, r.Kind, r.Summary, store.FeedbackReportRedactionsJSON(r.SummaryRedactions), r.Service, r.Count,
			r.FirstSeen, r.LastSeen, r.FirstEntrySeen, r.File, line, r.First.Repository, r.First.Commit, r.First.Version, r.Latest.Repository, r.Latest.Commit, r.Latest.Version,
			r.State, r.InInbox, r.Origin.Source, r.Origin.Label, r.Origin.Actor, r.CreatedAt, r.LatestArrivedAt)
		return err
	}
	if change.Reopened {
		_, err := tx.Exec(ctx, `UPDATE feedback_reports SET occurrence_count=$3, first_seen=$4, last_seen=$5, latest_repository=$6, latest_commit=$7, latest_version=$8,
state='open', in_inbox=true, closed_at=NULL, closed_by=NULL, close_reason=NULL, reopened_at=$9, reopen_source=$10, reopen_source_label=$11, reopen_actor_id=$12, latest_arrived_at=$13
WHERE workspace_id=$1 AND id=$2`,
			workspaceID, r.ID, r.Count, r.FirstSeen, r.LastSeen, r.Latest.Repository, r.Latest.Commit, r.Latest.Version,
			*r.ReopenedAt, r.ReopenOrigin.Source, r.ReopenOrigin.Label, r.ReopenOrigin.Actor, r.LatestArrivedAt)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE feedback_reports SET occurrence_count=$3, first_seen=$4, last_seen=$5, latest_repository=$6, latest_commit=$7, latest_version=$8, latest_arrived_at=$9 WHERE workspace_id=$1 AND id=$2`,
		workspaceID, r.ID, r.Count, r.FirstSeen, r.LastSeen, r.Latest.Repository, r.Latest.Commit, r.Latest.Version, r.LatestArrivedAt)
	return err
}

// ListEnvironmentFeedbackReports implements store.ReportStore.
func (s *Store) ListEnvironmentFeedbackReports(ctx context.Context, environmentID string) ([]store.FeedbackReport, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEnvironmentFeedbackReports")
	return queryFeedbackReports(ctx, s.boundary, `SELECT `+feedbackReportColumns+` FROM feedback_reports WHERE workspace_id=$1 AND environment_id=$2 ORDER BY id`, workspace(ctx), environmentID)
}
