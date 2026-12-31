package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.ReportStore = (*Store)(nil)

// feedbackWatcherReportColumns are the columns a watcher's report write
// reads: every column of a report but message_type, which only a reply
// message holds. A watcher's write reads the reports of one environment, and
// a reply message has none, so the write never needs the type.
const feedbackWatcherReportColumns = `id,environment_id,problem_key,kind,summary,summary_redactions,service,occurrence_count,first_seen,last_seen,first_entry_seen,file,line,
first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,state,in_inbox,source,source_label,actor_id,created_at,
closed_at,closed_by,close_reason,reopened_at,reopen_source,reopen_source_label,reopen_actor_id,linking_ended_at,fix_task_id,linking_last_attempt_at,line_progress,timing_result,fix_task_set_by,fix_task_set_at,
latest_arrived_at,fix_check_answers,fix_check_next_attempt_at,came_back_at,
auto_fix_occurrence,auto_fix_status,auto_fix_repository,auto_fix_queued_at,auto_fix_next_at,auto_fix_failures,auto_fix_paused_at,auto_fix_pause_reason`

// feedbackReportColumns are every column a read of a report decodes.
const feedbackReportColumns = feedbackWatcherReportColumns + `,message_type`

func collectFeedbackReports(rows environmentRows) ([]store.FeedbackReport, error) {
	return collectFeedbackReportRows(rows, true)
}

// collectWatcherFeedbackReports reads reports in the order of
// feedbackWatcherReportColumns.
func collectWatcherFeedbackReports(rows environmentRows) ([]store.FeedbackReport, error) {
	return collectFeedbackReportRows(rows, false)
}

func collectFeedbackReportRows(rows environmentRows, withType bool) ([]store.FeedbackReport, error) {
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
func decodeFeedbackReportRow(rows environmentRows, extra ...any) (store.FeedbackReport, error) {
	return decodeFeedbackReport(rows, true, extra...)
}

// decodeFeedbackReport decodes the current row in the order of
// feedbackReportColumns, or of feedbackWatcherReportColumns when withType
// is false, and then the extra destinations.
func decodeFeedbackReport(rows environmentRows, withType bool, extra ...any) (store.FeedbackReport, error) {
	var report store.FeedbackReport
	{
		var redactions string
		var line sql.NullInt64
		var closedAt, reopenedAt, linkingEndedAt, linkingAttemptAt, fixTaskSetAt, latestArrivedAt, fixCheckNextAt, cameBackAt, autoFixQueuedAt, autoFixNextAt, autoFixPausedAt sql.NullTime
		var closedBy, closeReason, reopenSource, reopenLabel, reopenActor, fixTask, lineProgress, timingResult, fixTaskSetBy, fixCheck sql.NullString
		// A reply message holds the empty string as its environment, which
		// decodes as no environment, and a type (component-feedback-reports
		// invariant 35; feature-production-feedback-people PE-2).
		var messageType sql.NullString
		destinations := []any{&report.ID, &report.EnvironmentID, &report.Key, &report.Kind, &report.Summary, &redactions, &report.Service, &report.Count,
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
		report.MessageType = messageType.String
		if err := store.ApplyFeedbackReportRedactions(&report, []byte(redactions)); err != nil {
			return store.FeedbackReport{}, err
		}
		report.FirstSeen, report.LastSeen = store.EnvironmentTime(report.FirstSeen), store.EnvironmentTime(report.LastSeen)
		report.FirstEntrySeen, report.CreatedAt = store.EnvironmentTime(report.FirstEntrySeen), store.EnvironmentTime(report.CreatedAt)
		if line.Valid {
			report.Line = int(line.Int64)
		}
		if closedAt.Valid && closedBy.Valid && closeReason.Valid {
			at := store.EnvironmentTime(closedAt.Time)
			report.ClosedAt, report.ClosedBy, report.CloseReason = &at, closedBy.String, closeReason.String
		}
		if reopenedAt.Valid && reopenSource.Valid && reopenLabel.Valid && reopenActor.Valid {
			at := store.EnvironmentTime(reopenedAt.Time)
			report.ReopenedAt, report.ReopenOrigin = &at, &store.FeedbackReportOrigin{Source: reopenSource.String, Label: reopenLabel.String, Actor: reopenActor.String}
		}
		if linkingEndedAt.Valid {
			at := store.EnvironmentTime(linkingEndedAt.Time)
			report.LinkingEndedAt = &at
		}
		if linkingAttemptAt.Valid {
			at := store.EnvironmentTime(linkingAttemptAt.Time)
			report.LinkingLastAttemptAt = &at
		}
		// The fix task is read with its actor and time, all three or none.
		// The writer keeps them together, and a row that holds only some of
		// them names no fix task.
		if fixTask.Valid && fixTaskSetBy.Valid && fixTaskSetAt.Valid {
			at := store.EnvironmentTime(fixTaskSetAt.Time)
			report.FixTaskID, report.FixTaskSetBy, report.FixTaskSetAt = fixTask.String, fixTaskSetBy.String, &at
		}
		report.LatestArrivedAt = optionalFeedbackReportTime(latestArrivedAt)
		report.FixCheckNextAttemptAt = optionalFeedbackReportTime(fixCheckNextAt)
		report.CameBackAt = optionalFeedbackReportTime(cameBackAt)
		report.AutoFix.QueuedAt, report.AutoFix.NextAt = optionalFeedbackReportTime(autoFixQueuedAt), optionalFeedbackReportTime(autoFixNextAt)
		report.AutoFix.PausedAt = optionalFeedbackReportTime(autoFixPausedAt)
		// The fix check is decoded once here and checked by the shared
		// rule, so a malformed entry proves nothing on every backend.
		if fixCheck.Valid {
			report.FixCheck = store.ParseFeedbackFixCheck([]byte(fixCheck.String))
		}
		var err error
		if lineProgress.Valid {
			if report.LineProgress, err = store.ParseFeedbackLineProgress([]byte(lineProgress.String)); err != nil {
				return store.FeedbackReport{}, err
			}
		}
		if timingResult.Valid {
			if report.TimingResult, err = store.ParseFeedbackTimingResult([]byte(timingResult.String)); err != nil {
				return store.FeedbackReport{}, err
			}
		}
	}
	return report, nil
}

// optionalFeedbackReportTime is a nullable report time at the stored
// precision.
func optionalFeedbackReportTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	at := store.EnvironmentTime(value.Time)
	return &at
}

// CheckFeedbackReportRepositories implements store.ReportStore.
func (s *Store) CheckFeedbackReportRepositories(ctx context.Context, batch store.FeedbackReportBatch) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CheckFeedbackReportRepositories")
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	var configYAML string
	err = backendRow(ctx, s.db, `SELECT config_yaml FROM workspaces WHERE id=?`, ws).Scan(&configYAML)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: workspace %s", store.ErrNotFound, ws)
	}
	if err != nil {
		return translateBackendConflict(err)
	}
	repositories, err := store.EnvironmentRepositories(configYAML)
	if err != nil {
		return err
	}
	return store.CheckFeedbackReportRepositories(batch, repositories)
}

