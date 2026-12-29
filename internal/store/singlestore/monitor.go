package singlestore

// DEC-38: this aggregate follows component-monitor-drift and component-persistence.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) WithMonitorSignalClassLock(ctx context.Context, repository string, kind monitor.SignalKind, fn func(context.Context) error) error {
	ws, err := workspace(ctx)
	if err != nil {
		return translateBackendConflict(err)
	}
	key := fmt.Sprintf("monitor-signal:%d:%s:%d:%s:%s", len(ws), ws, len(repository), repository, kind)
	release, err := s.sessionLock(ctx, key)
	if err != nil {
		return translateBackendConflict(err)
	}
	defer release()
	return translateBackendConflict(fn(ctx))
}
func (s *Store) monitorTx(ctx context.Context, fn func(*sql.Tx, string) error) error {
	ws, err := workspace(ctx)
	if err != nil {
		return translateBackendConflict(err)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockKey(ctx, tx, "monitor-records:"+ws); err != nil {
			return translateBackendConflict(err)
		}
		if err := identityWorkspace(ctx, tx, ws); err != nil {
			return translateBackendConflict(err)
		}
		return fn(tx, ws)
	})
}
func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func nullableNumber(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}
func jsonStrings(s []string) []byte {
	if s == nil {
		s = []string{}
	}
	b, _ := json.Marshal(s)
	return b
}
func validSignal(kind monitor.SignalKind) bool {
	return kind == monitor.DirectPush || kind == monitor.ExternalPRMerge || kind == monitor.PostMergeFailure || kind == monitor.LineagedMerge || kind == monitor.Revert
}

const observationColumns = "repository,kind,occurrence_id,source_url,commit_sha,pull_request_number,check_run_id,COALESCE(requirement_id,''),changed_paths,COALESCE(causal_event_id,0),observed_at,context_json,hint_context_json,COALESCE(task_id,''),task_outcome,state,deduplicated_count,forge_error_category,last_error,created_at,updated_at"

