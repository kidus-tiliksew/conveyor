package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

type exhaustedDispatch struct {
	taskID      string
	stage       core.Stage
	attempt     int
	maxAttempts int
}

// logDispatchQueue is the store's durable queue on the event log. Enqueues
// run inside the caller's transaction by binding it to the log driver's
// context, so a lifecycle command's rows and its job commit together. The
// reconciliation reads keep their SQL over tasks and the job index for the
// queue half of the answer.
type logDispatchQueue struct {
	boundary boundaryDB
	log      eventlog.Store
	now      func() time.Time
}

func newLogDispatchQueue(boundary boundaryDB, log eventlog.Store) *logDispatchQueue {
	return &logDispatchQueue{boundary: boundary, log: log, now: time.Now}
}

const publicationMaxAttempts = 5

func (q *logDispatchQueue) enqueueDispatchTx(ctx context.Context, tx pgx.Tx, workspace, taskID string) (bool, error) {
	inserted, err := logqueue.EnqueueOrRerun(logTx(ctx, tx), q.log, workspace,
		queue.DispatchTaskArgs{}.Kind(), taskID,
		queue.DispatchTaskArgs{WorkspaceID: workspace, TaskID: taskID},
		queue.DispatchTaskMaxAttempts, q.now().UTC())
	if err != nil {
		return false, fmt.Errorf("enqueue task %s: %w", taskID, err)
	}
	return inserted, nil
}

// enqueueReviewPublicationTx reports whether a new job was inserted; false
// means a job for the same publication is still active on its stream.
func (q *logDispatchQueue) enqueueReviewPublicationTx(ctx context.Context, tx pgx.Tx, workspace, reviewWorkOrderID string) (bool, error) {
	return logqueue.Enqueue(logTx(ctx, tx), q.log, workspace,
		queue.ReviewPublicationArgs{}.Kind(), reviewWorkOrderID,
		queue.ReviewPublicationArgs{WorkspaceID: workspace, ReviewWorkOrderID: reviewWorkOrderID},
		publicationMaxAttempts, q.now().UTC())
}

// enqueueGitHubIssuePublicationTx reports whether a new job was inserted.
func (q *logDispatchQueue) enqueueGitHubIssuePublicationTx(ctx context.Context, tx pgx.Tx, workspace, taskID string) (bool, error) {
	return logqueue.Enqueue(logTx(ctx, tx), q.log, workspace,
		queue.GitHubIssuePublicationArgs{}.Kind(), taskID,
		queue.GitHubIssuePublicationArgs{WorkspaceID: workspace, TaskID: taskID},
		publicationMaxAttempts, q.now().UTC())
}

// blockingOrderSQL is the SQL form of the durable reconcile hold predicate:
// the task's latest order is at its next_stage and holds it (itself, or for
// review any seat of its round, is queued, claimed, stale, or timed_out), or
// any stored same-stage non-review claim holds executor exclusivity across
// stage history. Read-time stale and timed_out projections are stored as
// queued or claimed, so the stored set covers them. A stored claim must remain
// visible until the order clock persists its expiry (component-durable-queue
// "Reconciliation between tasks and jobs"; DEC-62). A risk order never counts
// as the later order, so it releases no hold (component-work-orders
// invariant 2; DEC-135(10)).
func blockingOrderSQL(task string) string {
	return `(
  EXISTS (
      SELECT 1 FROM work_orders latest
      WHERE latest.workspace_id=` + task + `.workspace_id AND latest.task_id=` + task + `.id
        AND latest.stage=` + task + `.next_stage
        AND NOT EXISTS (
            SELECT 1 FROM work_orders later
            WHERE later.workspace_id=latest.workspace_id AND later.task_id=latest.task_id AND later.stage<>'risk'
              AND (later.created_at > latest.created_at OR (later.created_at = latest.created_at AND later.id > latest.id))
        )
        AND EXISTS (
            SELECT 1 FROM work_orders wo
            WHERE wo.workspace_id=latest.workspace_id AND wo.task_id=latest.task_id
              AND (wo.id=latest.id OR (latest.stage='review' AND wo.stage='review' AND wo.review_round=latest.review_round))
              AND wo.state IN ('queued','claimed','stale','timed_out')
        )
  )
  OR EXISTS (
      SELECT 1 FROM work_orders claimed
      WHERE claimed.workspace_id=` + task + `.workspace_id
        AND claimed.task_id=` + task + `.id
        AND claimed.stage=` + task + `.next_stage
        AND ` + task + `.next_stage <> 'review'
        AND claimed.state='claimed'
  )
)`
}

