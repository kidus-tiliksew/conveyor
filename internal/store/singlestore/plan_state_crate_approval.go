package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ApproveCratePlanCommand approves one crate member's plan in one task
// transaction, matching the memory and PostgreSQL backends. A crate move takes
// the same task-operation lock, so the membership the predicate judges holds
// until the commit. A legacy version creates its children in the same
// transaction, and nothing is read after the commit (req-task-plan-state
// AC-3.6; req-risk-based-review AC-4.8).
func (s *Store) ApproveCratePlanCommand(ctx context.Context, lease taskops.TaskLease, raw store.CratePlanApprovalRequest) (store.CratePlanApprovalResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApproveCratePlanCommand")
	request, err := store.PrepareCratePlanApproval(ctx, lease, raw)
	if err != nil {
		return store.CratePlanApprovalResult{}, err
	}
	// Only a migration recorded legacy versions, so a version that is not
	// legacy here is not legacy under the lock either. A legacy approval needs
	// the stored secrets, which are read before the transaction.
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
	err = s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
		result = store.CratePlanApprovalResult{}
		ws := documentWorkspace(ctx)
		if materializes {
			// Dependency additions lock the edges before their task rows.
			if err := lockDependencyEdgesTx(ctx, tx, ws); err != nil {
				return err
			}
		}
		task, err := lockedTaskRow(ctx, tx, request.TaskID)
		if err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		var latest core.SpecVersion
		hasPlan := true
		err = tx.QueryRowContext(ctx, `SELECT version,approved FROM task_specs WHERE workspace_id=? AND task_id=? ORDER BY version DESC LIMIT 1`, ws, task.ID).Scan(&latest.Version, &latest.Approved)
		if errors.Is(err, sql.ErrNoRows) {
			hasPlan = false
		} else if err != nil {
			return err
		}
		if hasPlan {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM legacy_spec_gate_versions WHERE workspace_id=? AND task_id=? AND spec_version=?)`, ws, task.ID, latest.Version).Scan(&latest.LegacyGate); err != nil {
				return err
			}
		}
		atGate, approve := store.CratePlanApprovalFor(task, request.CrateID, latest, hasPlan)
		result = store.CratePlanApprovalResult{AtGate: atGate, Version: latest.Version, Task: task}
		if !approve {
			return nil
		}
		if latest.LegacyGate && !materializes {
			return fmt.Errorf("plan version %d of task %s became a legacy version during its approval", latest.Version, task.ID)
		}
		if latest.LegacyGate {
			if _, result.CreatedChildIDs, err = s.approveAndMaterializeTx(ctx, tx, task.ID, latest.Version, titleSecrets); err != nil {
				return err
			}
			if err := finishSpecApprovalTx(ctx, tx, task.ID); err != nil {
				return err
			}
		} else if err := approveSpecVersionTx(ctx, tx, task.ID, latest.Version); err != nil {
			return err
		}
		if atGate {
			if _, err := s.applyTaskCommandTx(ctx, tx, task.ID, store.CratePlanApprovalCommand()); err != nil {
				return err
			}
		}
		intervention := request.Intervention
		intervention.At = time.Now().UTC()
		if err := insertInterventionTx(ctx, tx, intervention); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, store.InterventionEvent(intervention)); err != nil {
			return err
		}
		after, err := getTaskRow(ctx, tx, task.ID)
		if err != nil {
			return err
		}
		result.Approved, result.Task = true, after
		return nil
	})
	if err != nil {
		return store.CratePlanApprovalResult{}, err
	}
	return result, nil
}
