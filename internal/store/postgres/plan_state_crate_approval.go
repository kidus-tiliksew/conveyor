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
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ApproveCratePlanCommand approves one crate member's plan. The task's
// operation lock holds back every plan act and lifecycle command, and the row
// lock holds back a crate move, so the rows the predicate judges are the rows
// the approval commits against. A legacy version creates its children in the
// same transaction, so the approval, the gate move, the intervention, and each
// child's dispatch intent stand or fall together, and nothing is read after
// the commit (req-task-plan-state AC-3.6; req-risk-based-review AC-4.8).
func (s *Store) ApproveCratePlanCommand(ctx context.Context, lease taskops.TaskLease, raw store.CratePlanApprovalRequest) (store.CratePlanApprovalResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApproveCratePlanCommand")
	request, err := store.PrepareCratePlanApproval(ctx, lease, raw)
	if err != nil {
		return store.CratePlanApprovalResult{}, err
	}
	// Only a migration recorded legacy versions, so a version that is not
	// legacy here is not legacy under the locks either. A legacy approval
	// needs the stored secrets, which are read before the transaction, and the
	// dependency-edges lock, which comes before the task's operation lock.
	before, found, err := s.GetLatestSpecVersion(ctx, request.TaskID)
	if err != nil {
		return store.CratePlanApprovalResult{}, err
	}
	materializes := found && before.LegacyGate
	var titleSecrets store.TaskTitleSecrets
	if materializes {
		titleSecrets = store.ReadTaskTitleSecrets(ctx, s)
	}
	var result store.CratePlanApprovalResult
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		result = store.CratePlanApprovalResult{}
		workspaceID := workspace(ctx)
		if materializes {
			if err := lockDependencyEdgesTx(ctx, tx, workspaceID); err != nil {
				return err
			}
		}
		if err := lockWorkOrderTaskTx(ctx, tx, workspaceID, request.TaskID); err != nil {
			return err
		}
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, workspaceID, request.TaskID).Scan(&locked); err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		row, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspaceID})
		if err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		task := taskFromDB(row)
		var latest core.SpecVersion
		hasPlan := true
		err = tx.QueryRow(ctx, `SELECT s.version, s.approved, EXISTS (
				SELECT 1 FROM legacy_spec_gate_versions g WHERE g.workspace_id=$1 AND g.task_id=s.task_id AND g.spec_version=s.version)
			FROM task_specs s WHERE s.task_id=$2 ORDER BY s.version DESC LIMIT 1`, workspaceID, task.ID).Scan(&latest.Version, &latest.Approved, &latest.LegacyGate)
		if errors.Is(err, pgx.ErrNoRows) {
			hasPlan = false
		} else if err != nil {
			return err
		}
		atGate, approve := store.CratePlanApprovalFor(task, request.CrateID, latest, hasPlan)
		result = store.CratePlanApprovalResult{AtGate: atGate, Version: latest.Version, Task: task}
		if !approve {
			return nil
		}
		if latest.LegacyGate && !materializes {
			return fmt.Errorf("plan version %d of task %s became a legacy version during its approval", latest.Version, task.ID)
		}
		intervention := request.Intervention
		if intervention.JobID != "" {
			job, err := q.GetJob(ctx, db.GetJobParams{ID: intervention.JobID, WorkspaceID: workspaceID})
			if err != nil {
				return notFound(err, "job %s", intervention.JobID)
			}
			if job.TaskID != task.ID {
				return fmt.Errorf("job %s does not belong to task %s", intervention.JobID, task.ID)
			}
		}
		if latest.LegacyGate {
			if _, result.CreatedChildIDs, err = s.approveAndMaterializeTx(ctx, tx, q, task.ID, latest.Version, titleSecrets); err != nil {
				return err
			}
			if err := finishSpecApprovalTx(ctx, tx, q, task.ID); err != nil {
				return err
			}
		} else if err := approveSpecVersionTx(ctx, tx, q, task.ID, latest.Version); err != nil {
			return err
		}
		if atGate {
			if _, err := s.applyTaskCommandTx(ctx, tx, q, task.ID, store.CratePlanApprovalCommand()); err != nil {
				return err
			}
		}
		intervention.At = time.Now().UTC()
		if _, err := q.InsertIntervention(ctx, interventionInsertParams(intervention)); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, store.InterventionEvent(intervention)); err != nil {
			return err
		}
		after, err := q.GetTask(ctx, db.GetTaskParams{ID: task.ID, WorkspaceID: workspaceID})
		if err != nil {
			return err
		}
		result.Approved, result.Task = true, taskFromDB(after)
		return nil
	})
	if err != nil {
		return store.CratePlanApprovalResult{}, err
	}
	return result, nil
}