func scanObservation(row interface{ Scan(...any) error }, ws string) (monitor.ObservationRecord, error) {
	var r monitor.ObservationRecord
	var paths, ctx, hints []byte
	err := row.Scan(&r.Repository, &r.Kind, &r.OccurrenceID, &r.SourceURL, &r.CommitSHA, &r.PullRequestNumber, &r.CheckRunID, &r.RequirementID, &paths, &r.CausalEventID, &r.ObservedAt, &ctx, &hints, &r.TaskID, &r.TaskOutcome, &r.State, &r.DeduplicatedCount, &r.ForgeErrorCategory, &r.LastError, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return r, identityNotFound(err)
	}
	r.WorkspaceID = ws
	if err = json.Unmarshal(paths, &r.ChangedPaths); err != nil {
		return r, translateBackendConflict(err)
	}
	if err = json.Unmarshal(ctx, &r.Context); err != nil {
		return r, translateBackendConflict(err)
	}
	if len(hints) > 0 {
		if err = json.Unmarshal(hints, &r.Hints); err != nil {
			return r, translateBackendConflict(err)
		}
	}
	return r, nil
}
func (s *Store) Observe(ctx context.Context, o monitor.Observation) (monitor.ObservationRecord, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "Observe")
	// The record must name the bound workspace before any lookup or write
	// (component-monitor-drift).
	if _, err := store.MonitorRecordWorkspace(ctx, o.WorkspaceID); err != nil {
		return monitor.ObservationRecord{}, false, err
	}
	if !validSignal(o.Kind) {
		return monitor.ObservationRecord{}, false, errors.New("invalid monitor signal kind")
	}
	data, err := json.Marshal(o.Context)
	if err != nil {
		return monitor.ObservationRecord{}, false, translateBackendConflict(err)
	}
	var hints any
	if o.Hints != nil {
		b, e := json.Marshal(o.Hints)
		if e != nil {
			return monitor.ObservationRecord{}, false, translateBackendConflict(e)
		}
		hints = b
	}
	fresh := false
	var r monitor.ObservationRecord
	err = s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		var e error
		r, e = scanObservation(tx.QueryRowContext(ctx, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? AND identity=?", ws, o.Identity()), ws)
		if e != nil && !errors.Is(e, store.ErrNotFound) {
			return translateBackendConflict(e)
		}
		if errors.Is(e, store.ErrNotFound) {
			if o.RequirementID != "" {
				var id string
				if err := tx.QueryRowContext(ctx, "SELECT id FROM requirements WHERE workspace_id=? AND id=?", ws, o.RequirementID).Scan(&id); err != nil {
					return identityNotFound(err)
				}
			}
			_, e = writeRow(ctx, tx, rowWrite{table: "monitor_observations", operation: "INSERT", values: map[string]any{"workspace_id": ws, "identity": o.Identity(), "repository": o.Repository, "kind": string(o.Kind), "occurrence_id": o.OccurrenceID, "source_url": o.SourceURL, "commit_sha": o.CommitSHA, "pull_request_number": o.PullRequestNumber, "check_run_id": o.CheckRunID, "requirement_id": nullableText(o.RequirementID), "changed_paths": jsonStrings(o.ChangedPaths), "causal_event_id": nullableNumber(o.CausalEventID), "observed_at": o.ObservedAt, "context_json": data, "hint_context_json": hints, "created_at": o.ObservedAt, "updated_at": o.ObservedAt}})
			fresh = e == nil
		} else {
			if len(o.ChangedPaths) == 0 {
				o.ChangedPaths = r.ChangedPaths
			}
			if o.CausalEventID == 0 {
				o.CausalEventID = r.CausalEventID
			}
			_, e = activityExec(ctx, tx, ws, "UPDATE monitor_observations SET deduplicated_count=deduplicated_count+1,changed_paths=?,causal_event_id=?,state='deduplicated',updated_at=? WHERE workspace_id=? AND identity=?", jsonStrings(o.ChangedPaths), nullableNumber(o.CausalEventID), o.ObservedAt, ws, o.Identity())
		}
		if e != nil {
			return translateBackendConflict(e)
		}
		r, e = scanObservation(tx.QueryRowContext(ctx, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? AND identity=?", ws, o.Identity()), ws)
		return translateBackendConflict(e)
	})
	return r, fresh && err == nil, translateBackendConflict(err)
}
func (s *Store) FindOpenMonitorTask(ctx context.Context, repository string, kind monitor.SignalKind) (string, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "FindOpenMonitorTask")
	ws, err := workspace(ctx)
	if err != nil {
		return "", false, translateBackendConflict(err)
	}
	var id string
	err = backendRow(ctx, s.db, "SELECT id FROM tasks WHERE workspace_id=? AND repo_name=? AND source=? AND state NOT IN ('merged','closed') ORDER BY created_at,id LIMIT 1", ws, repository, "monitor:"+string(kind)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, translateBackendConflict(err)
}

func (s *Store) MonitorMergeCommitState(ctx context.Context, repository, commitSHA string, committedAt, now time.Time, bound time.Duration) (monitor.MergeState, string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorMergeCommitState")
	commitSHA = strings.TrimSpace(commitSHA)
	repository = strings.TrimSpace(repository)
	if commitSHA == "" || repository == "" {
		return monitor.MergeNone, "", nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return monitor.MergeNone, "", translateBackendConflict(err)
	}
	var recordedTask string
	err = backendRow(ctx, s.db, `SELECT e.task_id FROM events_columnstore e
		WHERE e.workspace_id=?
		  AND e.kind IN ('merge.confirmed','merge.reconciled')
		  AND JSON_EXTRACT_STRING(e.payload_json,'repository')=?
		  AND JSON_EXTRACT_STRING(e.payload_json,'merge_commit_sha')=?
		ORDER BY e.at, e.id LIMIT 1`, ws, repository, commitSHA).Scan(&recordedTask)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return monitor.MergeNone, "", translateBackendConflict(err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		recordedTask = ""
	}
	var inFlightTask string
	var requestAt time.Time
	if recordedTask == "" && bound > 0 && now.Sub(committedAt) < bound {
		err = backendRow(ctx, s.db, `SELECT e.task_id, e.at FROM events_columnstore e
			WHERE e.workspace_id=? AND e.kind='merge.requested'
			  AND JSON_EXTRACT_STRING(e.payload_json,'repository')=?
			  AND e.at > ?
			  AND NOT EXISTS (
				SELECT 1 FROM events_columnstore later
				WHERE later.workspace_id=e.workspace_id AND later.task_id=e.task_id
				  AND (
					later.kind IN ('merge.confirmed','merge.reconciled')
					OR (later.kind='merge.failed' AND JSON_EXTRACT_STRING(later.payload_json,'reason_code') IN ('forge_merge_failed','merged_head_mismatch'))
				  )
				  AND (later.at > e.at OR (later.at = e.at AND later.id > e.id))
			  )
			ORDER BY e.at, e.id LIMIT 1`, ws, repository, now.Add(-bound)).Scan(&inFlightTask, &requestAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return monitor.MergeNone, "", translateBackendConflict(err)
		}
		if errors.Is(err, sql.ErrNoRows) {
			inFlightTask = ""
		}
	}
	state, taskID := monitor.DecideMergeState(recordedTask, inFlightTask, committedAt, requestAt, now, bound)
	return state, taskID, nil
}
func lockMonitorTask(ctx context.Context, tx *sql.Tx, ws, taskID string) error {
	var id string
	return identityNotFound(tx.QueryRowContext(ctx, "SELECT id FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE", ws, taskID).Scan(&id))
}
func (s *Store) LinkTask(ctx context.Context, identity, taskID, outcome string) (monitor.ObservationRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "LinkTask")
	var r monitor.ObservationRecord
	err := s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		var err error
		r, err = scanObservation(tx.QueryRowContext(ctx, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? AND identity=?", ws, identity), ws)
		if err != nil {
			return translateBackendConflict(err)
		}
		if r.TaskID != "" {
			if r.TaskID != taskID {
				return fmt.Errorf("monitor observation %s already links task %s", identity, r.TaskID)
			}
			return nil
		}
		if err := lockMonitorTask(ctx, tx, ws, taskID); err != nil {
			return translateBackendConflict(err)
		}
		r.TaskID = taskID
		r.TaskOutcome = outcome
		r.State = "task_linked"
		r.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)
		_, err = activityExec(ctx, tx, ws, "UPDATE monitor_observations SET task_id=?,task_outcome=?,state='task_linked',updated_at=? WHERE workspace_id=? AND identity=?", taskID, outcome, r.UpdatedAt, ws, identity)
		return translateBackendConflict(err)
	})
	return r, translateBackendConflict(err)
}

// LinkRecoveryTask commits the link, the task event, and the activity row
// together (component-persistence invariant 5). The update names an unlinked
// row, so a predecessor whose commit the read above could not yet see leaves
// zero rows here, and the caller retries with nothing written instead of
// appending a second event (component-persistence invariant 8).
func (s *Store) LinkRecoveryTask(ctx context.Context, identity, taskID string, taskPayload, activityPayload map[string]any) (monitor.ObservationRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "LinkRecoveryTask")
	if _, err := store.RequireActor(ctx); err != nil {
		return monitor.ObservationRecord{}, translateBackendConflict(err)
	}
	var r monitor.ObservationRecord
	err := s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		var err error
		r, err = scanObservation(tx.QueryRowContext(ctx, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? AND identity=?", ws, identity), ws)
		if err != nil {
			return translateBackendConflict(err)
		}
		if r.TaskID != "" {
			if r.TaskID != taskID {
				return fmt.Errorf("monitor observation %s already links task %s", identity, r.TaskID)
			}
			return nil
		}
		if err = lockMonitorTask(ctx, tx, ws, taskID); err != nil {
			return translateBackendConflict(err)
		}
		r.TaskID = taskID
		r.TaskOutcome = monitor.OutcomeRecoveryObserved
		r.State = "task_linked"
		r.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)
		result, err := activityExec(ctx, tx, ws, "UPDATE monitor_observations SET task_id=?,task_outcome=?,state='task_linked',updated_at=? WHERE workspace_id=? AND identity=? AND task_id IS NULL", taskID, monitor.OutcomeRecoveryObserved, r.UpdatedAt, ws, identity)
		if err != nil {
			return translateBackendConflict(err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return translateBackendConflict(err)
		}
		if updated != 1 {
			return store.ErrRetryable
		}
		if err = auditMonitorTask(ctx, tx, ws, taskID, monitor.EventRecoveryObserved, taskPayload); err != nil {
			return err
		}
		activity, err := json.Marshal(activityPayload)
		if err != nil {
			return translateBackendConflict(err)
		}
		_, err = writeRow(ctx, tx, rowWrite{table: "monitor_activity", operation: "INSERT", values: map[string]any{"workspace_id": ws, "kind": monitor.EventRecoveryObserved, "payload_json": activity}})
		return translateBackendConflict(err)
	})
	if err != nil {
		return monitor.ObservationRecord{}, translateBackendConflict(err)
	}
	return r, nil
}

