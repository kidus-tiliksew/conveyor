package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.AutoFixStore = (*Store)(nil)

// feedbackAutoFixMigrationVersion adds the columns that the comment of migration
// 0088_feedback_auto_fix.sql names.
const feedbackAutoFixMigrationVersion = 88

var feedbackAutoFixColumns = []nullableColumn{
	{"feedback_reports", "auto_fix_occurrence", "BIGINT NOT NULL DEFAULT 0"},
	{"feedback_reports", "auto_fix_status", "VARCHAR(16) NOT NULL DEFAULT ''"},
	{"feedback_reports", "auto_fix_repository", "VARCHAR(255) NOT NULL DEFAULT ''"},
	{"feedback_reports", "auto_fix_queued_at", "DATETIME(6) NULL"},
	{"feedback_reports", "auto_fix_next_at", "DATETIME(6) NULL"},
	{"feedback_reports", "auto_fix_failures", "INT NOT NULL DEFAULT 0"},
	{"feedback_reports", "auto_fix_paused_at", "DATETIME(6) NULL"},
	{"feedback_reports", "auto_fix_pause_reason", "VARCHAR(64) NOT NULL DEFAULT ''"},
}

// migrateFeedbackAutoFix adds what is missing of the columns and their index, so
// an interrupted start can run it again.
func (s *Store) migrateFeedbackAutoFix(ctx context.Context) error {
	if err := s.addNullableColumns(ctx, feedbackAutoFixColumns...); err != nil {
		return err
	}
	var indexed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='feedback_reports' AND index_name='feedback_reports_auto_fix_idx'`).Scan(&indexed); err != nil || indexed != 0 {
		return err
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE feedback_reports ADD KEY feedback_reports_auto_fix_idx (workspace_id, auto_fix_status, auto_fix_next_at)`)
	return err
}

// writeFeedbackAutoFix stores the automatic fix state of a report. The caller
// holds the workspace environment claim.
func writeFeedbackAutoFix(ctx context.Context, tx *sql.Tx, ws string, r store.FeedbackReport) error {
	a := r.AutoFix
	_, err := activityExec(ctx, tx, ws, `UPDATE feedback_reports SET auto_fix_occurrence=?,auto_fix_status=?,auto_fix_repository=?,auto_fix_queued_at=?,auto_fix_next_at=?,auto_fix_failures=?,auto_fix_paused_at=?,auto_fix_pause_reason=? WHERE workspace_id=? AND id=?`,
		a.Occurrence, a.Status, a.Repository, a.QueuedAt, a.NextAt, a.Failures, a.PausedAt, a.PauseReason, ws, r.ID)
	return err
}

// autoFixRows is the SingleStore AutoFixRows of one transaction.
type autoFixRows struct {
	s             *Store
	ctx           context.Context
	tx            *sql.Tx
	workspace     string
	claim         environmentClaim
	report        store.FeedbackReport
	configVersion int64
	repositories  map[string]bool
	wrote         bool
}

// autoFixTx runs one act under the workspace environment claim, which every
// report write takes, and stamps its witness when the act wrote something. A
// filing locks the workspace row before the claim, so the settings stand still.
func (s *Store) autoFixTx(ctx context.Context, reportID string, settings bool, act func(*autoFixRows) error) error {
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		rows := &autoFixRows{s: s, ctx: ctx, tx: tx, workspace: ws}
		if settings {
			var configYAML string
			if err := tx.QueryRowContext(ctx, `SELECT config_version,config_yaml FROM workspaces WHERE id=? AND archived=FALSE FOR UPDATE`, ws).Scan(&rows.configVersion, &configYAML); err != nil {
				return notFound(err, "workspace %s", ws)
			}
			var err error
			if rows.repositories, err = store.EnvironmentRepositories(configYAML); err != nil {
				return err
			}
		}
		var err error
		if rows.claim, rows.report, err = lockFeedbackReport(ctx, tx, ws, reportID); err != nil {
			return err
		}
		if err := act(rows); err != nil || !rows.wrote {
			return err
		}
		return rows.claim.touchReport(ctx, tx, rows.report)
	})
}

func (r *autoFixRows) Report() store.FeedbackReport { return r.report }