// queuedTasksWithoutActiveDispatch returns the queued tasks that no ordinary
// work order holds and whose dispatch job is not active. held is asked about
// each review-stage candidate before its job stream is read, and a candidate
// it holds is left out, so reconcile enqueues nothing for it and reports no
// repair. A held error rolls the reconcile back.
func (q *logDispatchQueue) queuedTasksWithoutActiveDispatch(ctx context.Context, tx pgx.Tx, workspace string, held func(taskID string) (bool, error)) ([]string, error) {
	rows, err := tx.Query(ctx, `
SELECT t.id, t.next_stage
FROM tasks t
WHERE t.workspace_id = $1
  AND (
      (
          t.state = 'queued'
          AND NOT (
              t.parent_task_id IS NULL
              AND t.next_stage = 'implement'
              AND EXISTS (
                  SELECT 1 FROM tasks child
                  WHERE child.workspace_id=t.workspace_id
                    AND child.parent_task_id=t.id
              )
          )
          AND NOT (`+blockingOrderSQL("t")+`)
      )
      OR (
          t.state = 'awaiting_human'
          AND t.gate_kind = 'plan_approval'
          AND (
              EXISTS (
                  SELECT 1 FROM task_specs s
                  WHERE s.workspace_id = t.workspace_id
                    AND s.task_id = t.id
                    AND s.version = (SELECT MAX(s2.version) FROM task_specs s2 WHERE s2.workspace_id = t.workspace_id AND s2.task_id = t.id)
                    AND s.approved
              )
              OR (
                  EXISTS (
                      SELECT 1 FROM work_orders wo
                      JOIN risk_orders ro ON ro.workspace_id = wo.workspace_id AND ro.work_order_id = wo.id
                      JOIN task_specs s ON s.workspace_id = t.workspace_id AND s.task_id = t.id AND s.version = ro.plan_version
                      WHERE wo.workspace_id = t.workspace_id
                        AND wo.task_id = t.id
                        AND wo.stage = 'risk'
                        AND wo.state = 'completed'
                        AND ro.plan_version > 0
                        AND s.version = (SELECT MAX(s2.version) FROM task_specs s2 WHERE s2.workspace_id = t.workspace_id AND s2.task_id = t.id)
                  )
                  AND NOT EXISTS (
                      SELECT 1 FROM work_orders wo_open
                      JOIN risk_orders ro_open ON ro_open.workspace_id = wo_open.workspace_id AND ro_open.work_order_id = wo_open.id
                      WHERE wo_open.workspace_id = t.workspace_id
                        AND wo_open.task_id = t.id
                        AND wo_open.stage = 'risk'
                        AND wo_open.state IN ('queued', 'claimed', 'stale', 'timed_out')
                        AND ro_open.plan_version > 0
                  )
              )
          )
      )
  )
ORDER BY t.created_at, t.id`, workspace)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id        string
		nextStage core.Stage
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.nextStage); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	logCtx := logTx(ctx, tx)
	kind := queue.DispatchTaskArgs{}.Kind()
	var out []string
	for _, c := range candidates {
		taskID := c.id
		// The risk hold is read before the job stream. Completing or
		// cancelling the risk order enqueues the task in the same
		// transaction, so a hold read after that commit is gone and the job
		// read finds the wake active (component-work-orders invariant 66).
		if held != nil && c.nextStage == core.StageReview {
			skip, err := held(taskID)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
		}
		if c.nextStage == "" {
			queries := db.New(tx)
			taskRow, taskErr := queries.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace})
			if taskErr != nil {
				return nil, taskErr
			}
			task := taskFromDB(taskRow)
			if task.State == core.TaskAwaiting && task.GateKind == core.GateKindPlanApproval {
				if !task.SetupContract.Risk.Enforcing() {
					continue
				}
				specRow, specErr := queries.GetLatestSpecVersion(ctx, db.GetLatestSpecVersionParams{TaskID: taskID, WorkspaceID: workspace})
				if specErr != nil {
					return nil, specErr
				}
				if !specRow.Approved {
					ratings, ratingErr := listRiskRatings(ctx, tx, taskID)
					if ratingErr != nil {
						return nil, ratingErr
					}
					if !store.PlanAutoApproveAllowed(task, int(specRow.Version), ratings) {
						continue
					}
				}
			}
		}
		unfinished, err := logqueue.StreamUnfinished(logCtx, q.log, workspace, logqueue.StreamFor(kind, taskID))
		if err != nil {
			return nil, err
		}
		if !unfinished {
			out = append(out, taskID)
		}
	}
	return out, nil
}

func (q *logDispatchQueue) exhaustedDispatches(ctx context.Context, workspace string) ([]exhaustedDispatch, error) {
	rows, err := q.boundary.Query(ctx, `
SELECT t.id, t.next_stage
FROM tasks t
WHERE t.workspace_id = $1 AND t.state = 'running'
ORDER BY t.created_at, t.id`, workspace)
	if err != nil {
		return nil, err
	}
	type running struct {
		id    string
		stage core.Stage
	}
	var candidates []running
	for rows.Next() {
		var r running
		if err := rows.Scan(&r.id, &r.stage); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kind := queue.DispatchTaskArgs{}.Kind()
	var out []exhaustedDispatch
	for _, r := range candidates {
		job, discarded, err := logqueue.LoadDiscarded(ctx, q.log, workspace, logqueue.StreamFor(kind, r.id))
		if err != nil {
			return nil, err
		}
		if discarded {
			out = append(out, exhaustedDispatch{taskID: r.id, stage: r.stage, attempt: job.Attempt, maxAttempts: job.MaxAttempts})
		}
	}
	return out, nil
}
