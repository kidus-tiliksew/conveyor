package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ApproveCratePlanCommand approves one crate member's plan in one task
// transaction, matching the memory and PostgreSQL backends. A crate move takes
// the same task-operation lock, so the membership the predicate judges holds
// until the commit (req-task-plan-state AC-3.6; req-risk-based-review AC-4.8).
func (s *Store) ApproveCratePlanCommand(ctx context.Context, lease taskops.TaskLease, raw store.CratePlanApprovalRequest) (store.CratePlanApprovalResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApproveCratePlanCommand")
	request, err := store.PrepareCratePlanApproval(ctx, lease, raw)
	if err != nil {
		return store.CratePlanApprovalResult{}, err
	}
	var result store.CratePlanApprovalResult
	err = s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
		result = store.CratePlanApprovalResult{}
		ws := documentWorkspace(ctx)
		task, err := getTaskRow(ctx, tx, request.TaskID)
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
		if !approve || latest.LegacyGate {
			result.LegacyGate = approve && latest.LegacyGate
			return nil
		}
		if err := approveSpecVersionTx(ctx, tx, task.ID, latest.Version); err != nil {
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