const driftColumns = "id,repository,kind,source_url,commit_sha,COALESCE(requirement_id,''),COALESCE(system_design_id,''),COALESCE(system_design_version,0),COALESCE(causal_event_id,0),matching_paths,task_id,detected_at,resolved_at,outcome"

func scanDrift(row interface{ Scan(...any) error }, ws string) (monitor.Drift, error) {
	var d monitor.Drift
	var paths []byte
	var resolved sql.NullTime
	err := row.Scan(&d.ID, &d.Repository, &d.Kind, &d.SourceURL, &d.CommitSHA, &d.RequirementID, &d.SystemDesignID, &d.SystemDesignVersion, &d.CausalEventID, &paths, &d.TaskID, &d.DetectedAt, &resolved, &d.Outcome)
	if err != nil {
		return d, identityNotFound(err)
	}
	d.WorkspaceID = ws
	d.ResolvedAt = resolved.Time
	err = json.Unmarshal(paths, &d.MatchingPaths)
	return d, translateBackendConflict(err)
}
func (s *Store) RecordDrift(ctx context.Context, d monitor.Drift) (monitor.Drift, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordDrift")
	// The record must name the bound workspace before any lookup or write
	// (component-monitor-drift).
	if _, err := store.MonitorRecordWorkspace(ctx, d.WorkspaceID); err != nil {
		return monitor.Drift{}, false, err
	}
	if !d.Kind.Drift() {
		return monitor.Drift{}, false, errors.New("invalid drift kind")
	}
	fresh := false
	var r monitor.Drift
	err := s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		var e error
		r, e = scanDrift(tx.QueryRowContext(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND id=?", ws, d.ID), ws)
		if e == nil {
			return nil
		}
		if !errors.Is(e, store.ErrNotFound) {
			return translateBackendConflict(e)
		}
		if e = lockMonitorTask(ctx, tx, ws, d.TaskID); e != nil {
			return translateBackendConflict(e)
		}
		if d.RequirementID != "" {
			var id string
			if e = tx.QueryRowContext(ctx, "SELECT id FROM requirements WHERE workspace_id=? AND id=?", ws, d.RequirementID).Scan(&id); e != nil {
				return identityNotFound(e)
			}
		}
		if d.SystemDesignID != "" {
			var id string
			if e = tx.QueryRowContext(ctx, "SELECT id FROM system_designs WHERE workspace_id=? AND id=?", ws, d.SystemDesignID).Scan(&id); e != nil {
				return identityNotFound(e)
			}
		}
		_, e = writeRow(ctx, tx, rowWrite{table: "repository_drift", operation: "INSERT", values: map[string]any{"workspace_id": ws, "id": d.ID, "repository": d.Repository, "kind": string(d.Kind), "source_url": d.SourceURL, "commit_sha": d.CommitSHA, "requirement_id": nullableText(d.RequirementID), "system_design_id": nullableText(d.SystemDesignID), "system_design_version": nullableNumber(int64(d.SystemDesignVersion)), "causal_event_id": nullableNumber(d.CausalEventID), "matching_paths": jsonStrings(d.MatchingPaths), "task_id": d.TaskID, "detected_at": d.DetectedAt}})
		if e != nil {
			return translateBackendConflict(e)
		}
		fresh = true
		if d.SystemDesignID != "" {
			if _, e = appendWorkspaceEvent(ctx, tx, ws, "system_design.drift_detected", map[string]any{"workspace_id": ws, "document_id": d.SystemDesignID, "version": d.SystemDesignVersion, "drift_id": d.ID, "causal_event_id": d.CausalEventID, "matching_paths": d.MatchingPaths}); e != nil {
				return translateBackendConflict(e)
			}
		}
		r, e = scanDrift(tx.QueryRowContext(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND id=?", ws, d.ID), ws)
		return translateBackendConflict(e)
	})
	return r, fresh && err == nil, translateBackendConflict(err)
}
func (s *Store) AuditMonitor(ctx context.Context, kind string, payload map[string]any) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AuditMonitor")
	data, err := json.Marshal(payload)
	if err != nil {
		return translateBackendConflict(err)
	}
	return s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		_, err := writeRow(ctx, tx, rowWrite{table: "monitor_activity", operation: "INSERT", values: map[string]any{"workspace_id": ws, "kind": kind, "payload_json": data}})
		return translateBackendConflict(err)
	})
}
func auditMonitorTask(ctx context.Context, tx *sql.Tx, ws, taskID, kind string, payload map[string]any) error {
	if err := lockMonitorTask(ctx, tx, ws, taskID); err != nil {
		return translateBackendConflict(err)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return translateBackendConflict(err)
	}
	actor := store.ActorFromContext(ctx)
	_, err = writeRow(ctx, tx, rowWrite{table: "events_columnstore", operation: "INSERT", values: map[string]any{"workspace_id": ws, "task_id": taskID, "kind": kind, "payload_json": data, "actor_id": actor.ID, "actor_role": string(actor.Role), "at": time.Now().UTC()}})
	return translateBackendConflict(err)
}
func (s *Store) AuditTask(ctx context.Context, taskID, kind string, payload map[string]any) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AuditTask")
	return s.monitorTx(ctx, func(tx *sql.Tx, ws string) error { return auditMonitorTask(ctx, tx, ws, taskID, kind, payload) })
}
func (s *Store) RecordMonitorSuccess(ctx context.Context, repository string, at time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordMonitorSuccess")
	if repository == "" {
		return monitor.ErrRepositoryRequired
	}
	return s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO monitor_status(workspace_id,repository,last_successful_at) VALUES(?,?,?) ON DUPLICATE KEY UPDATE last_successful_at=VALUES(last_successful_at),current_error='',forge_error_category='',backoff_until=NULL", ws, repository, at)
		return translateBackendConflict(err)
	})
}
func (s *Store) RecordMonitorFailure(ctx context.Context, repository, category, detail string, backoff time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordMonitorFailure")
	if repository == "" {
		return monitor.ErrRepositoryRequired
	}
	return s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO monitor_status(workspace_id,repository,current_error,forge_error_category,backoff_until) VALUES(?,?,?,?,?) ON DUPLICATE KEY UPDATE current_error=VALUES(current_error),forge_error_category=VALUES(forge_error_category),backoff_until=VALUES(backoff_until)", ws, repository, detail, category, backoff)
		return translateBackendConflict(err)
	})
}
func (s *Store) MonitorTip(ctx context.Context, repository string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorTip")
	if repository == "" {
		return "", monitor.ErrRepositoryRequired
	}
	ws, err := workspace(ctx)
	if err != nil {
		return "", translateBackendConflict(err)
	}
	var tip string
	err = backendRow(ctx, s.db, "SELECT last_processed_tip FROM monitor_status WHERE workspace_id=? AND repository=?", ws, repository).Scan(&tip)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tip, translateBackendConflict(err)
}

