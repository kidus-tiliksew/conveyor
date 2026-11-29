package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.ReportFixCheckStore = (*Store)(nil)

// ClaimFeedbackFixCheck implements store.ReportFixCheckStore under the report
// row lock, the lock a report entry, an act, and the linking work take.
func (s *Store) ClaimFeedbackFixCheck(ctx context.Context, claim store.FeedbackFixCheckClaim) (store.FeedbackReport, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimFeedbackFixCheck")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.FeedbackReport{}, false, err
	}
	workspaceID := workspace(ctx)
	var report store.FeedbackReport
	claimed := false
	waited := time.Now()
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		var err error
		claimed = false
		report, err = lockFeedbackReport(ctx, tx, workspaceID, claim.ReportID)
		if err != nil {
			return err
		}
		// The claim decides and records at the moment it holds the row
		// lock.
		locked := claim
		locked.Now = store.FeedbackFixLockedTime(claim.Now, waited)
		if !store.FeedbackFixCheckClaimable(report, locked) {
			return nil
		}
		next := store.FeedbackFixCheckNextAttempt(locked.Now)
		tag, err := tx.Exec(ctx, `UPDATE feedback_reports SET fix_check_next_attempt_at=$3 WHERE workspace_id=$1 AND id=$2`, workspaceID, claim.ReportID, next)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("claim the fix check of feedback report %s: %d rows changed", claim.ReportID, tag.RowsAffected())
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
// event, ordered as ListFeedbackMergedTasks orders it: by event time and then
// event ID. The member arrives as its raw JSON text and is decoded once by the
// shared decoder (component-production-feedback invariant 26).
func feedbackFixMerge(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) (bool, string, error) {
	var state, sha string
	err := tx.QueryRow(ctx, `SELECT t.state, COALESCE((
  SELECT (e.payload_json->'merge_commit_sha')::text FROM events e
  WHERE e.workspace_id=t.workspace_id AND e.task_id=t.id AND e.kind IN ('merge.confirmed', 'merge.reconciled')
  ORDER BY e.at DESC, e.id DESC LIMIT 1), '')
FROM tasks t WHERE t.workspace_id=$1 AND t.id=$2`, workspaceID, taskID).Scan(&state, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if core.TaskState(state) != core.TaskMerged {
		return false, "", nil
	}
	return true, store.FeedbackMergeCommitJSON(sha), nil
}

// SaveFeedbackFixCheck implements store.ReportFixCheckStore. The guard reads
// the report under its row lock and the fix task's latest merge event in the
// same transaction.
func (s *Store) SaveFeedbackFixCheck(ctx context.Context, save store.FeedbackFixCheckSave) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SaveFeedbackFixCheck")
	if _, err := store.RequireActor(ctx); err != nil {
		return false, err
	}
	entry, err := store.NormalizeFeedbackFixCheckSave(save)
	if err != nil {
		return false, err
	}
	workspaceID := workspace(ctx)
	applied := false
	waited := time.Now()
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		applied = false
		report, err := lockFeedbackReport(ctx, tx, workspaceID, save.ReportID)
		if err != nil {
			return err
		}
		// The save records and drops expired reasons at the moment it
		// holds the row lock.
		at := store.FeedbackFixLockedTime(save.At, waited)
		locked := entry
		locked.At = store.FeedbackFixEntryTime(at)
		merged, commit, err := feedbackFixMerge(ctx, tx, workspaceID, report.FixTaskID)
		if err != nil {
			return err
		}
		write := store.PlanFeedbackFixCheckSave(report, save, locked, merged, commit, at)
		if !write.Applied {
			return nil
		}
		if write.Changed {
			if _, err := tx.Exec(ctx, `UPDATE feedback_reports SET fix_check_answers=$3::text::jsonb WHERE workspace_id=$1 AND id=$2`, workspaceID, report.ID, store.FeedbackFixCheckJSON(write.Check)); err != nil {
				return err
			}
		}
		// A return writes the Inbox flag and came_back_at and appends its
		// event in the same transaction, so a failed append writes nothing
		// (component-feedback-reports invariant 32).
		if write.Returned {
			if err := writeFeedbackReportReturn(ctx, tx, workspaceID, write.Report); err != nil {
				return err
			}
			if err := insertWorkspaceEvent(ctx, q, write.Event); err != nil {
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
	bound := store.EnvironmentTime(query.Now).Add(time.Microsecond)
	candidates, err := queryFeedbackReports(ctx, s.boundary, `SELECT `+feedbackReportColumns+` FROM feedback_reports
WHERE workspace_id=$1 AND environment_id=$2 AND ($4::boolean OR key_digest=ANY($5::text[]))
AND fix_task_id IS NOT NULL AND (fix_check_next_attempt_at IS NULL OR fix_check_next_attempt_at <= $3) ORDER BY id`,
		workspace(ctx), query.EnvironmentID, bound, query.WholeEnvironment, digests)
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