const autoFixAttemptSelect = `SELECT occurrence,task_id,outcome,created_at,settled_at FROM feedback_report_auto_fix_attempts WHERE workspace_id=? AND report_id=? ORDER BY occurrence`

func (r *autoFixRows) Attempts() ([]store.AutoFixAttempt, error) {
	rows, err := r.tx.QueryContext(r.ctx, autoFixAttemptSelect, r.workspace, r.report.ID)
	if err != nil {
		return nil, err
	}
	return collectAutoFixAttempts(rows, r.report.ID)
}

func collectAutoFixAttempts(rows environmentRows, reportID string) ([]store.AutoFixAttempt, error) {
	defer rows.Close()
	attempts := []store.AutoFixAttempt{}
	for rows.Next() {
		attempt := store.AutoFixAttempt{ReportID: reportID}
		var settled sql.NullTime
		if err := rows.Scan(&attempt.Occurrence, &attempt.TaskID, &attempt.Outcome, &attempt.CreatedAt, &settled); err != nil {
			return nil, err
		}
		attempt.CreatedAt, attempt.SettledAt = store.EnvironmentTime(attempt.CreatedAt), optionalFeedbackReportTime(settled)
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}

func (r *autoFixRows) Task(id string) (store.AutoFixTask, error) {
	task := store.AutoFixTask{Exists: true}
	var state string
	err := r.tx.QueryRowContext(r.ctx, `SELECT state,COALESCE(superseded_by,'') FROM tasks WHERE workspace_id=? AND id=?`, r.workspace, id).Scan(&state, &task.SupersededBy)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AutoFixTask{}, nil
	}
	task.State = core.TaskState(state)
	return task, err
}

func (r *autoFixRows) FixMerge(taskID string) (bool, string, error) {
	return feedbackFixMerge(r.ctx, r.tx, r.workspace, taskID)
}

func (r *autoFixRows) Environment(id string) (store.Environment, bool, error) {
	environment, err := scanEnvironment(r.tx.QueryRowContext(r.ctx, `SELECT `+environmentColumns+` FROM environments WHERE workspace_id=? AND id=?`, r.workspace, id), r.workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Environment{}, false, nil
	}
	return environment, err == nil, err
}

func (r *autoFixRows) Settings() (int64, map[string]bool, error) {
	return r.configVersion, r.repositories, nil
}

func (r *autoFixRows) CreateTask(ctx context.Context, task core.Task) error {
	// No other act can know the new ID, so this lock never waits.
	if err := r.s.lockTaskOperation(ctx, r.tx, r.workspace, task.ID); err != nil {
		return err
	}
	return r.s.createTaskTx(ctx, r.tx, task, nil, store.TaskContextInput{}, nil)
}

func (r *autoFixRows) SaveAttempt(a store.AutoFixAttempt) error {
	r.wrote = true
	_, err := r.tx.ExecContext(r.ctx, `INSERT INTO feedback_report_auto_fix_attempts (workspace_id,report_id,occurrence,task_id,outcome,created_at,settled_at) VALUES (?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE task_id=VALUES(task_id),outcome=VALUES(outcome),settled_at=VALUES(settled_at)`,
		r.workspace, r.report.ID, a.Occurrence, a.TaskID, a.Outcome, a.CreatedAt, a.SettledAt)
	return err
}

func (r *autoFixRows) SaveReport(report store.FeedbackReport) error {
	r.wrote = true
	var fixTaskID, fixTaskSetBy sql.NullString
	if report.FixTaskSetAt != nil {
		fixTaskID, fixTaskSetBy = sql.NullString{String: report.FixTaskID, Valid: true}, sql.NullString{String: report.FixTaskSetBy, Valid: true}
	}
	assignments := []string{"in_inbox=?", "fix_task_id=?", "fix_task_set_by=?", "fix_task_set_at=?", "came_back_at=?"}
	if report.FixCheck == nil {
		assignments = append(assignments, "fix_check_answers=NULL")
	}
	if _, err := activityExec(r.ctx, r.tx, r.workspace, `UPDATE feedback_reports SET `+strings.Join(assignments, ",")+` WHERE workspace_id=? AND id=?`,
		report.InInbox, fixTaskID, fixTaskSetBy, report.FixTaskSetAt, report.CameBackAt, r.workspace, report.ID); err != nil {
		return err
	}
	return writeFeedbackAutoFix(r.ctx, r.tx, r.workspace, report)
}

