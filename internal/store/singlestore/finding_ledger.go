package singlestore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listTaskFindingsTx(ctx context.Context, q sqlQueryer, ws, taskID string) ([]core.FindingLedgerEntry, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT finding_id, task_id, review_work_order_id, review_round, review_seat,
		       severity, location, ac_ref, problem, requested_fix,
		       reopens_finding_id, reopen_evidence, status, disposition_status,
		       fix_commit_sha, fix_evidence, disposition_reason,
		       operator_resolution, operator_rationale, operator_actor_id,
		       created_at, updated_at
		FROM task_findings
		WHERE workspace_id = ? AND task_id = ?
		ORDER BY review_round ASC, review_seat ASC, finding_id ASC`, ws, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.FindingLedgerEntry
	for rows.Next() {
		var e core.FindingLedgerEntry
		var sev, status, dispStatus string
		if err := rows.Scan(
			&e.FindingID, &e.TaskID, &e.ReviewWorkOrderID, &e.ReviewRound, &e.ReviewSeat,
			&sev, &e.Location, &e.ACRef, &e.Problem, &e.RequestedFix,
			&e.ReopensFindingID, &e.ReopenEvidence, &status, &dispStatus,
			&e.FixCommitSHA, &e.FixEvidence, &e.DispositionReason,
			&e.OperatorResolution, &e.OperatorRationale, &e.OperatorActorID,
			&e.CreatedAt, &e.UpdatedAt,
		); err != nil {
			return nil, err
		}
		e.Severity = core.FindingSeverity(sev)
		e.Status = core.FindingLedgerStatus(status)
		e.DispositionStatus = core.FindingDispositionStatus(dispStatus)
		out = append(out, e)
	}
	return out, rows.Err()
}

func findingsMap(entries []core.FindingLedgerEntry) map[string]core.FindingLedgerEntry {
	m := make(map[string]core.FindingLedgerEntry, len(entries))
	for _, e := range entries {
		m[e.FindingID] = e
	}
	return m
}

func recordTaskFindingsTx(ctx context.Context, tx *sql.Tx, ws string, decision core.ReviewDecision, now time.Time) error {
	for _, f := range decision.Findings {
		if _, err := tx.ExecContext(ctx, `
			INSERT IGNORE INTO task_findings (
				workspace_id, task_id, finding_id, review_work_order_id, review_round, review_seat,
				severity, location, ac_ref, problem, requested_fix,
				reopens_finding_id, reopen_evidence, status,
				disposition_status, fix_commit_sha, fix_evidence, disposition_reason,
				operator_resolution, operator_rationale, operator_actor_id,
				created_at, updated_at
			) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ws, decision.TaskID, f.ID, decision.ReviewWorkOrderID, decision.ReviewRound, decision.ReviewSeat,
			string(f.Severity), f.Location, f.ACRef, f.Problem, f.RequestedFix,
			f.ReopensFindingID, f.ReopenEvidence, string(core.FindingLedgerOpen),
			"", "", "", "", "", "", "",
			now, now,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ListTaskFindings(ctx context.Context, taskID string) ([]core.FindingLedgerEntry, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskFindings")
	if _, err := s.GetTask(ctx, taskID); err != nil {
		return nil, err
	}
	return listTaskFindingsTx(ctx, s.db, documentWorkspace(ctx), taskID)
}

func (s *Store) RecordFindingDispositionsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, dispositions []core.FindingDisposition) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFindingDispositionsCommand")
	if _, err := store.RequireActor(ctx); err != nil {
		return err
	}
	if !lease.ValidFor(taskID) {
		return fmt.Errorf("finding disposition requires a valid taskops lease")
	}
	normalized, err := core.NormalizeFindingDispositions(dispositions)
	if err != nil {
		return store.Refuse(err)
	}
	if len(normalized) == 0 {
		return nil
	}
	ws := documentWorkspace(ctx)
	return s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		if _, err := getTaskRow(ctx, tx, taskID); err != nil {
			return err
		}
		entries, err := listTaskFindingsTx(ctx, tx, ws, taskID)
		if err != nil {
			return err
		}
		if err := store.ValidateFindingDispositionsAgainstLedger(normalized, findingsMap(entries)); err != nil {
			return err
		}
		now := time.Now().UTC()
		for _, d := range normalized {
			status := store.LedgerStatusForDisposition(d.Status)
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_findings
				SET status = ?, disposition_status = ?, fix_commit_sha = ?,
				    fix_evidence = ?, disposition_reason = ?, updated_at = ?
				WHERE workspace_id = ? AND task_id = ? AND finding_id = ?`,
				string(status), string(d.Status), d.CommitSHA, d.Evidence, d.Rationale, now,
				ws, taskID, d.FindingID,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) AdjudicateFindingsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, adjudications []core.FindingAdjudication, approveIfCleared bool) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdjudicateFindingsCommand")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("finding adjudication requires a valid taskops lease")
	}
	normalized, err := core.NormalizeFindingAdjudications(adjudications)
	if err != nil {
		return core.Task{}, store.Refuse(err)
	}
	ws := documentWorkspace(ctx)
	var updated core.Task
	if err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		task, err := getTaskRow(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := store.ValidateAdjudicationTask(task); err != nil {
			return err
		}
		entries, err := listTaskFindingsTx(ctx, tx, ws, taskID)
		if err != nil {
			return err
		}
		byID := findingsMap(entries)
		for _, adj := range normalized {
			if _, ok := byID[adj.FindingID]; !ok {
				return store.Refusef("finding_id %q does not exist on this task", adj.FindingID)
			}
		}
		now := time.Now().UTC()
		for _, adj := range normalized {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_findings
				SET status = ?, operator_resolution = ?, operator_rationale = ?,
				    operator_actor_id = ?, updated_at = ?
				WHERE workspace_id = ? AND task_id = ? AND finding_id = ?`,
				string(core.FindingLedgerOperatorDecided), string(adj.Resolution), adj.Rationale, actor.ID, now,
				ws, taskID, adj.FindingID,
			); err != nil {
				return err
			}
			entry := byID[adj.FindingID]
			entry.Status = core.FindingLedgerOperatorDecided
			entry.OperatorResolution = string(adj.Resolution)
			entry.OperatorRationale = adj.Rationale
			entry.OperatorActorID = actor.ID
			byID[adj.FindingID] = entry
		}
		merged := make([]core.FindingLedgerEntry, 0, len(byID))
		for _, e := range byID {
			merged = append(merged, e)
		}
		var cmd core.TaskCommand
		var nextStage core.Stage
		if approveIfCleared && !store.HasUnresolvedBlockingFindings(merged) {
			cmd = core.TaskInterventionApproveReview
			nextStage = task.NextStage
		} else {
			cmd = core.TaskInterventionAdjudicateFindings
			nextStage = core.StageImplement
		}
		to, err := core.TransitionTask(task.State, cmd)
		if err != nil {
			return err
		}
		from := task.State
		gateKind := core.GateKindFor(to, cmd)
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = ?, gate_kind = ?, next_stage = ?
			WHERE workspace_id = ? AND id = ?`,
			string(to), string(gateKind), string(nextStage), ws, taskID,
		); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, core.Event{
			TaskID: taskID,
			Kind:   "finding.adjudicated",
			Payload: core.JSONPayload(map[string]any{
				"actor_id":           actor.ID,
				"adjudications":      normalized,
				"approve_if_cleared": approveIfCleared,
			}),
		}); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, core.Event{
			TaskID: taskID,
			Kind:   "task.state_changed",
			Payload: core.JSONPayload(map[string]any{
				"from":    from,
				"to":      to,
				"command": cmd,
			}),
		}); err != nil {
			return err
		}
		task.State = to
		task.GateKind = gateKind
		task.NextStage = nextStage
		updated = task
		return nil
	}); err != nil {
		return core.Task{}, err
	}
	return updated, nil
}