// AdvanceMonitorTip compares and moves under monitorTx's workspace lock, so
// concurrent passes can't both win. Only an empty expected may create the row.
func (s *Store) AdvanceMonitorTip(ctx context.Context, repository, expected, next string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdvanceMonitorTip")
	if repository == "" {
		return false, monitor.ErrRepositoryRequired
	}
	if next == "" {
		return false, monitor.ErrTipRequired
	}
	advanced := false
	err := s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		var stored string
		err := tx.QueryRowContext(ctx, "SELECT last_processed_tip FROM monitor_status WHERE workspace_id=? AND repository=?", ws, repository).Scan(&stored)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if expected != "" {
				return nil
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO monitor_status(workspace_id,repository,last_processed_tip) VALUES(?,?,?)", ws, repository, next)
		case err != nil:
			return translateBackendConflict(err)
		case stored != expected:
			return nil
		default:
			_, err = tx.ExecContext(ctx, "UPDATE monitor_status SET last_processed_tip=? WHERE workspace_id=? AND repository=?", next, ws, repository)
		}
		if err != nil {
			return translateBackendConflict(err)
		}
		advanced = true
		return nil
	})
	return advanced && err == nil, translateBackendConflict(err)
}
func (s *Store) MonitorStatus(ctx context.Context, enabled bool, now time.Time) (monitor.Status, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorStatus")
	r, err := s.monitorStatusBase(ctx, enabled)
	if err != nil {
		return monitor.Status{}, err
	}
	if r.Activity, err = s.monitorActivityRows(ctx, "SELECT id,kind,payload_json,at FROM monitor_activity WHERE workspace_id=? ORDER BY at,id", r.WorkspaceID); err != nil {
		return monitor.Status{}, err
	}
	if r.Observations, err = s.monitorObservationRows(ctx, r.WorkspaceID, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? ORDER BY created_at,identity", r.WorkspaceID); err != nil {
		return monitor.Status{}, err
	}
	if r.Drift, err = s.ListUnresolvedDrift(ctx); err != nil {
		return monitor.Status{}, err
	}
	r.DriftCount = len(r.Drift)
	for _, d := range r.Drift {
		if age := now.Sub(d.DetectedAt); age > r.OldestDriftAge {
			r.OldestDriftAge = age
		}
	}
	return r, nil
}

// MonitorStatusPage counts each history of the workspace and selects one
// parameterized LIMIT/OFFSET page of it, newest first, so it decodes only the
// page's rows. Observations sort by created_at and then identity bytes
// (BINARY), and activity by at and then id. Open drift pages the same way,
// oldest first. The counts come from their own statements, so a concurrent
// write can shift them and the page boundaries (component-monitor-drift;
// DEC-197).
func (s *Store) MonitorStatusPage(ctx context.Context, enabled bool, now time.Time, page monitor.StatusPageQuery) (monitor.Status, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorStatusPage")
	if err := page.Validate(); err != nil {
		return monitor.Status{}, err
	}
	r, err := s.monitorStatusBase(ctx, enabled)
	if err != nil {
		return monitor.Status{}, err
	}
	ws := r.WorkspaceID
	var activityTotal, observationsTotal int
	if err = backendRow(ctx, s.db, "SELECT COUNT(*) FROM monitor_activity WHERE workspace_id=?", ws).Scan(&activityTotal); err != nil {
		return monitor.Status{}, translateBackendConflict(err)
	}
	if r.Activity, err = s.monitorActivityRows(ctx, "SELECT id,kind,payload_json,at FROM monitor_activity WHERE workspace_id=? ORDER BY at DESC,id DESC LIMIT ? OFFSET ?", ws, page.Limit, page.Offset); err != nil {
		return monitor.Status{}, err
	}
	if err = backendRow(ctx, s.db, "SELECT COUNT(*) FROM monitor_observations WHERE workspace_id=?", ws).Scan(&observationsTotal); err != nil {
		return monitor.Status{}, translateBackendConflict(err)
	}
	if r.Observations, err = s.monitorObservationRows(ctx, ws, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? ORDER BY created_at DESC,BINARY identity DESC LIMIT ? OFFSET ?", ws, page.Limit, page.Offset); err != nil {
		return monitor.Status{}, err
	}
	if r.Activity == nil {
		r.Activity = []monitor.Activity{}
	}
	if r.Observations == nil {
		r.Observations = []monitor.ObservationRecord{}
	}
	r.SetHistoryTotals(observationsTotal, activityTotal)
	if err = s.monitorStatusDrift(ctx, &r, now, page); err != nil {
		return monitor.Status{}, err
	}
	return r, nil
}

