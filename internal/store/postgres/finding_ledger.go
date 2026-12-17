package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func listTaskFindingsTx(ctx context.Context, q pgxQueryer, ws, taskID string) ([]core.FindingLedgerEntry, error) {
	rows, err := q.Query(ctx, `
		SELECT finding_id, task_id, review_work_order_id, review_round, review_seat,
		       severity, location, ac_ref, problem, requested_fix,
		       reopens_finding_id, reopen_evidence, status, disposition_status,
		       fix_commit_sha, fix_evidence, disposition_reason,
		       operator_resolution, operator_rationale, operator_actor_id,
		       created_at, updated_at
		FROM task_findings
		WHERE workspace_id = $1 AND task_id = $2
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

type pgxQueryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func findingsMap(entries []core.FindingLedgerEntry) map[string]core.FindingLedgerEntry {
	m := make(map[string]core.FindingLedgerEntry, len(entries))
	for _, e := range entries {
		m[e.FindingID] = e
	}
	return m
}

func recordTaskFindingsTx(ctx context.Context, tx pgx.Tx, ws string, decision core.ReviewDecision, now time.Time) error {
	for _, f := range decision.Findings {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_findings (
				workspace_id, task_id, finding_id, review_work_order_id, review_round, review_seat,
				severity, location, ac_ref, problem, requested_fix,
				reopens_finding_id, reopen_evidence, status,
				created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$15)
			ON CONFLICT (workspace_id, task_id, finding_id) DO NOTHING`,
			ws, decision.TaskID, f.ID, decision.ReviewWorkOrderID, decision.ReviewRound, decision.ReviewSeat,
			string(f.Severity), f.Location, f.ACRef, f.Problem, f.RequestedFix,
			f.ReopensFindingID, f.ReopenEvidence, string(core.FindingLedgerOpen),
			now,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ListTaskFindings(ctx context.Context, taskID string) ([]core.FindingLedgerEntry, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskFindings")
	ws := workspace(ctx)
	if _, err := s.GetTask(ctx, taskID); err != nil {
		return nil, err
	}
	return listTaskFindingsTx(ctx, s.pool, ws, taskID)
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
	ws := workspace(ctx)
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, ws, taskID); err != nil {
			return err
		}
		if _, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: ws}); err != nil {
			return notFound(err, "task %s", taskID)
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
			if _, err := tx.Exec(ctx, `
				UPDATE task_findings
				SET status = $1, disposition_status = $2, fix_commit_sha = $3,
				    fix_evidence = $4, disposition_reason = $5, updated_at = $6
				WHERE workspace_id = $7 AND task_id = $8 AND finding_id = $9`,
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
	ws := workspace(ctx)
	var updated core.Task
	if err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, ws, taskID); err != nil {
			return err
		}
		row, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: ws})
		if err != nil {
			return notFound(err, "task %s", taskID)
		}
		task := taskFromDB(row)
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
			if _, err := tx.Exec(ctx, `
				UPDATE task_findings
				SET status = $1, operator_resolution = $2, operator_rationale = $3,
				    operator_actor_id = $4, updated_at = $5
				WHERE workspace_id = $6 AND task_id = $7 AND finding_id = $8`,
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
		if _, err := tx.Exec(ctx, `
			UPDATE tasks
			SET state = $1, gate_kind = $2, next_stage = $3
			WHERE workspace_id = $4 AND id = $5`,
			string(to), string(gateKind), string(nextStage), ws, taskID,
		); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{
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
		if err := insertEvent(ctx, q, core.Event{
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
