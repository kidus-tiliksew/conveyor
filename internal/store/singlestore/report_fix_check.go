package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.ReportFixCheckStore = (*Store)(nil)

// feedbackReportFixCheckMigrationVersion is the migration whose Go step adds
// the columns and the index of the fix check (feature-production-feedback-fixes
// FX-1).
const feedbackReportFixCheckMigrationVersion = 55

var feedbackReportFixCheckColumns = []nullableColumn{
	{"feedback_reports", "latest_arrived_at", "DATETIME(6) NULL"},
	{"feedback_reports", "fix_check_answers", "JSON NULL"},
	{"feedback_reports", "fix_check_next_attempt_at", "DATETIME(6) NULL"},
	{"feedback_reports", "came_back_at", "DATETIME(6) NULL"},
}

// ClaimFeedbackFixCheck implements store.ReportFixCheckStore under the
// workspace environment claim, the lock every report write of the workspace
// takes.
func (s *Store) ClaimFeedbackFixCheck(ctx context.Context, claim store.FeedbackFixCheckClaim) (store.FeedbackReport, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimFeedbackFixCheck")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.FeedbackReport{}, false, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.FeedbackReport{}, false, err
	}
	var report store.FeedbackReport
	claimed := false
	waited := time.Now()
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		claimed = false
		lock, locked, err := lockFeedbackReport(ctx, tx, ws, claim.ReportID)
		if err != nil {
			return err
		}
		report = locked
		// The claim decides and records at the moment it holds the
		// workspace environment claim.
		current := claim
		current.Now = store.FeedbackFixLockedTime(claim.Now, waited)
		if !store.FeedbackFixCheckClaimable(report, current) {
			return nil
		}
		next := store.FeedbackFixCheckNextAttempt(current.Now)
		if _, err := tx.ExecContext(ctx, `UPDATE feedback_reports SET fix_check_next_attempt_at=? WHERE workspace_id=? AND id=?`, next, ws, claim.ReportID); err != nil {
			return err
		}
		if err := lock.touchEnvironment(ctx, tx, report.EnvironmentID); err != nil {
			return err
		}
		report.FixCheckNextAttemptAt, claimed = &next, true
		return nil
	})
	if err != nil {
		return store.FeedbackReport{}, false, err
	}
	return report, claimed, nil
}

// feedbackFixMerge reads, in the transaction, whether a task of the workspace
// is merged and the commit of its latest merge.confirmed or merge.reconciled
// event, chosen as ListFeedbackMergedTasks chooses it: the latest event time,
// then the highest event ID, before its commit is checked. The member arrives
// as its raw JSON and is decoded once by the shared decoder
// (component-production-feedback invariant 26).
func feedbackFixMerge(ctx context.Context, tx *sql.Tx, ws, taskID string) (bool, string, error) {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if core.TaskState(state) != core.TaskMerged {
		return false, "", nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(JSON_EXTRACT_JSON(payload_json,'merge_commit_sha'),''),at,id FROM events_columnstore WHERE workspace_id=? AND task_id=? AND kind IN ('merge.confirmed','merge.reconciled')`, ws, taskID)
	if err != nil {
		return false, "", err
	}
	defer rows.Close()
	found := false
	var latestSHA string
	var latestAt time.Time
	var latestID int64
	for rows.Next() {
		var sha string
		var at time.Time
		var id int64
		if err := rows.Scan(&sha, &at, &id); err != nil {
			return false, "", err
		}
		if !found || at.After(latestAt) || (at.Equal(latestAt) && id > latestID) {
			found, latestSHA, latestAt, latestID = true, sha, at, id
		}
	}
	if err := rows.Err(); err != nil {
		return false, "", err
	}
	return true, store.FeedbackMergeCommitJSON(latestSHA), nil
}

// SaveFeedbackFixCheck implements store.ReportFixCheckStore. The guard reads
// the report under the workspace environment claim and the fix task's latest
// merge event in the same transaction.
func (s *Store) SaveFeedbackFixCheck(ctx context.Context, save store.FeedbackFixCheckSave) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SaveFeedbackFixCheck")
	if _, err := store.RequireActor(ctx); err != nil {
		return false, err
	}
	entry, err := store.NormalizeFeedbackFixCheckSave(save)
	if err != nil {
		return false, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return false, err
	}
	applied := false
	waited := time.Now()
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		applied = false
		lock, report, err := lockFeedbackReport(ctx, tx, ws, save.ReportID)
		if err != nil {
			return err
		}
		// The save records and drops expired reasons at the moment it
		// holds the workspace environment claim.
		at := store.FeedbackFixLockedTime(save.At, waited)
		current := entry
		current.At = store.FeedbackFixEntryTime(at)
		merged, commit, err := feedbackFixMerge(ctx, tx, ws, report.FixTaskID)
		if err != nil {
			return err
		}
		write := store.PlanFeedbackFixCheckSave(report, save, current, merged, commit, at)
		if !write.Applied {
			return nil
		}
		if write.Changed {
			if _, err := tx.ExecContext(ctx, `UPDATE feedback_reports SET fix_check_answers=? WHERE workspace_id=? AND id=?`, store.FeedbackFixCheckJSON(write.Check), ws, report.ID); err != nil {
				return err
			}
		}
		// A return writes the Inbox flag and came_back_at and appends its
		// event in the same transaction, so a failed append writes nothing
		// (component-feedback-reports invariant 32).
		if write.Returned {
			if err := writeFeedbackReportReturn(ctx, tx, ws, write.Report); err != nil {
				return err
			}
			if err := insertWorkspaceEvent(ctx, tx, write.Event); err != nil {
				return err
			}
		}
		if write.Changed || write.Returned {
			if err := lock.touchEnvironment(ctx, tx, report.EnvironmentID); err != nil {
				return err
			}
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// ListDueFeedbackFixChecks implements store.ReportFixCheckStore. The query
// keeps the workspace, the environment, and, for a report request, the
// digests of its problem keys, and selects the reports with a fix task whose
// next attempt time has passed, with now rounded up to the stored
// microsecond so it drops no report the exact rule admits. The shared rule
// then decides each one against the merge facts of its fix task, read by ID.
func (s *Store) ListDueFeedbackFixChecks(ctx context.Context, query store.FeedbackFixCheckDueQuery) ([]store.FeedbackReport, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDueFeedbackFixChecks")
	digests, err := store.NormalizeFeedbackFixCheckDueQuery(query)
	if err != nil {
		return nil, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	bound := store.EnvironmentTime(query.Now).Add(time.Microsecond)
	sqlText := `SELECT ` + feedbackReportColumns + ` FROM feedback_reports
WHERE workspace_id=? AND environment_id=? AND fix_task_id IS NOT NULL AND (fix_check_next_attempt_at IS NULL OR fix_check_next_attempt_at <= ?)`
	args := []any{ws, query.EnvironmentID, bound}
	if !query.WholeEnvironment {
		list, values := feedbackList(digests)
		sqlText += ` AND key_digest IN (` + list + `)`
		args = append(args, values...)
	}
	rows, err := documentRows(ctx, s.db, sqlText+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	candidates, err := collectFeedbackReports(rows)
	if err != nil {
		return nil, err
	}
	ids := store.FeedbackFixTaskIDs(candidates)
	if len(ids) == 0 {
		return []store.FeedbackReport{}, nil
	}
	merged, err := s.ListFeedbackMergedTasks(ctx, store.FeedbackMergedTaskQuery{TaskIDs: ids})
	if err != nil {
		return nil, err
	}
	return store.DueFeedbackFixChecks(candidates, merged, query.Now), nil
}