// monitorStatusBase reads the workspace's repository status rows into a new
// status.
func (s *Store) monitorStatusBase(ctx context.Context, enabled bool) (monitor.Status, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return monitor.Status{}, translateBackendConflict(err)
	}
	r := monitor.Status{WorkspaceID: ws, Enabled: enabled}
	rows, err := backendRows(ctx, s.db, "SELECT repository,last_successful_at,current_error,forge_error_category,backoff_until FROM monitor_status WHERE workspace_id=?", ws)
	if err != nil {
		return monitor.Status{}, translateBackendConflict(err)
	}
	defer rows.Close()
	var repositories []monitor.RepositoryStatus
	for rows.Next() {
		var row monitor.RepositoryStatus
		var last, backoff sql.NullTime
		if err = rows.Scan(&row.Repository, &last, &row.CurrentError, &row.ForgeErrorCategory, &backoff); err != nil {
			return monitor.Status{}, translateBackendConflict(err)
		}
		row.LastSuccessfulAt, row.BackoffUntil = last.Time, backoff.Time
		repositories = append(repositories, row)
	}
	if err = rows.Err(); err != nil {
		return monitor.Status{}, translateBackendConflict(err)
	}
	r.SetRepositories(repositories)
	return r, nil
}

// monitorActivityRows reads the activity rows a query selects. It keeps the
// existing decode rule: a payload that does not decode fails the read.
func (s *Store) monitorActivityRows(ctx context.Context, query string, args ...any) ([]monitor.Activity, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	rows, err := backendRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []monitor.Activity
	for rows.Next() {
		a := monitor.Activity{WorkspaceID: ws}
		var data []byte
		if err = rows.Scan(&a.ID, &a.Kind, &data, &a.At); err != nil {
			return nil, translateBackendConflict(err)
		}
		if err = json.Unmarshal(data, &a.Payload); err != nil {
			return nil, translateBackendConflict(err)
		}
		result = append(result, a)
	}
	if err = rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return result, nil
}

// monitorObservationRows reads the observation rows a query selects.
func (s *Store) monitorObservationRows(ctx context.Context, ws, query string, args ...any) ([]monitor.ObservationRecord, error) {
	rows, err := backendRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []monitor.ObservationRecord
	for rows.Next() {
		o, e := scanObservation(rows, ws)
		if e != nil {
			return nil, translateBackendConflict(e)
		}
		result = append(result, o)
	}
	if err = rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return result, nil
}

// monitorStatusDrift sets one page of the workspace's open drift, oldest
// first by detected_at and then id, and an empty page as an empty list. The
// count and the oldest age come from their own statement over every open
// record, whatever the page (component-monitor-drift; DEC-197).
func (s *Store) monitorStatusDrift(ctx context.Context, r *monitor.Status, now time.Time, page monitor.StatusPageQuery) error {
	var oldest sql.NullTime
	if err := backendRow(ctx, s.db, "SELECT COUNT(*),MIN(detected_at) FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL", r.WorkspaceID).Scan(&r.DriftCount, &oldest); err != nil {
		return translateBackendConflict(err)
	}
	if oldest.Valid {
		r.OldestDriftAge = max(0, now.Sub(oldest.Time))
	}
	rows, err := backendRows(ctx, s.db, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL ORDER BY detected_at,id LIMIT ? OFFSET ?", r.WorkspaceID, page.Limit, page.Offset)
	if err != nil {
		return translateBackendConflict(err)
	}
	defer rows.Close()
	r.Drift = []monitor.Drift{}
	for rows.Next() {
		d, err := scanDrift(rows, r.WorkspaceID)
		if err != nil {
			return translateBackendConflict(err)
		}
		r.Drift = append(r.Drift, d)
	}
	return translateBackendConflict(rows.Err())
}

func (s *Store) ListUnresolvedDrift(ctx context.Context) ([]monitor.Drift, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListUnresolvedDrift")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	rows, err := backendRows(ctx, s.db, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL ORDER BY detected_at,id", ws)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []monitor.Drift
	for rows.Next() {
		d, err := scanDrift(rows, ws)
		if err != nil {
			return nil, translateBackendConflict(err)
		}
		result = append(result, d)
	}
	return result, translateBackendConflict(rows.Err())
}

// ListRequirementPageDrift binds each chunk of requirement IDs with a chunk of
// task IDs in one statement. One page rarely needs more than one statement.
// When it does, a record that two statements select is kept once, and the
// result is sorted again into the order one statement returns.
func (s *Store) ListRequirementPageDrift(ctx context.Context, requirementIDs, taskIDs []string) ([]monitor.Drift, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListRequirementPageDrift")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	requirements, tasks := store.DriftSelectionIDs(requirementIDs), store.DriftSelectionIDs(taskIDs)
	var result []monitor.Drift
	seen := map[string]bool{}
	for start := 0; start < max(len(requirements), len(tasks)); start += hydrationChunk {
		selected, selectErr := s.requirementPageDriftChunk(ctx, ws, idChunk(requirements, start), idChunk(tasks, start))
		if selectErr != nil {
			return nil, selectErr
		}
		for _, drift := range selected {
			if !seen[drift.ID] {
				seen[drift.ID] = true
				result = append(result, drift)
			}
		}
	}
	slices.SortStableFunc(result, func(a, b monitor.Drift) int {
		return cmp.Or(a.DetectedAt.Compare(b.DetectedAt), strings.Compare(a.ID, b.ID))
	})
	return result, nil
}