func (r *autoFixRows) AppendAutoFixEvent(event core.Event) error {
	r.wrote = true
	return insertWorkspaceEvent(r.ctx, r.tx, event)
}

// ListDueAutoFixes implements store.AutoFixStore.
func (s *Store) ListDueAutoFixes(ctx context.Context, now time.Time, limit int) ([]store.AutoFixCandidate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDueAutoFixes")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT id,environment_id,problem_key,auto_fix_occurrence,auto_fix_repository FROM feedback_reports
WHERE workspace_id=? AND auto_fix_status='pending' AND auto_fix_next_at <= ? ORDER BY auto_fix_next_at, id LIMIT ?`, ws, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := []store.AutoFixCandidate{}
	for rows.Next() {
		var c store.AutoFixCandidate
		if err := rows.Scan(&c.ReportID, &c.EnvironmentID, &c.Key, &c.Occurrence, &c.Repository); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

// ListEndedAutoFixReports implements store.AutoFixStore. It selects only the
// attempts that settle, so merged fixes that hold never fill the page.
func (s *Store) ListEndedAutoFixReports(ctx context.Context, limit int) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEndedAutoFixReports")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT a.report_id FROM feedback_report_auto_fix_attempts a
JOIN feedback_reports r ON r.workspace_id=a.workspace_id AND r.id=a.report_id
JOIN tasks t ON t.workspace_id=a.workspace_id AND t.id=a.task_id
WHERE a.workspace_id=? AND a.outcome='' AND (t.state='closed' OR (t.state='merged' AND r.fix_task_id=a.task_id AND r.came_back_at IS NOT NULL))
GROUP BY a.report_id ORDER BY MIN(a.created_at), a.report_id LIMIT ?`, ws, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SettleAutoFixes implements store.AutoFixStore.
func (s *Store) SettleAutoFixes(ctx context.Context, reportID string, now time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SettleAutoFixes")
	if _, err := store.RequireActor(ctx); err != nil {
		return false, err
	}
	changed := false
	err := s.autoFixTx(ctx, reportID, false, func(rows *autoFixRows) (err error) {
		changed, err = store.SettleAutoFixes(rows, now)
		return err
	})
	return changed && err == nil, err
}

// FileAutoFix implements store.AutoFixStore.
func (s *Store) FileAutoFix(ctx context.Context, filing store.AutoFixFiling) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "FileAutoFix")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return "", err
	}
	if err := store.CheckAutoFixFiling(actor, documentWorkspace(ctx), filing); err != nil {
		return "", err
	}
	result := ""
	err = s.autoFixTx(ctx, filing.ReportID, true, func(rows *autoFixRows) (err error) {
		result, err = store.FileAutoFix(ctx, rows, filing)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("file an automatic fix for report %s: %w", filing.ReportID, err)
	}
	return result, nil
}

// DeferAutoFix implements store.AutoFixStore.
func (s *Store) DeferAutoFix(ctx context.Context, reportID string, occurrence int64, next time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "DeferAutoFix")
	if _, err := store.RequireActor(ctx); err != nil {
		return err
	}
	return s.autoFixTx(ctx, reportID, false, func(rows *autoFixRows) error {
		if rows.report.AutoFix.Status != store.AutoFixPending || rows.report.AutoFix.Occurrence != occurrence {
			return nil
		}
		at := store.EnvironmentTime(next)
		rows.report.AutoFix.NextAt, rows.wrote = &at, true
		return writeFeedbackAutoFix(ctx, rows.tx, rows.workspace, rows.report)
	})
}

// ListAutoFixAttempts implements store.AutoFixStore.
func (s *Store) ListAutoFixAttempts(ctx context.Context, reportID string) ([]store.AutoFixAttempt, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListAutoFixAttempts")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, autoFixAttemptSelect, ws, reportID)
	if err != nil {
		return nil, err
	}
	return collectAutoFixAttempts(rows, reportID)
}