// RecordFeedbackReports implements store.ReportStore. It holds the workspace
// environment claim that a signal, an archive, and a revocation take, waits
// until the last holder's writes are visible, and stamps the environment row
// as its own witness. The report table shares the shard key of that row, so
// a later holder sees every row this request wrote, and the open count it
// reads holds until it commits (component-feedback-reports invariants 6 and
// 8; component-persistence invariant 8).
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	// SingleStore has no CHECK constraint, so the store holds the reference.
	if prepared.EnvironmentID == "" || prepared.KeyID == "" {
		return nil, store.ErrInvalidEnvironmentKey
	}
	// Only the try that commits sets created, so a retried transaction
	// reports the IDs of the reports it stored.
	var created []string
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimEnvironments(ctx, tx, ws)
		if err != nil {
			return err
		}
		label, err := environmentKeyLabel(ctx, tx, ws, prepared.EnvironmentID, prepared.KeyID)
		if err != nil {
			return err
		}
		repositories, err := environmentRepositoriesTx(ctx, tx, ws)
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
		list, args := feedbackList(digests)
		rows, err := tx.QueryContext(ctx, `SELECT `+feedbackWatcherReportColumns+` FROM feedback_reports WHERE workspace_id=? AND environment_id=? AND key_digest IN (`+list+`)`,
			append([]any{ws, prepared.EnvironmentID}, args...)...)
		if err != nil {
			return err
		}
		matched, err := collectWatcherFeedbackReports(rows)
		if err != nil {
			return err
		}
		stored := make(map[string]store.FeedbackReport, len(matched))
		for _, report := range matched {
			stored[report.Key] = report
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback_reports WHERE workspace_id=? AND environment_id=? AND state='open'`, ws, prepared.EnvironmentID).Scan(&open); err != nil {
			return err
		}
		// Report IDs are unique in the workspace. The workspace environment
		// claim serializes the report writes of every environment of the
		// workspace, so the answer holds until this request commits
		// (component-feedback-reports invariant 6).
		taken := func(id string) (bool, error) {
			var count int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback_reports WHERE workspace_id=? AND id=?`, ws, id).Scan(&count)
			return count > 0, err
		}
		plan, err := store.PlanFeedbackReports(ctx, prepared, label, stored, open, taken)
		if err != nil {
			return err
		}
		// The return to the Inbox is decided under the same claim, with the
		// merge commit of the fix task of each report that may return
		// (component-feedback-reports invariant 32).
		merges := store.FeedbackFixMerges{}
		for _, taskID := range plan.ReturnFixTasks() {
			merged, commit, err := feedbackFixMerge(ctx, tx, ws, taskID)
			if err != nil {
				return err
			}
			if merged {
				merges[taskID] = commit
			}
		}
		plan.ApplyReturns(merges)
		var autoFix bool
		if err := tx.QueryRowContext(ctx, `SELECT auto_fix_enabled FROM environments WHERE workspace_id=? AND id=?`, ws, prepared.EnvironmentID).Scan(&autoFix); err != nil {
			return err
		}
		plan.QueueAutoFixes(autoFix, prepared.Entries, repositories)
		created = nil
		for _, change := range plan.Changes {
			if err := writeFeedbackReport(ctx, tx, ws, change); err != nil {
				return err
			}
		}
		for _, event := range plan.Events(prepared.ArrivedAt) {
			if err := insertWorkspaceEvent(ctx, tx, event); err != nil {
				return err
			}
		}
		if err := touchEnvironmentKey(ctx, tx, ws, prepared.KeyID); err != nil {
			return err
		}
		if err := claim.touchEnvironment(ctx, tx, prepared.EnvironmentID); err != nil {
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

// writeFeedbackReport inserts a new report or writes the members that a
// later entry changes: the count, the times, latest, for a reopening the
// state, the Inbox flag, the closing, and the reopening, and for a return
// the Inbox flag and came_back_at.
func writeFeedbackReport(ctx context.Context, tx *sql.Tx, ws string, change store.FeedbackReportChange) error {
	if err := writeFeedbackReportEntry(ctx, tx, ws, change); err != nil {
		return err
	}
	if (change.New || change.Reopened) && change.Report.AutoFix.Occurrence > 0 {
		if err := writeFeedbackAutoFix(ctx, tx, ws, change.Report); err != nil {
			return err
		}
	}
	if !change.Returned {
		return nil
	}
	return writeFeedbackReportReturn(ctx, tx, ws, change.Report)
}

// writeFeedbackReportReturn writes the two members a return owns: the Inbox
// flag and came_back_at (component-feedback-reports invariant 32).
func writeFeedbackReportReturn(ctx context.Context, tx *sql.Tx, ws string, r store.FeedbackReport) error {
	if r.CameBackAt == nil {
		return fmt.Errorf("return of feedback report %s: no came_back_at", r.ID)
	}
	_, err := activityExec(ctx, tx, ws, `UPDATE feedback_reports SET in_inbox=1,came_back_at=? WHERE workspace_id=? AND id=?`, *r.CameBackAt, ws, r.ID)
	return err
}

func writeFeedbackReportEntry(ctx context.Context, tx *sql.Tx, ws string, change store.FeedbackReportChange) error {
	r := change.Report
	if change.New {
		var line any
		if r.Line > 0 {
			line = r.Line
		}
		_, err := activityExec(ctx, tx, ws, `INSERT INTO feedback_reports (workspace_id,id,environment_id,key_digest,problem_key,kind,summary,summary_redactions,service,occurrence_count,
first_seen,last_seen,first_entry_seen,file,line,first_repository,first_commit,first_version,latest_repository,latest_commit,latest_version,
state,in_inbox,source,source_label,actor_id,created_at,latest_arrived_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ws, r.ID, r.EnvironmentID, store.FeedbackReportKeyDigest(r.Key), r.Key, r.Kind, r.Summary, store.FeedbackReportRedactionsJSON(r.SummaryRedactions), r.Service, r.Count,
			r.FirstSeen, r.LastSeen, r.FirstEntrySeen, r.File, line, r.First.Repository, r.First.Commit, r.First.Version, r.Latest.Repository, r.Latest.Commit, r.Latest.Version,
			r.State, r.InInbox, r.Origin.Source, r.Origin.Label, r.Origin.Actor, r.CreatedAt, r.LatestArrivedAt)
		return err
	}
	if change.Reopened {
		_, err := activityExec(ctx, tx, ws, `UPDATE feedback_reports SET occurrence_count=?,first_seen=?,last_seen=?,latest_repository=?,latest_commit=?,latest_version=?,
state='open',in_inbox=1,closed_at=NULL,closed_by=NULL,close_reason=NULL,reopened_at=?,reopen_source=?,reopen_source_label=?,reopen_actor_id=?,latest_arrived_at=? WHERE workspace_id=? AND id=?`,
			r.Count, r.FirstSeen, r.LastSeen, r.Latest.Repository, r.Latest.Commit, r.Latest.Version,
			*r.ReopenedAt, r.ReopenOrigin.Source, r.ReopenOrigin.Label, r.ReopenOrigin.Actor, r.LatestArrivedAt, ws, r.ID)
		return err
	}
	_, err := activityExec(ctx, tx, ws, `UPDATE feedback_reports SET occurrence_count=?,first_seen=?,last_seen=?,latest_repository=?,latest_commit=?,latest_version=?,latest_arrived_at=? WHERE workspace_id=? AND id=?`,
		r.Count, r.FirstSeen, r.LastSeen, r.Latest.Repository, r.Latest.Commit, r.Latest.Version, r.LatestArrivedAt, ws, r.ID)
	return err
}

// ListEnvironmentFeedbackReports implements store.ReportStore.
func (s *Store) ListEnvironmentFeedbackReports(ctx context.Context, environmentID string) ([]store.FeedbackReport, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEnvironmentFeedbackReports")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT `+feedbackReportColumns+` FROM feedback_reports WHERE workspace_id=? AND environment_id=? ORDER BY id`, ws, environmentID)
	if err != nil {
		return nil, err
	}
	return collectFeedbackReports(rows)
}
