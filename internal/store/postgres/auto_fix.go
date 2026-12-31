package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.AutoFixStore = (*Store)(nil)

// writeFeedbackAutoFix stores the automatic fix state of a report whose row the
// transaction holds.
func writeFeedbackAutoFix(ctx context.Context, tx pgx.Tx, workspaceID string, r store.FeedbackReport) error {
	a := r.AutoFix
	_, err := tx.Exec(ctx, `UPDATE feedback_reports SET auto_fix_occurrence=$3, auto_fix_status=$4, auto_fix_repository=$5, auto_fix_queued_at=$6, auto_fix_next_at=$7, auto_fix_failures=$8, auto_fix_paused_at=$9, auto_fix_pause_reason=$10 WHERE workspace_id=$1 AND id=$2`,
		workspaceID, r.ID, a.Occurrence, a.Status, a.Repository, a.QueuedAt, a.NextAt, a.Failures, a.PausedAt, a.PauseReason)
	return err
}

// autoFixRows is the PostgreSQL AutoFixRows of one transaction.
type autoFixRows struct {
	s             *Store
	ctx           context.Context
	tx            pgx.Tx
	q             *db.Queries
	workspace     string
	report        store.FeedbackReport
	configVersion int64
	repositories  map[string]bool
}

// lockAutoFixRows takes the locks in the order of every other report write: the
// environment, then the report. A settings write and an environment write take the
// workspace row before both, so a filing reads that row first.
func (s *Store) lockAutoFixRows(ctx context.Context, tx pgx.Tx, q *db.Queries, reportID string, settings bool) (*autoFixRows, error) {
	rows := &autoFixRows{s: s, ctx: ctx, tx: tx, q: q, workspace: workspace(ctx)}
	if settings {
		var configYAML string
		if err := tx.QueryRow(ctx, `SELECT config_version, config_yaml FROM workspaces WHERE id=$1 AND NOT archived FOR SHARE`, rows.workspace).Scan(&rows.configVersion, &configYAML); err != nil {
			return nil, notFound(err, "workspace %s", rows.workspace)
		}
		var err error
		if rows.repositories, err = store.EnvironmentRepositories(configYAML); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM environments WHERE workspace_id=$1 AND id=(SELECT environment_id FROM feedback_reports WHERE workspace_id=$1 AND id=$2) FOR NO KEY UPDATE`, rows.workspace, reportID); err != nil {
		return nil, err
	}
	var err error
	rows.report, err = lockFeedbackReport(ctx, tx, rows.workspace, reportID)
	return rows, err
}

func (r *autoFixRows) Report() store.FeedbackReport { return r.report }

func (r *autoFixRows) Attempts() ([]store.AutoFixAttempt, error) {
	return queryAutoFixAttempts(r.ctx, r.tx, r.workspace, r.report.ID)
}

func queryAutoFixAttempts(ctx context.Context, q environmentQuerier, workspaceID, reportID string) ([]store.AutoFixAttempt, error) {
	rows, err := q.Query(ctx, `SELECT occurrence, task_id, outcome, created_at, settled_at FROM feedback_report_auto_fix_attempts WHERE workspace_id=$1 AND report_id=$2 ORDER BY occurrence`, workspaceID, reportID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attempts := []store.AutoFixAttempt{}
	for rows.Next() {
		attempt := store.AutoFixAttempt{ReportID: reportID}
		var settled pgtype.Timestamptz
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
	err := r.tx.QueryRow(r.ctx, `SELECT state, COALESCE(superseded_by, '') FROM tasks WHERE workspace_id=$1 AND id=$2`, r.workspace, id).Scan(&state, &task.SupersededBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.AutoFixTask{}, nil
	}
	task.State = core.TaskState(state)
	return task, err
}

func (r *autoFixRows) FixMerge(taskID string) (bool, string, error) {
	return feedbackFixMerge(r.ctx, r.tx, r.workspace, taskID)
}

func (r *autoFixRows) Environment(id string) (store.Environment, bool, error) {
	environment, err := scanEnvironment(r.tx.QueryRow(r.ctx, `SELECT `+environmentColumns+` FROM environments WHERE workspace_id=$1 AND id=$2`, r.workspace, id), r.workspace)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Environment{}, false, nil
	}
	return environment, err == nil, err
}

func (r *autoFixRows) Settings() (int64, map[string]bool, error) {
	return r.configVersion, r.repositories, nil
}

func (r *autoFixRows) CreateTask(ctx context.Context, task core.Task) error {
	return r.s.createTaskTx(ctx, r.tx, r.q, task, nil, store.TaskContextInput{}, nil)
}

func (r *autoFixRows) SaveAttempt(a store.AutoFixAttempt) error {
	_, err := r.tx.Exec(r.ctx, `INSERT INTO feedback_report_auto_fix_attempts (workspace_id, report_id, occurrence, task_id, outcome, created_at, settled_at) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (workspace_id, report_id, occurrence) DO UPDATE SET task_id=EXCLUDED.task_id, outcome=EXCLUDED.outcome, settled_at=EXCLUDED.settled_at`,
		r.workspace, r.report.ID, a.Occurrence, a.TaskID, a.Outcome, a.CreatedAt, a.SettledAt)
	return err
}

func (r *autoFixRows) SaveReport(report store.FeedbackReport) error {
	var fixTaskID, fixTaskSetBy *string
	if report.FixTaskSetAt != nil {
		fixTaskID, fixTaskSetBy = &report.FixTaskID, &report.FixTaskSetBy
	}
	if _, err := r.tx.Exec(r.ctx, `UPDATE feedback_reports SET in_inbox=$3, fix_task_id=$4, fix_task_set_by=$5, fix_task_set_at=$6, came_back_at=$7, fix_check_answers=CASE WHEN $8::boolean THEN NULL ELSE fix_check_answers END WHERE workspace_id=$1 AND id=$2`,
		r.workspace, report.ID, report.InInbox, fixTaskID, fixTaskSetBy, report.FixTaskSetAt, report.CameBackAt, report.FixCheck == nil); err != nil {
		return err
	}
	return writeFeedbackAutoFix(r.ctx, r.tx, r.workspace, report)
}

func (r *autoFixRows) AppendAutoFixEvent(event core.Event) error {
	return insertWorkspaceEvent(r.ctx, r.q, event)
}

// ListDueAutoFixes implements store.AutoFixStore.
func (s *Store) ListDueAutoFixes(ctx context.Context, now time.Time, limit int) ([]store.AutoFixCandidate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDueAutoFixes")
	rows, err := s.boundary.Query(ctx, `SELECT id, environment_id, problem_key, auto_fix_occurrence, auto_fix_repository FROM feedback_reports
WHERE workspace_id=$1 AND auto_fix_status='pending' AND auto_fix_next_at <= $2 ORDER BY auto_fix_next_at, id LIMIT $3`, workspace(ctx), now.UTC(), limit)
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
	rows, err := s.boundary.Query(ctx, `SELECT a.report_id FROM feedback_report_auto_fix_attempts a
JOIN feedback_reports r ON r.workspace_id=a.workspace_id AND r.id=a.report_id
JOIN tasks t ON t.workspace_id=a.workspace_id AND t.id=a.task_id
WHERE a.workspace_id=$1 AND a.outcome='' AND (t.state='closed' OR (t.state='merged' AND r.fix_task_id=a.task_id AND r.came_back_at IS NOT NULL))
GROUP BY a.report_id ORDER BY min(a.created_at), a.report_id LIMIT $2`, workspace(ctx), limit)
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
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		rows, err := s.lockAutoFixRows(ctx, tx, q, reportID, false)
		if err != nil {
			return err
		}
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
	if err := store.CheckAutoFixFiling(actor, workspace(ctx), filing); err != nil {
		return "", err
	}
	result := ""
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		rows, err := s.lockAutoFixRows(ctx, tx, q, filing.ReportID, true)
		if err != nil {
			return err
		}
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
	return s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		_, err := tx.Exec(ctx, `UPDATE feedback_reports SET auto_fix_next_at=$4 WHERE workspace_id=$1 AND id=$2 AND auto_fix_status='pending' AND auto_fix_occurrence=$3`, workspace(ctx), reportID, occurrence, store.EnvironmentTime(next))
		return err
	})
}

// ListAutoFixAttempts implements store.AutoFixStore.
func (s *Store) ListAutoFixAttempts(ctx context.Context, reportID string) ([]store.AutoFixAttempt, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListAutoFixAttempts")
	return queryAutoFixAttempts(ctx, s.boundary, workspace(ctx), reportID)
}

// NextAutoFix implements store.AutoFixStore.
func (s *Store) NextAutoFix(ctx context.Context) (time.Time, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "NextAutoFix")
	var next pgtype.Timestamptz
	err := s.boundary.QueryRow(ctx, `SELECT min(auto_fix_next_at) FROM feedback_reports WHERE workspace_id=$1 AND auto_fix_status='pending'`, workspace(ctx)).Scan(&next)
	return next.Time.UTC(), next.Valid, err
}