// idChunk returns the hydrationChunk IDs from start, none past the end.
func idChunk(ids []string, start int) []string {
	return ids[min(start, len(ids)):min(start+hydrationChunk, len(ids))]
}

// requirementPageDriftChunk selects the unresolved drift of the workspace that
// names one of the requirements or one of the tasks. The caller passes at
// least one ID.
func (s *Store) requirementPageDriftChunk(ctx context.Context, ws string, requirements, tasks []string) ([]monitor.Drift, error) {
	args, matches := []any{ws}, []string{}
	for _, set := range []struct {
		column string
		ids    []string
	}{{"requirement_id", requirements}, {"task_id", tasks}} {
		if len(set.ids) == 0 {
			continue
		}
		matches = append(matches, set.column+" IN ("+paddedPlaceholders(len(set.ids))+")")
		for _, id := range padStrings(set.ids) {
			args = append(args, id)
		}
	}
	rows, err := backendRows(ctx, s.db, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND ("+strings.Join(matches, " OR ")+") ORDER BY detected_at,id", args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []monitor.Drift
	for rows.Next() {
		drift, scanErr := scanDrift(rows, ws)
		if scanErr != nil {
			return nil, translateBackendConflict(scanErr)
		}
		result = append(result, drift)
	}
	if err = rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	if err = rows.Close(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return result, nil
}

// ListPageDesignDriftCounts counts the unresolved drift of the named designs.
// A page holds at most store.MaxTaskOperationsLimit IDs, so one statement
// binds them all.
func (s *Store) ListPageDesignDriftCounts(ctx context.Context, designIDs []string) (map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListPageDesignDriftCounts")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	counts := map[string]int{}
	designs := store.DriftSelectionIDs(designIDs)
	if len(designs) == 0 {
		return counts, nil
	}
	args := []any{ws}
	for _, id := range padStrings(designs) {
		args = append(args, id)
	}
	rows, err := backendRows(ctx, s.db, "SELECT system_design_id,COUNT(*) FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND system_design_id IN ("+paddedPlaceholders(len(designs))+") GROUP BY system_design_id", args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var count int
		if err = rows.Scan(&id, &count); err != nil {
			return nil, translateBackendConflict(err)
		}
		counts[id] = count
	}
	if err = rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	if err = rows.Close(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return counts, nil
}

func (s *Store) ResolveDrift(ctx context.Context, id, outcome, requirementID string) (monitor.Drift, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ResolveDrift")
	requirementID = strings.TrimSpace(requirementID)
	if outcome != "requirements_amended" && outcome != "design_document_updated" && outcome != "conflict_resolved" && outcome != "change_reverted" {
		return monitor.Drift{}, store.Refusef("unsupported audited reconciliation outcome %q", outcome)
	}
	if outcome != "requirements_amended" && requirementID != "" {
		return monitor.Drift{}, monitor.ErrRequirementIDNotAllowed
	}
	var d monitor.Drift
	err := s.monitorTx(ctx, func(tx *sql.Tx, ws string) error {
		var err error
		if outcome == "requirements_amended" {
			d, err = proposeDriftAmendment(ctx, tx, ws, id, requirementID)
			return translateBackendConflict(err)
		}
		// Archive and dismissal lock the design before its drift. This outcome
		// also needs both, so it finds the design without a lock, locks it, and
		// then locks and checks the drift again.
		var current sql.NullInt64
		designID := ""
		if outcome == "design_document_updated" {
			discovered, err := scanDrift(tx.QueryRowContext(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND id=?", ws, id), ws)
			if err != nil {
				return translateBackendConflict(err)
			}
			if designID = discovered.SystemDesignID; designID != "" && discovered.ResolvedAt.IsZero() {
				if err = tx.QueryRowContext(ctx, "SELECT current_version FROM system_designs WHERE workspace_id=? AND id=? FOR UPDATE", ws, designID).Scan(&current); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return store.Refusef("drift requires a confirmed replacement design version")
					}
					return translateBackendConflict(err)
				}
			}
		}
		d, err = scanDrift(tx.QueryRowContext(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND id=? FOR UPDATE", ws, id), ws)
		if err != nil {
			return translateBackendConflict(err)
		}
		if !d.ResolvedAt.IsZero() {
			return nil
		}
		if outcome == "design_document_updated" {
			if d.SystemDesignID == "" {
				return store.Refusef("design_document_updated requires a system design")
			}
			if d.SystemDesignID != designID {
				// The locked design is not the one this drift names now.
				return store.ErrRetryable
			}
			if !current.Valid || current.Int64 <= int64(d.SystemDesignVersion) {
				return store.Refusef("drift requires a confirmed replacement design version")
			}
			var confirmed bool
			if err = tx.QueryRowContext(ctx, "SELECT confirmed FROM system_design_versions WHERE workspace_id=? AND document_id=? AND version=?", ws, d.SystemDesignID, current.Int64).Scan(&confirmed); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return store.Refusef("drift requires a confirmed replacement design version")
				}
				return translateBackendConflict(err)
			}
			if !confirmed {
				return store.Refusef("drift requires a confirmed replacement design version")
			}
		}
		d.ResolvedAt = time.Now().UTC().Truncate(time.Microsecond)
		d.Outcome = outcome
		if _, err = tx.ExecContext(ctx, "UPDATE repository_drift SET requirement_id=?,resolved_at=?,outcome=? WHERE workspace_id=? AND id=?", nullableText(d.RequirementID), d.ResolvedAt, outcome, ws, id); err != nil {
			return translateBackendConflict(err)
		}
		if err = auditMonitorTask(ctx, tx, ws, d.TaskID, "monitor.drift_reconciled", map[string]any{"drift_id": d.ID, "outcome": outcome, "resolved_at": d.ResolvedAt, "requirement_id": d.RequirementID}); err != nil {
			return translateBackendConflict(err)
		}
		if d.SystemDesignID != "" {
			_, err = appendWorkspaceEvent(ctx, tx, ws, "system_design.drift_resolved", map[string]any{"workspace_id": ws, "document_id": d.SystemDesignID, "drift_id": d.ID, "outcome": outcome, "resolved_at": d.ResolvedAt})
		}
		return translateBackendConflict(err)
	})
	return d, translateBackendConflict(err)
}

// proposeDriftAmendment records requirements_amended as a requirement
// proposal and leaves the drift open, linked through the proposal's
// origin_drift_id. Confirming that version closes the drift inside the
// confirmation transaction (reconcileConfirmedRequirementDriftTx); dismissing
// it leaves the drift open (DEC-46; req-delivery-and-forge AC-4.2, AC-4.3).
//
// Confirmation locks the requirement row before the drift row. This path
// discovers the drift's requirement without a row lock, locks that
// requirement, then locks and revalidates the drift, so both take one order.
func proposeDriftAmendment(ctx context.Context, tx *sql.Tx, ws, id, requirementID string) (monitor.Drift, error) {
	discovered, err := scanDrift(tx.QueryRowContext(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND id=?", ws, id), ws)
	if err != nil {
		return monitor.Drift{}, err
	}
	// A drift already closed needs no requirement lock: the replay below
	// reports it as recorded.
	target := ""
	var archived bool
	if discovered.ResolvedAt.IsZero() {
		target = requirementID
		if requirementID != "" && discovered.RequirementID != "" && requirementID != discovered.RequirementID {
			return monitor.Drift{}, monitor.ErrRequirementIDInvalid
		}
		if discovered.RequirementID != "" {
			target = discovered.RequirementID
		}
		if target == "" {
			return monitor.Drift{}, monitor.ErrRequirementIDMissing
		}
		var locked string
		err = tx.QueryRowContext(ctx, "SELECT id,archived_at IS NOT NULL AS archived FROM requirements WHERE workspace_id=? AND id=? FOR UPDATE", ws, target).Scan(&locked, &archived)
		if errors.Is(err, sql.ErrNoRows) {
			return monitor.Drift{}, monitor.ErrUnknownRequirementID
		}
		if err != nil {
			return monitor.Drift{}, err
		}
	}
	d, err := scanDrift(tx.QueryRowContext(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=? AND id=? FOR UPDATE", ws, id), ws)
	if err != nil {
		return monitor.Drift{}, err
	}
	if !d.ResolvedAt.IsZero() {
		if requirementID != "" && requirementID != d.RequirementID {
			return monitor.Drift{}, monitor.ErrRequirementIDInvalid
		}
		return d, nil
	}
	if d.RequirementID != "" && d.RequirementID != target {
		return monitor.Drift{}, monitor.ErrRequirementIDInvalid
	}
	d.RequirementID = target
	// The locked requirement read supplies the flag, and only the locked drift
	// read shows that the drift is still open: a closed drift replays above
	// even when its requirement is archived now. Refusing before the pending
	// lookup keeps a pending amendment from passing as a retry.
	if archived {
		return monitor.Drift{}, &store.RequirementArchivedError{RequirementID: target}
	}
	var pending int
	err = tx.QueryRowContext(ctx, "SELECT version FROM requirement_versions WHERE workspace_id=? AND requirement_id=? AND origin_drift_id=? AND origin=? AND NOT confirmed AND NOT retired ORDER BY version DESC LIMIT 1",
		ws, target, d.ID, string(core.RequirementOriginDriftAmendment)).Scan(&pending)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err = proposeDriftRequirement(ctx, tx, ws, d); err != nil {
			return monitor.Drift{}, err
		}
	case err != nil:
		return monitor.Drift{}, err
	default:
		// A retry reuses the live pending amendment; the current version
		// must still be confirmed for the link to stand.
		var current sql.NullInt64
		if err = tx.QueryRowContext(ctx, "SELECT current_version FROM requirements WHERE workspace_id=? AND id=?", ws, target).Scan(&current); err != nil {
			return monitor.Drift{}, err
		}
		if !current.Valid {
			return monitor.Drift{}, monitor.ErrRequirementIDInvalid
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE repository_drift SET requirement_id=? WHERE workspace_id=? AND id=?", target, ws, id); err != nil {
		return monitor.Drift{}, err
	}
	return d, nil
}

// reconcileConfirmedRequirementDriftTx runs inside requirement confirmation,
// after the requirement row lock. It closes only the unresolved drift in the
// same workspace and requirement that the confirmed drift-amendment version
// names (DEC-46; req-delivery-and-forge AC-4.2). An error rolls the whole
// confirmation back.
func reconcileConfirmedRequirementDriftTx(ctx context.Context, tx *sql.Tx, requirementID string, confirmed core.RequirementVersion) error {
	if confirmed.Origin != core.RequirementOriginDriftAmendment || confirmed.OriginDriftID == "" {
		return nil
	}
	ws := documentWorkspace(ctx)
	drift := monitor.Drift{ID: confirmed.OriginDriftID, RequirementID: requirementID, ResolvedAt: confirmed.ConfirmedAt}
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(task_id,''),COALESCE(system_design_id,'') FROM repository_drift WHERE workspace_id=? AND id=? AND requirement_id=? AND resolved_at IS NULL FOR UPDATE",
		ws, drift.ID, requirementID).Scan(&drift.TaskID, &drift.SystemDesignID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE repository_drift SET resolved_at=?,outcome='requirements_amended' WHERE workspace_id=? AND id=? AND resolved_at IS NULL", drift.ResolvedAt, ws, drift.ID); err != nil {
		return err
	}
	if err = insertEvent(ctx, tx, core.Event{TaskID: drift.TaskID, Kind: "monitor.drift_reconciled", At: drift.ResolvedAt,
		Payload: core.JSONPayload(store.RequirementDriftReconciledPayload(drift, confirmed))}); err != nil {
		return err
	}
	if drift.SystemDesignID != "" {
		return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.drift_resolved", At: drift.ResolvedAt,
			Payload: core.JSONPayload(store.RequirementDesignDriftResolvedPayload(ws, drift, confirmed))})
	}
	return nil
}

// Drift resolution owns this proposal transaction; confirmation remains an operator act.
func proposeDriftRequirement(ctx context.Context, tx *sql.Tx, ws string, d monitor.Drift) error {
	var currentVersion sql.NullInt64
	var high int
	err := tx.QueryRowContext(ctx, "SELECT current_version,statement_high_water_mark FROM requirements WHERE workspace_id=? AND id=? FOR UPDATE", ws, d.RequirementID).Scan(&currentVersion, &high)
	if errors.Is(err, sql.ErrNoRows) {
		return monitor.ErrUnknownRequirementID
	}
	if err != nil {
		return translateBackendConflict(err)
	}
	if !currentVersion.Valid {
		return monitor.ErrRequirementIDInvalid
	}
	var current core.RequirementVersion
	var data, metadata []byte
	err = tx.QueryRowContext(ctx, "SELECT content,statements_json,confirmed,COALESCE(parent_id,''),requirement_metadata FROM requirement_versions WHERE workspace_id=? AND requirement_id=? AND version=?", ws, d.RequirementID, currentVersion.Int64).Scan(&current.Content, &data, &current.Confirmed, &current.ParentID, &metadata)
	if err != nil {
		return translateBackendConflict(err)
	}
	if !current.Confirmed {
		return monitor.ErrRequirementIDInvalid
	}
	current.RequirementID = d.RequirementID
	current.Version = int(currentVersion.Int64)
	current.Workspace = ws
	if err = json.Unmarshal(data, &current.Statements); err != nil {
		return translateBackendConflict(err)
	}
	if current.RequirementMetadata, err = store.DecodeRequirementMetadata(metadata); err != nil {
		return translateBackendConflict(err)
	}
	proposal, err := store.DriftAmendmentVersion(d, current)
	if err != nil {
		return translateBackendConflict(err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT version,statements_json FROM requirement_versions WHERE workspace_id=? AND requirement_id=?", ws, d.RequirementID)
	if err != nil {
		return translateBackendConflict(err)
	}
	latest := 0
	var issued []string
	for rows.Next() {
		var n int
		var raw []byte
		if err = rows.Scan(&n, &raw); err != nil {
			rows.Close()
			return translateBackendConflict(err)
		}
		if n > latest {
			latest = n
		}
		var statements []core.RequirementStatement
		if err = json.Unmarshal(raw, &statements); err != nil {
			rows.Close()
			return translateBackendConflict(err)
		}
		for _, statement := range statements {
			issued = append(issued, statement.ID)
			for _, ac := range statement.AcceptanceCriteria {
				issued = append(issued, ac.ID)
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return translateBackendConflict(err)
	}
	if err = core.ValidateRequirementRevision(high, issued, proposal.Statements); err != nil {
		return translateBackendConflict(err)
	}
	data, err = json.Marshal(proposal.Statements)
	if err != nil {
		return translateBackendConflict(err)
	}
	if metadata, err = store.EncodeRequirementMetadata(proposal.RequirementMetadata); err != nil {
		return translateBackendConflict(err)
	}
	now := time.Now().UTC()
	proposal.Version = latest + 1
	if _, err = writeRow(ctx, tx, rowWrite{table: "requirement_versions", operation: "INSERT", values: map[string]any{"workspace_id": ws, "requirement_id": d.RequirementID, "version": proposal.Version, "content": proposal.Content, "statements_json": data, "origin": string(proposal.Origin), "origin_drift_id": d.ID, "confirmed": false, "created_at": now, "parent_id": nullString(proposal.ParentID), "requirement_metadata": nullString(string(metadata))}}); err != nil {
		return translateBackendConflict(err)
	}
	if _, err = activityExec(ctx, tx, ws, "UPDATE requirements SET updated_at=? WHERE workspace_id=? AND id=?", now, ws, d.RequirementID); err != nil {
		return translateBackendConflict(err)
	}
	_, err = appendWorkspaceEvent(ctx, tx, ws, "requirement.version_proposed", map[string]any{"workspace_id": ws, "requirement_id": d.RequirementID, "version": proposal.Version, "origin": proposal.Origin, "origin_drift_id": d.ID, "statement_count": len(proposal.Statements)})
	return translateBackendConflict(err)
}

func (s *Store) MonitorOriginsForTasks(ctx context.Context, taskIDs []string) (map[string]monitor.ObservationRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorOriginsForTasks")
	result := make(map[string]monitor.ObservationRecord, len(taskIDs))
	if len(taskIDs) == 0 {
		return result, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(taskIDs)), ",")
	args := []any{ws}
	for _, id := range taskIDs {
		args = append(args, id)
	}
	// The task sources are read first and matched in Go, so the observation
	// read needs no correlated subquery.
	kinds := map[string]string{}
	rawTasks, err := backendRows(ctx, s.db, "SELECT id,source FROM tasks WHERE workspace_id=? AND id IN ("+placeholders+")", args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	taskRows := ssBatchFailureRows(ctx, "MonitorOriginsForTasks", "sources", rawTasks)
	for taskRows.Next() {
		var id, source string
		if err := taskRows.Scan(&id, &source); err != nil {
			taskRows.Close()
			return nil, translateBackendConflict(err)
		}
		if kind, monitored := strings.CutPrefix(source, "monitor:"); monitored && kind != "" {
			kinds[id] = kind
		}
	}
	if err := taskRows.Close(); err != nil {
		return nil, translateBackendConflict(err)
	}
	if err := taskRows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	if len(kinds) == 0 {
		return result, nil
	}
	raw, err := backendRows(ctx, s.db, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=? AND task_id IN ("+placeholders+") ORDER BY task_id,created_at,identity", args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	rows := ssBatchFailureRows(ctx, "MonitorOriginsForTasks", "observations", raw)
	defer rows.Close()
	for rows.Next() {
		record, err := scanObservation(rows, ws)
		if err != nil {
			return nil, translateBackendConflict(err)
		}
		if _, seen := result[record.TaskID]; seen || kinds[record.TaskID] != string(record.Kind) {
			continue
		}
		result[record.TaskID] = record
	}
	if err = rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return result, nil
}
