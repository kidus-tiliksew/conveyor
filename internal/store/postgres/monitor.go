package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// monitorInFlightMergeQuery is shared with the PostgreSQL EXPLAIN integration
// test so the plan assertion covers the production query (component-monitor-drift; component-persistence; DEC-38).
const monitorInFlightMergeQuery = `SELECT e.task_id, e.at FROM events e
			WHERE e.workspace_id=$1 AND e.kind='merge.requested'
			  AND e.payload_json->>'repository'=$2
			  AND e.at > $3
			  AND NOT EXISTS (
				SELECT 1 FROM events later
				WHERE later.workspace_id=e.workspace_id AND later.task_id=e.task_id
				  AND (
					later.kind IN ('merge.confirmed','merge.reconciled')
					OR (later.kind='merge.failed' AND later.payload_json->>'reason_code' IN ('forge_merge_failed','merged_head_mismatch'))
				  )
				  AND (later.at > e.at OR (later.at = e.at AND later.id > e.id))
			  )
			ORDER BY e.at, e.id LIMIT 1`

func (s *Store) AuditTask(ctx context.Context, taskID, kind string, payload map[string]any) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AuditTask")
	return s.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: kind, Payload: core.JSONPayload(payload)})
}

func (s *Store) AuditMonitor(ctx context.Context, kind string, payload map[string]any) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AuditMonitor")
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.boundary.Exec(ctx, `
INSERT INTO monitor_activity (workspace_id,kind,payload_json)
VALUES ($1,$2,$3::jsonb)`, workspace(ctx), kind, string(data))
	return err
}

func (s *Store) WithMonitorSignalClassLock(ctx context.Context, repository string, kind monitor.SignalKind, fn func(context.Context) error) error {
	key := "conveyor:monitor-signal:" + workspace(ctx) + ":" + repository + ":" + string(kind)
	return s.withDetachedAdvisoryLock(ctx, key, fn)
}

func (s *Store) FindOpenMonitorTask(ctx context.Context, repository string, kind monitor.SignalKind) (string, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "FindOpenMonitorTask")
	query := `SELECT id FROM tasks
		WHERE workspace_id=$1 AND repo_name=$2 AND source=$3 AND state NOT IN ('merged','closed')
		ORDER BY created_at,id LIMIT 1`
	var taskID string
	if err := s.boundary.QueryRow(ctx, query, workspace(ctx), repository, "monitor:"+string(kind)).Scan(&taskID); errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	return taskID, true, nil
}

func (s *Store) MonitorMergeCommitState(ctx context.Context, repository, commitSHA string, committedAt, now time.Time, bound time.Duration) (monitor.MergeState, string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorMergeCommitState")
	commitSHA = strings.TrimSpace(commitSHA)
	repository = strings.TrimSpace(repository)
	if commitSHA == "" || repository == "" {
		return monitor.MergeNone, "", nil
	}
	ws := workspace(ctx)
	var recordedTask string
	err := s.boundary.QueryRow(ctx, `SELECT e.task_id FROM events e
		WHERE e.workspace_id=$1
		  AND e.kind IN ('merge.confirmed','merge.reconciled')
		  AND e.payload_json->>'repository'=$2
		  AND e.payload_json->>'merge_commit_sha'=$3
		ORDER BY e.at, e.id LIMIT 1`, ws, repository, commitSHA).Scan(&recordedTask)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return monitor.MergeNone, "", err
	}
	var inFlightTask string
	var requestAt time.Time
	if recordedTask == "" && bound > 0 && now.Sub(committedAt) < bound {
		err = s.boundary.QueryRow(ctx, monitorInFlightMergeQuery, ws, repository, now.Add(-bound)).Scan(&inFlightTask, &requestAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return monitor.MergeNone, "", err
		}
	}
	state, taskID := monitor.DecideMergeState(recordedTask, inFlightTask, committedAt, requestAt, now, bound)
	return state, taskID, nil
}

func (s *Store) RequirementExists(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RequirementExists")
	var exists bool
	err := s.boundary.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM requirements WHERE workspace_id=$1 AND id=$2
	)`, workspace(ctx), id).Scan(&exists)
	return exists, err
}

func (s *Store) ResolveCausalSystemDesignMerge(ctx context.Context, documentID, repository, commitSHA string, causalEventID int64, driftID string, matchingPaths []string, recordJudgment bool) (monitor.SystemDesignMergeJudgment, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ResolveCausalSystemDesignMerge")
	if causalEventID <= 0 || commitSHA == "" {
		return monitor.SystemDesignMergeJudgment{}, nil
	}
	var result monitor.SystemDesignMergeJudgment
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var causalTaskID string
		var causalAt time.Time
		if err := tx.QueryRow(ctx, `SELECT causal.task_id,causal.at FROM events causal
			JOIN tasks causal_task ON causal_task.workspace_id=causal.workspace_id AND causal_task.id=causal.task_id
			WHERE causal.workspace_id=$1 AND causal.id=$2 AND causal_task.repo_name=$3
			AND causal.kind IN ('merge.confirmed','merge.reconciled')
			AND causal.payload_json->>'head_sha'=$4`, workspace(ctx), causalEventID, repository, commitSHA).Scan(&causalTaskID, &causalAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		result.CausalEventValid = true
		lockKey := "conveyor:design-merge-judgment:" + documentID + ":" + strconv.FormatInt(causalEventID, 10)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lockKey); err != nil {
			return err
		}
		readHeld := func() error {
			var contextKind string
			var attachedVersion int
			contextErr := tx.QueryRow(ctx, `SELECT kind,COALESCE((payload_json->>'version')::integer,0)
				FROM events WHERE workspace_id=$1 AND task_id=$2 AND (at, id) < ($5::timestamptz, $3::bigint)
					AND kind IN ('task.context_design_added','task.context_design_removed')
					AND payload_json->>'id'=$4 ORDER BY at DESC, id DESC LIMIT 1`, workspace(ctx), causalTaskID, causalEventID, documentID, causalAt).Scan(&contextKind, &attachedVersion)
			if contextErr != nil && !errors.Is(contextErr, pgx.ErrNoRows) {
				return contextErr
			}
			if contextErr == nil && contextKind == store.TaskContextDesignAdded {
				result.AttachedVersion = attachedVersion
			}
			return nil
		}
		if recordJudgment {
			// In a hand-off the design the task held decides, and a proposal
			// does not. This check runs before any write, so a design the task
			// did not hold leaves no suppression record and a judged merge
			// writes nothing.
			if err := readHeld(); err != nil || result.AttachedVersion <= 0 {
				return err
			}
			// Earlier releases stored the judgment as a consultation with the
			// delivery_no_revision marker. Any other consultation is a reading
			// and judges nothing.
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE workspace_id=$1
				AND (kind='system_design.merge_judged' OR kind='system_design.consulted' AND payload_json->>'consultation'='delivery_no_revision')
				AND payload_json->>'document_id'=$2 AND payload_json->>'merge_event_id'=$3)`, workspace(ctx), documentID, strconv.FormatInt(causalEventID, 10)).Scan(&result.Judged); err != nil || result.Judged {
				return err
			}
		}
		var eventID int64
		var version int
		var confirmed bool
		proposalErr := tx.QueryRow(ctx, `SELECT proposal.id,(proposal.payload_json->>'version')::integer,version.confirmed
			FROM events proposal
			JOIN system_design_versions version ON version.workspace_id=proposal.workspace_id
			 AND version.document_id=proposal.payload_json->>'document_id'
			 AND version.version=(proposal.payload_json->>'version')::integer
			WHERE proposal.workspace_id=$1 AND (proposal.at, proposal.id) < ($5::timestamptz, $2::bigint) AND proposal.kind='system_design.version_proposed'
			 AND proposal.payload_json->>'document_id'=$3 AND proposal.payload_json->>'origin_task_id'=$4
			ORDER BY proposal.at DESC, proposal.id DESC LIMIT 1`, workspace(ctx), causalEventID, documentID, causalTaskID, causalAt).Scan(&eventID, &version, &confirmed)
		if proposalErr != nil && !errors.Is(proposalErr, pgx.ErrNoRows) {
			return proposalErr
		}
		if proposalErr == nil {
			var existingDrift, existingStatus string
			existingErr := tx.QueryRow(ctx, `SELECT payload_json->>'drift_id',payload_json->>'proposal_status'
				FROM monitor_activity WHERE workspace_id=$1 AND kind='system_design.drift_suppressed'
					 AND payload_json->>'proposal_event_id'=$2 ORDER BY at,id LIMIT 1`, workspace(ctx), strconv.FormatInt(eventID, 10)).Scan(&existingDrift, &existingStatus)
			if existingErr == nil {
				if existingDrift == driftID {
					result.Proposal = monitor.ProposalSuppression{EventID: eventID, Status: existingStatus}
				}
			} else if !errors.Is(existingErr, pgx.ErrNoRows) {
				return existingErr
			} else {
				status := "pending"
				if confirmed {
					status = "confirmed"
				}
				payload, marshalErr := json.Marshal(map[string]any{"document_id": documentID, "drift_id": driftID, "merge_event_id": causalEventID, "proposal_event_id": eventID, "proposal_status": status, "proposal_version": version, "matching_paths": matchingPaths})
				if marshalErr != nil {
					return marshalErr
				}
				if _, insertErr := tx.Exec(ctx, `INSERT INTO monitor_activity(workspace_id,kind,payload_json) VALUES($1,'system_design.drift_suppressed',$2::jsonb)`, workspace(ctx), string(payload)); insertErr != nil {
					return insertErr
				}
				result.Proposal = monitor.ProposalSuppression{EventID: eventID, Status: status}
			}
		}
		if !recordJudgment {
			if result.Proposal.EventID != 0 {
				return nil
			}
			return readHeld()
		}
		paths := slices.Clone(matchingPaths)
		slices.Sort(paths)
		if err := insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.merge_judged", At: causalAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace(ctx), "document_id": documentID, "version": result.AttachedVersion,
			"delivery_task_id": causalTaskID, "merge_event_id": causalEventID, "merge_head_sha": commitSHA,
			"matching_paths": paths,
		})}); err != nil {
			return err
		}
		result.Judged = true
		return nil
	})
	return result, err
}

func (s *Store) Observe(ctx context.Context, observation monitor.Observation) (monitor.ObservationRecord, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "Observe")
	// The record must name the bound workspace before any insert or
	// deduplication; SQL below predicates on that same value
	// (component-monitor-drift).
	if _, err := store.MonitorRecordWorkspace(ctx, observation.WorkspaceID); err != nil {
		return monitor.ObservationRecord{}, false, err
	}
	if observation.ChangedPaths == nil {
		observation.ChangedPaths = []string{}
	}
	contextJSON, err := json.Marshal(observation.Context)
	if err != nil {
		return monitor.ObservationRecord{}, false, err
	}
	var hints any
	if observation.Hints != nil {
		raw, marshalErr := json.Marshal(observation.Hints)
		if marshalErr != nil {
			return monitor.ObservationRecord{}, false, marshalErr
		}
		hints = string(raw)
	}
	identity := observation.Identity()
	tag, err := s.boundary.Exec(ctx, `
INSERT INTO monitor_observations (
 workspace_id,identity,repository,kind,occurrence_id,source_url,commit_sha,
 pull_request_number,check_run_id,requirement_id,changed_paths,causal_event_id,observed_at,context_json,hint_context_json,created_at,updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,''),$11,$12,$13,$14::jsonb,$15::jsonb,$13,$13)
ON CONFLICT (workspace_id,identity) DO NOTHING`,
		workspace(ctx), identity, observation.Repository, observation.Kind, observation.OccurrenceID,
		observation.SourceURL, observation.CommitSHA, observation.PullRequestNumber, observation.CheckRunID,
		observation.RequirementID, observation.ChangedPaths, nullableMonitorEventID(observation.CausalEventID), observation.ObservedAt, string(contextJSON), hints)
	if err != nil {
		return monitor.ObservationRecord{}, false, err
	}
	fresh := tag.RowsAffected() == 1
	if !fresh {
		if _, err = s.boundary.Exec(ctx, `
UPDATE monitor_observations SET deduplicated_count=deduplicated_count+1,
 changed_paths=CASE WHEN cardinality($4::text[])>0 THEN $4 ELSE changed_paths END,
 causal_event_id=COALESCE($5,causal_event_id),
 state='deduplicated', updated_at=$3
WHERE workspace_id=$1 AND identity=$2`, workspace(ctx), identity, observation.ObservedAt, observation.ChangedPaths, nullableMonitorEventID(observation.CausalEventID)); err != nil {
			return monitor.ObservationRecord{}, false, err
		}
	}
	record, err := s.getObservation(ctx, identity)
	return record, fresh, err
}

const observationColumns = `repository,kind,occurrence_id,source_url,commit_sha,pull_request_number,check_run_id,
	 COALESCE(requirement_id,''),changed_paths,COALESCE(causal_event_id,0),observed_at,context_json,COALESCE(hint_context_json,'null'::jsonb),task_id,task_outcome,state,
 deduplicated_count,forge_error_category,last_error,created_at,updated_at`

func (s *Store) getObservation(ctx context.Context, identity string) (monitor.ObservationRecord, error) {
	return scanObservation(s.boundary.QueryRow(ctx, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=$1 AND identity=$2", workspace(ctx), identity), workspace(ctx))
}

func scanObservation(row interface{ Scan(...any) error }, ws string) (monitor.ObservationRecord, error) {
	var record monitor.ObservationRecord
	var kind string
	var contextJSON []byte
	var hintsJSON []byte
	var taskID *string
	err := row.Scan(&record.Repository, &kind, &record.OccurrenceID, &record.SourceURL, &record.CommitSHA,
		&record.PullRequestNumber, &record.CheckRunID, &record.RequirementID, &record.ChangedPaths, &record.CausalEventID, &record.ObservedAt,
		&contextJSON, &hintsJSON, &taskID, &record.TaskOutcome, &record.State, &record.DeduplicatedCount,
		&record.ForgeErrorCategory, &record.LastError, &record.CreatedAt, &record.UpdatedAt)
	if err != nil {
		return monitor.ObservationRecord{}, err
	}
	record.WorkspaceID, record.Kind = ws, monitor.SignalKind(kind)
	if taskID != nil {
		record.TaskID = *taskID
	}
	_ = json.Unmarshal(contextJSON, &record.Context)
	if string(hintsJSON) != "null" {
		record.Hints = &monitor.HintContext{}
		_ = json.Unmarshal(hintsJSON, record.Hints)
	}
	return record, nil
}

// requireMonitorTask confirms the task belongs to the bound workspace, which
// the tasks(id) foreign keys cannot (component-monitor-drift invariant 19). It
// takes no row lock: the lock it replaced only serialized the retired per-task
// drift count, and the drift primary key and the observation row lock guard
// the writes themselves.
func requireMonitorTask(ctx context.Context, tx pgx.Tx, taskID string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace(ctx), taskID).Scan(&id)
}

// linkObservationTx links the observation unless it already links that task,
// and reports whether it wrote the link. A link to another task is refused.
func linkObservationTx(ctx context.Context, tx pgx.Tx, identity, taskID, outcome string) (bool, error) {
	var linkedTask *string
	if err := tx.QueryRow(ctx, `SELECT task_id FROM monitor_observations
		WHERE workspace_id=$1 AND identity=$2 FOR UPDATE`, workspace(ctx), identity).Scan(&linkedTask); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, fmt.Errorf("monitor observation %s not found", identity)
		}
		return false, err
	}
	if linkedTask != nil {
		if *linkedTask != taskID {
			return false, fmt.Errorf("monitor observation %s already links task %s", identity, *linkedTask)
		}
		return false, nil
	}
	if err := requireMonitorTask(ctx, tx, taskID); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx, `UPDATE monitor_observations SET task_id=$3,task_outcome=$4,state='task_linked',updated_at=now()
		WHERE workspace_id=$1 AND identity=$2`, workspace(ctx), identity, taskID, outcome)
	return err == nil, err
}

func (s *Store) LinkTask(ctx context.Context, identity, taskID, outcome string) (monitor.ObservationRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "LinkTask")
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		_, err := linkObservationTx(ctx, tx, identity, taskID, outcome)
		return err
	})
	if err != nil {
		return monitor.ObservationRecord{}, err
	}
	return s.getObservation(ctx, identity)
}

// LinkRecoveryTask commits the link, the task event, and the activity row
// together (component-persistence invariant 5).
func (s *Store) LinkRecoveryTask(ctx context.Context, identity, taskID string, taskPayload, activityPayload map[string]any) (monitor.ObservationRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "LinkRecoveryTask")
	if _, err := store.RequireActor(ctx); err != nil {
		return monitor.ObservationRecord{}, err
	}
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		linked, err := linkObservationTx(ctx, tx, identity, taskID, monitor.OutcomeRecoveryObserved)
		if err != nil || !linked {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: monitor.EventRecoveryObserved, Payload: core.JSONPayload(taskPayload)}); err != nil {
			return err
		}
		activity, err := json.Marshal(activityPayload)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO monitor_activity (workspace_id,kind,payload_json) VALUES ($1,$2,$3::jsonb)`,
			workspace(ctx), monitor.EventRecoveryObserved, string(activity))
		return err
	})
	if err != nil {
		return monitor.ObservationRecord{}, err
	}
	return s.getObservation(ctx, identity)
}

func (s *Store) RecordDrift(ctx context.Context, drift monitor.Drift) (monitor.Drift, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordDrift")
	if _, err := store.MonitorRecordWorkspace(ctx, drift.WorkspaceID); err != nil {
		return monitor.Drift{}, false, err
	}
	if drift.MatchingPaths == nil {
		drift.MatchingPaths = []string{}
	}
	matchingPaths, err := json.Marshal(drift.MatchingPaths)
	if err != nil {
		return monitor.Drift{}, false, err
	}
	fresh := false
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repository_drift WHERE workspace_id=$1 AND id=$2)`, workspace(ctx), drift.ID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
		if err := requireMonitorTask(ctx, tx, drift.TaskID); err != nil {
			return err
		}
		tag, insertErr := tx.Exec(ctx, `
INSERT INTO repository_drift (
 workspace_id,id,repository,kind,source_url,commit_sha,requirement_id,system_design_id,system_design_version,causal_event_id,matching_paths,task_id,detected_at
) VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,''),NULLIF($9,0),NULLIF($10,0),$11,$12,$13)
ON CONFLICT (workspace_id,id) DO NOTHING`,
			workspace(ctx), drift.ID, drift.Repository, drift.Kind, drift.SourceURL,
			drift.CommitSHA, drift.RequirementID, drift.SystemDesignID, drift.SystemDesignVersion, drift.CausalEventID, matchingPaths, drift.TaskID, drift.DetectedAt)
		if insertErr != nil {
			return insertErr
		}
		fresh = tag.RowsAffected() == 1
		if fresh && drift.SystemDesignID != "" {
			return insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.drift_detected", At: drift.DetectedAt, Payload: core.JSONPayload(map[string]any{
				"workspace_id": workspace(ctx), "document_id": drift.SystemDesignID, "version": drift.SystemDesignVersion,
				"drift_id": drift.ID, "causal_event_id": drift.CausalEventID, "matching_paths": drift.MatchingPaths,
			})})
		}
		return nil
	})
	if err != nil {
		return monitor.Drift{}, false, err
	}
	current, err := s.getDrift(ctx, drift.ID)
	return current, fresh, err
}

const driftColumns = `id,repository,kind,source_url,commit_sha,COALESCE(requirement_id,''),COALESCE(system_design_id,''),COALESCE(system_design_version,0),COALESCE(causal_event_id,0),matching_paths,task_id,detected_at,resolved_at,outcome`

func (s *Store) getDrift(ctx context.Context, id string) (monitor.Drift, error) {
	return scanDrift(s.boundary.QueryRow(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=$1 AND id=$2", workspace(ctx), id), workspace(ctx))
}

func scanDrift(row interface{ Scan(...any) error }, ws string) (monitor.Drift, error) {
	var drift monitor.Drift
	var kind string
	var resolvedAt *time.Time
	err := row.Scan(&drift.ID, &drift.Repository, &kind, &drift.SourceURL, &drift.CommitSHA,
		&drift.RequirementID, &drift.SystemDesignID, &drift.SystemDesignVersion, &drift.CausalEventID, &drift.MatchingPaths, &drift.TaskID, &drift.DetectedAt, &resolvedAt, &drift.Outcome)
	if err != nil {
		return monitor.Drift{}, err
	}
	drift.WorkspaceID, drift.Kind = ws, monitor.SignalKind(kind)
	if resolvedAt != nil {
		drift.ResolvedAt = *resolvedAt
	}
	return drift, nil
}

const driftResolutionSelect = `SELECT id,repository,kind,source_url,commit_sha,
			COALESCE(requirement_id,''),COALESCE(system_design_id,''),COALESCE(system_design_version,0),COALESCE(causal_event_id,0),matching_paths,task_id,detected_at,resolved_at,outcome
			FROM repository_drift WHERE workspace_id=$1 AND id=$2`

func scanResolutionDrift(ctx context.Context, tx pgx.Tx, id, suffix string) (monitor.Drift, error) {
	var drift monitor.Drift
	var kind string
	var resolvedAt *time.Time
	if err := tx.QueryRow(ctx, driftResolutionSelect+suffix, workspace(ctx), id).
		Scan(&drift.ID, &drift.Repository, &kind, &drift.SourceURL, &drift.CommitSHA,
			&drift.RequirementID, &drift.SystemDesignID, &drift.SystemDesignVersion, &drift.CausalEventID, &drift.MatchingPaths, &drift.TaskID, &drift.DetectedAt, &resolvedAt, &drift.Outcome); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return monitor.Drift{}, store.Missingf("drift %s not found", id)
		}
		return monitor.Drift{}, err
	}
	drift.WorkspaceID, drift.Kind = workspace(ctx), monitor.SignalKind(kind)
	if resolvedAt != nil {
		drift.ResolvedAt = *resolvedAt
	}
	return drift, nil
}

func (s *Store) ResolveDrift(ctx context.Context, id, outcome, requirementID string) (monitor.Drift, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ResolveDrift")
	requirementID = strings.TrimSpace(requirementID)
	if outcome != "requirements_amended" && outcome != "design_document_updated" && outcome != "conflict_resolved" && outcome != "change_reverted" {
		return monitor.Drift{}, store.Refusef("unsupported audited reconciliation outcome %q", outcome)
	}
	if outcome != "requirements_amended" && requirementID != "" {
		return monitor.Drift{}, fmt.Errorf("%w: outcome %s", monitor.ErrRequirementIDNotAllowed, outcome)
	}
	var drift monitor.Drift
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if outcome == "requirements_amended" {
			var err error
			drift, err = proposeDriftAmendmentTx(ctx, tx, q, id, requirementID)
			return err
		}
		var err error
		// Archive and dismissal lock the design before its drift. This outcome
		// also needs both, so it finds the design without a lock, locks it, and
		// then locks and checks the drift again.
		var designVersion *int
		designID := ""
		if outcome == "design_document_updated" {
			discovered, err := scanResolutionDrift(ctx, tx, id, "")
			if err != nil {
				return err
			}
			if designID = discovered.SystemDesignID; designID != "" && discovered.ResolvedAt.IsZero() {
				if err = tx.QueryRow(ctx, `SELECT current_version FROM system_designs WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), designID).Scan(&designVersion); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return store.Refusef("drift %s requires a confirmed replacement version for system design %s", id, designID)
					}
					return err
				}
			}
		}
		if drift, err = scanResolutionDrift(ctx, tx, id, " FOR UPDATE"); err != nil {
			return err
		}
		if !drift.ResolvedAt.IsZero() {
			return nil
		}
		now := time.Now().UTC()
		if outcome == "design_document_updated" {
			if drift.SystemDesignID == "" {
				return store.Refusef("drift %s cannot resolve as design_document_updated without a system design", id)
			}
			if drift.SystemDesignID != designID {
				// The locked design is not the one this drift names now.
				return store.ErrRetryable
			}
			if designVersion == nil || *designVersion <= drift.SystemDesignVersion {
				return store.Refusef("drift %s requires a confirmed replacement version for system design %s", id, drift.SystemDesignID)
			}
			var confirmed bool
			if err := tx.QueryRow(ctx, `SELECT confirmed FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspace(ctx), drift.SystemDesignID, *designVersion).Scan(&confirmed); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return store.Refusef("drift %s requires a confirmed replacement version for system design %s", id, drift.SystemDesignID)
				}
				return err
			}
			if !confirmed {
				return store.Refusef("drift %s requires a confirmed replacement version for system design %s", id, drift.SystemDesignID)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE repository_drift SET requirement_id=NULLIF($3,''),resolved_at=$4,outcome=$5
			WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, drift.RequirementID, now, outcome); err != nil {
			return err
		}
		drift.Outcome, drift.ResolvedAt = outcome, now
		if err := insertEvent(ctx, q, core.Event{TaskID: drift.TaskID, Kind: "monitor.drift_reconciled", At: now, Payload: core.JSONPayload(map[string]any{
			"drift_id": drift.ID, "outcome": drift.Outcome, "resolved_at": drift.ResolvedAt, "requirement_id": drift.RequirementID,
		})}); err != nil {
			return err
		}
		if drift.SystemDesignID != "" {
			return insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.drift_resolved", At: now, Payload: core.JSONPayload(map[string]any{
				"workspace_id": workspace(ctx), "document_id": drift.SystemDesignID, "drift_id": drift.ID, "outcome": drift.Outcome, "resolved_at": drift.ResolvedAt,
			})})
		}
		return nil
	})
	return drift, err
}

// proposeDriftAmendmentTx records requirements_amended as a requirement
// proposal and leaves the drift open, linked through the proposal's
// origin_drift_id. Confirming that version closes the drift inside the
// confirmation transaction (reconcileConfirmedRequirementDriftTx); dismissing
// it leaves the drift open (DEC-46; req-delivery-and-forge AC-4.2, AC-4.3).
//
// Confirmation locks the requirement before the drift. This path discovers
// the drift's requirement without a lock, locks that requirement, then locks
// and revalidates the drift, so both paths take the same order.
func proposeDriftAmendmentTx(ctx context.Context, tx pgx.Tx, q *db.Queries, id, requirementID string) (monitor.Drift, error) {
	discovered, err := scanResolutionDrift(ctx, tx, id, "")
	if err != nil {
		return monitor.Drift{}, err
	}
	// A drift already closed needs no requirement lock: the replay below
	// reports it as recorded.
	target := ""
	if discovered.ResolvedAt.IsZero() {
		target = requirementID
		if requirementID != "" && discovered.RequirementID != "" && requirementID != discovered.RequirementID {
			return monitor.Drift{}, fmt.Errorf("%w: drift %s is already linked to requirement %s", monitor.ErrRequirementIDInvalid, id, discovered.RequirementID)
		}
		if discovered.RequirementID != "" {
			target = discovered.RequirementID
		}
		if target == "" {
			return monitor.Drift{}, fmt.Errorf("%w: drift %s cannot resolve as requirements_amended", monitor.ErrRequirementIDMissing, id)
		}
	}
	var currentVersion *int32
	var highWaterMark int
	var archived bool
	if target != "" {
		if err = tx.QueryRow(ctx, `SELECT current_version,statement_high_water_mark,archived_at IS NOT NULL AS archived FROM requirements
			WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), target).
			Scan(&currentVersion, &highWaterMark, &archived); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return monitor.Drift{}, fmt.Errorf("%w: %s", monitor.ErrUnknownRequirementID, target)
			}
			return monitor.Drift{}, err
		}
	}
	drift, err := scanResolutionDrift(ctx, tx, id, " FOR UPDATE")
	if err != nil {
		return monitor.Drift{}, err
	}
	if !drift.ResolvedAt.IsZero() {
		if requirementID != "" && requirementID != drift.RequirementID {
			return monitor.Drift{}, fmt.Errorf("%w: drift %s is linked to requirement %s", monitor.ErrRequirementIDInvalid, id, drift.RequirementID)
		}
		return drift, nil
	}
	if drift.RequirementID != "" && drift.RequirementID != target {
		return monitor.Drift{}, fmt.Errorf("%w: drift %s is already linked to requirement %s", monitor.ErrRequirementIDInvalid, id, drift.RequirementID)
	}
	drift.RequirementID = target
	// The locked requirement read supplies the flag, and only the locked drift
	// read shows that the drift is still open: a closed drift replays above
	// even when its requirement is archived now. Refusing before the version
	// checks keeps a pending amendment from passing as a retry.
	if archived {
		return monitor.Drift{}, &store.RequirementArchivedError{RequirementID: target}
	}
	if currentVersion == nil {
		return monitor.Drift{}, fmt.Errorf("%w: requirement %s has no confirmed current version", monitor.ErrRequirementIDInvalid, target)
	}
	current, err := scanRequirementVersion(tx.QueryRow(ctx, requirementVersionSelect+
		` WHERE workspace_id=$1 AND requirement_id=$2 AND version=$3`, workspace(ctx), target, *currentVersion), target, int(*currentVersion))
	if err != nil {
		return monitor.Drift{}, err
	}
	if !current.Confirmed {
		return monitor.Drift{}, fmt.Errorf("%w: requirement %s current version is not confirmed", monitor.ErrRequirementIDInvalid, target)
	}
	link := func() error {
		_, err := tx.Exec(ctx, `UPDATE repository_drift SET requirement_id=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, target)
		return err
	}
	var pending int
	err = tx.QueryRow(ctx, `SELECT version FROM requirement_versions
		WHERE workspace_id=$1 AND requirement_id=$2 AND origin_drift_id=$3 AND origin=$4 AND NOT confirmed AND NOT retired
		ORDER BY version DESC LIMIT 1`, workspace(ctx), target, drift.ID, string(core.RequirementOriginDriftAmendment)).Scan(&pending)
	if err == nil {
		return drift, link()
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return monitor.Drift{}, err
	}
	proposal, err := store.DriftAmendmentVersion(drift, current)
	if err != nil {
		return monitor.Drift{}, store.Refuse(err)
	}
	var latestVersion int
	var issued []string
	if err = tx.QueryRow(ctx, `SELECT coalesce(max(rv.version),0),
		coalesce(array_agg(DISTINCT ids.id) FILTER (WHERE ids.id IS NOT NULL),'{}')
		FROM requirement_versions rv
		LEFT JOIN LATERAL jsonb_array_elements(rv.statements_json) statement ON true
		LEFT JOIN LATERAL (
		  SELECT statement->>'id' AS id
		  UNION ALL
		  SELECT criterion->>'id' FROM jsonb_array_elements(coalesce(statement->'acceptance_criteria','[]'::jsonb)) criterion
		) ids ON true
		WHERE rv.workspace_id=$1 AND rv.requirement_id=$2`, workspace(ctx), target).
		Scan(&latestVersion, &issued); err != nil {
		return monitor.Drift{}, err
	}
	if err = core.ValidateRequirementRevision(highWaterMark, issued, proposal.Statements); err != nil {
		return monitor.Drift{}, store.Refuse(err)
	}
	statements, err := marshalRequirementStatements(proposal.Statements)
	if err != nil {
		return monitor.Drift{}, err
	}
	metadata, err := store.EncodeRequirementMetadata(proposal.RequirementMetadata)
	if err != nil {
		return monitor.Drift{}, err
	}
	now := time.Now().UTC()
	proposal.Workspace, proposal.Version, proposal.CreatedAt = workspace(ctx), latestVersion+1, now
	if _, err = tx.Exec(ctx, `INSERT INTO requirement_versions
		(workspace_id,requirement_id,version,content,statements_json,origin,origin_session_id,origin_drift_id,confirmed,created_at,parent_id,requirement_metadata)
		VALUES ($1,$2,$3,$4,$5,$6,'',$7,false,$8,NULLIF($9,''),$10)`, workspace(ctx), target,
		proposal.Version, proposal.Content, statements, string(proposal.Origin), drift.ID, now, proposal.ParentID, metadata); err != nil {
		return monitor.Drift{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE requirements SET updated_at=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), target, now); err != nil {
		return monitor.Drift{}, err
	}
	if err = insertRequirementEvent(ctx, q, "requirement.version_proposed", map[string]any{
		"workspace_id": workspace(ctx), "requirement_id": target,
		"version": proposal.Version, "origin": proposal.Origin,
		"origin_drift_id": drift.ID, "statement_count": len(proposal.Statements),
	}); err != nil {
		return monitor.Drift{}, err
	}
	return drift, link()
}

// reconcileConfirmedRequirementDriftTx runs inside requirement confirmation,
// after the requirement row lock. It closes only the unresolved drift in the
// same workspace and requirement that the confirmed drift-amendment version
// names (DEC-46; req-delivery-and-forge AC-4.2). An error rolls the whole
// confirmation back.
func reconcileConfirmedRequirementDriftTx(ctx context.Context, tx pgx.Tx, q *db.Queries, requirementID string, confirmed core.RequirementVersion) error {
	if confirmed.Origin != core.RequirementOriginDriftAmendment || confirmed.OriginDriftID == "" {
		return nil
	}
	drift := monitor.Drift{ID: confirmed.OriginDriftID, RequirementID: requirementID, ResolvedAt: confirmed.ConfirmedAt}
	err := tx.QueryRow(ctx, `UPDATE repository_drift SET resolved_at=$4,outcome='requirements_amended'
		WHERE workspace_id=$1 AND id=$2 AND requirement_id=$3 AND resolved_at IS NULL
		RETURNING COALESCE(task_id,''),COALESCE(system_design_id,'')`, workspace(ctx), drift.ID, requirementID, drift.ResolvedAt).
		Scan(&drift.TaskID, &drift.SystemDesignID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: drift.TaskID, Kind: "monitor.drift_reconciled", At: drift.ResolvedAt,
		Payload: core.JSONPayload(store.RequirementDriftReconciledPayload(drift, confirmed))}); err != nil {
		return err
	}
	if drift.SystemDesignID != "" {
		return insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.drift_resolved", At: drift.ResolvedAt,
			Payload: core.JSONPayload(store.RequirementDesignDriftResolvedPayload(workspace(ctx), drift, confirmed))})
	}
	return nil
}

func nullableMonitorEventID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func (s *Store) MonitorStatus(ctx context.Context, enabled bool, now time.Time) (monitor.Status, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorStatus")
	status, err := s.monitorStatusBase(ctx, enabled)
	if err != nil {
		return monitor.Status{}, err
	}
	if status.Activity, err = s.monitorActivityRows(ctx, `
SELECT id,kind,payload_json,at FROM monitor_activity
WHERE workspace_id=$1 ORDER BY at,id`, workspace(ctx)); err != nil {
		return monitor.Status{}, err
	}
	if status.Observations, err = s.monitorObservationRows(ctx, "SELECT "+observationColumns+" FROM monitor_observations WHERE workspace_id=$1 ORDER BY created_at,identity", workspace(ctx)); err != nil {
		return monitor.Status{}, err
	}
	if status.Drift, err = s.ListUnresolvedDrift(ctx); err != nil {
		return monitor.Status{}, err
	}
	status.DriftCount = len(status.Drift)
	for _, item := range status.Drift {
		if age := now.Sub(item.DetectedAt); age > status.OldestDriftAge {
			status.OldestDriftAge = age
		}
	}
	return status, nil
}

// MonitorStatusPage counts each history of the workspace and selects one
// parameterized LIMIT/OFFSET page of it, newest first, so it decodes only the
// page's rows. Observations sort by created_at and then identity bytes, and
// activity by at and then id. Open drift pages the same way, oldest first. The
// counts come from their own statements, so a concurrent write can shift them
// and the page boundaries (component-monitor-drift; DEC-197).
func (s *Store) MonitorStatusPage(ctx context.Context, enabled bool, now time.Time, page monitor.StatusPageQuery) (monitor.Status, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorStatusPage")
	if err := page.Validate(); err != nil {
		return monitor.Status{}, err
	}
	// An unbound context names no workspace to count or page, so the read
	// refuses it, as the memory and SingleStore page reads do.
	if workspace(ctx) == "" {
		return monitor.Status{}, store.ErrWorkspaceRequired
	}
	status, err := s.monitorStatusBase(ctx, enabled)
	if err != nil {
		return monitor.Status{}, err
	}
	var activityTotal, observationsTotal int
	if err = s.boundary.QueryRow(ctx, `SELECT count(*) FROM monitor_activity WHERE workspace_id=$1`, workspace(ctx)).Scan(&activityTotal); err != nil {
		return monitor.Status{}, err
	}
	if status.Activity, err = s.monitorActivityRows(ctx, `
SELECT id,kind,payload_json,at FROM monitor_activity
WHERE workspace_id=$1 ORDER BY at DESC,id DESC LIMIT $2 OFFSET $3`, workspace(ctx), page.Limit, page.Offset); err != nil {
		return monitor.Status{}, err
	}
	if err = s.boundary.QueryRow(ctx, `SELECT count(*) FROM monitor_observations WHERE workspace_id=$1`, workspace(ctx)).Scan(&observationsTotal); err != nil {
		return monitor.Status{}, err
	}
	if status.Observations, err = s.monitorObservationRows(ctx, "SELECT "+observationColumns+` FROM monitor_observations
WHERE workspace_id=$1 ORDER BY created_at DESC,identity COLLATE "C" DESC LIMIT $2 OFFSET $3`, workspace(ctx), page.Limit, page.Offset); err != nil {
		return monitor.Status{}, err
	}
	if status.Activity == nil {
		status.Activity = []monitor.Activity{}
	}
	if status.Observations == nil {
		status.Observations = []monitor.ObservationRecord{}
	}
	status.SetHistoryTotals(observationsTotal, activityTotal)
	if err = s.monitorStatusDrift(ctx, &status, now, page); err != nil {
		return monitor.Status{}, err
	}
	return status, nil
}

// monitorStatusBase reads the workspace's repository status rows into a new
// status.
func (s *Store) monitorStatusBase(ctx context.Context, enabled bool) (monitor.Status, error) {
	status := monitor.Status{WorkspaceID: workspace(ctx), Enabled: enabled}
	statusRows, err := s.boundary.Query(ctx, `
SELECT repository,last_successful_at,current_error,forge_error_category,backoff_until
FROM monitor_status WHERE workspace_id=$1`, workspace(ctx))
	if err != nil {
		return monitor.Status{}, err
	}
	defer statusRows.Close()
	var repositories []monitor.RepositoryStatus
	for statusRows.Next() {
		var row monitor.RepositoryStatus
		var lastSuccess, backoff *time.Time
		if err = statusRows.Scan(&row.Repository, &lastSuccess, &row.CurrentError, &row.ForgeErrorCategory, &backoff); err != nil {
			return monitor.Status{}, err
		}
		if lastSuccess != nil {
			row.LastSuccessfulAt = *lastSuccess
		}
		if backoff != nil {
			row.BackoffUntil = *backoff
		}
		repositories = append(repositories, row)
	}
	if err = statusRows.Err(); err != nil {
		return monitor.Status{}, err
	}
	status.SetRepositories(repositories)
	return status, nil
}

// monitorActivityRows reads the activity rows a query selects. It keeps the
// existing decode rule: a payload that does not decode reads as empty.
func (s *Store) monitorActivityRows(ctx context.Context, query string, args ...any) ([]monitor.Activity, error) {
	rows, err := s.boundary.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []monitor.Activity
	for rows.Next() {
		var activity monitor.Activity
		var payload []byte
		activity.WorkspaceID = workspace(ctx)
		if err = rows.Scan(&activity.ID, &activity.Kind, &payload, &activity.At); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(payload, &activity.Payload)
		result = append(result, activity)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// monitorObservationRows reads the observation rows a query selects.
func (s *Store) monitorObservationRows(ctx context.Context, query string, args ...any) ([]monitor.ObservationRecord, error) {
	rows, err := s.boundary.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []monitor.ObservationRecord
	for rows.Next() {
		record, scanErr := scanObservation(rows, workspace(ctx))
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, record)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// monitorStatusDrift sets one page of the workspace's open drift, oldest
// first by detected_at and then id, and an empty page as an empty list. The
// count and the oldest age come from their own statement over every open
// record, whatever the page (component-monitor-drift; DEC-197).
func (s *Store) monitorStatusDrift(ctx context.Context, status *monitor.Status, now time.Time, page monitor.StatusPageQuery) error {
	var oldest *time.Time
	if err := s.boundary.QueryRow(ctx, `SELECT COUNT(*),MIN(detected_at) FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL`, workspace(ctx)).Scan(&status.DriftCount, &oldest); err != nil {
		return err
	}
	if oldest != nil {
		status.OldestDriftAge = max(0, now.Sub(*oldest))
	}
	rows, err := s.boundary.Query(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL ORDER BY detected_at,id LIMIT $2 OFFSET $3", workspace(ctx), page.Limit, page.Offset)
	if err != nil {
		return err
	}
	defer rows.Close()
	status.Drift = []monitor.Drift{}
	for rows.Next() {
		drift, err := scanDrift(rows, workspace(ctx))
		if err != nil {
			return err
		}
		status.Drift = append(status.Drift, drift)
	}
	return rows.Err()
}

func (s *Store) ListUnresolvedDrift(ctx context.Context) ([]monitor.Drift, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListUnresolvedDrift")
	rows, err := s.boundary.Query(ctx, "SELECT "+driftColumns+" FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL ORDER BY detected_at,id", workspace(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []monitor.Drift
	for rows.Next() {
		drift, err := scanDrift(rows, workspace(ctx))
		if err != nil {
			return nil, err
		}
		result = append(result, drift)
	}
	return result, rows.Err()
}

func (s *Store) ListRequirementPageDrift(ctx context.Context, requirementIDs, taskIDs []string) ([]monitor.Drift, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListRequirementPageDrift")
	requirements, tasks := store.DriftSelectionIDs(requirementIDs), store.DriftSelectionIDs(taskIDs)
	if len(requirements) == 0 && len(tasks) == 0 {
		return nil, nil
	}
	rows, err := s.boundary.Query(ctx, "SELECT "+driftColumns+` FROM repository_drift
		WHERE workspace_id=$1 AND resolved_at IS NULL
		  AND (requirement_id=ANY($2::text[]) OR task_id=ANY($3::text[]))
		ORDER BY detected_at,id`, workspace(ctx), requirements, tasks)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []monitor.Drift
	for rows.Next() {
		drift, scanErr := scanDrift(rows, workspace(ctx))
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, drift)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) ListPageDesignDriftCounts(ctx context.Context, designIDs []string) (map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListPageDesignDriftCounts")
	counts := map[string]int{}
	designs := store.DriftSelectionIDs(designIDs)
	if len(designs) == 0 {
		return counts, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT system_design_id,COUNT(*)
		FROM repository_drift
		WHERE workspace_id=$1 AND resolved_at IS NULL AND system_design_id=ANY($2::text[])
		GROUP BY system_design_id`, workspace(ctx), designs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var documentID string
		var count int
		if err = rows.Scan(&documentID, &count); err != nil {
			return nil, err
		}
		counts[documentID] = count
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}

func (s *Store) ListActiveSystemDesignDriftCounts(ctx context.Context) (map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListActiveSystemDesignDriftCounts")
	rows, err := s.boundary.Query(ctx, `SELECT system_design_id,count(*)
		FROM repository_drift
		WHERE workspace_id=$1 AND resolved_at IS NULL AND system_design_id IS NOT NULL
		GROUP BY system_design_id`, workspace(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var documentID string
		var count int
		if err = rows.Scan(&documentID, &count); err != nil {
			return nil, err
		}
		counts[documentID] = count
	}
	return counts, rows.Err()
}

func (s *Store) RecordMonitorSuccess(ctx context.Context, repository string, at time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordMonitorSuccess")
	if repository == "" {
		return monitor.ErrRepositoryRequired
	}
	_, err := s.boundary.Exec(ctx, `
INSERT INTO monitor_status (workspace_id,repository,last_successful_at) VALUES ($1,$2,$3)
ON CONFLICT (workspace_id,repository) DO UPDATE SET last_successful_at=$3,current_error='',forge_error_category='',backoff_until=NULL`,
		workspace(ctx), repository, at)
	return err
}

func (s *Store) RecordMonitorFailure(ctx context.Context, repository, category, detail string, backoffUntil time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordMonitorFailure")
	if repository == "" {
		return monitor.ErrRepositoryRequired
	}
	_, err := s.boundary.Exec(ctx, `
INSERT INTO monitor_status (workspace_id,repository,current_error,forge_error_category,backoff_until)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (workspace_id,repository) DO UPDATE SET current_error=$3,forge_error_category=$4,backoff_until=$5`,
		workspace(ctx), repository, detail, category, backoffUntil)
	return err
}

func (s *Store) MonitorTip(ctx context.Context, repository string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MonitorTip")
	if repository == "" {
		return "", monitor.ErrRepositoryRequired
	}
	var tip string
	err := s.boundary.QueryRow(ctx, `SELECT last_processed_tip FROM monitor_status WHERE workspace_id=$1 AND repository=$2`,
		workspace(ctx), repository).Scan(&tip)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return tip, err
}

func (s *Store) AdvanceMonitorTip(ctx context.Context, repository, expected, next string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdvanceMonitorTip")
	if repository == "" {
		return false, monitor.ErrRepositoryRequired
	}
	if next == "" {
		return false, monitor.ErrTipRequired
	}
	// The single statement compares and moves under the row lock, so concurrent
	// passes can't both win. Only an empty expected may create the row.
	statement := `UPDATE monitor_status SET last_processed_tip=$3 WHERE workspace_id=$1 AND repository=$2 AND last_processed_tip=$4`
	arguments := []any{workspace(ctx), repository, next, expected}
	if expected == "" {
		statement = `
INSERT INTO monitor_status (workspace_id,repository,last_processed_tip) VALUES ($1,$2,$3)
ON CONFLICT (workspace_id,repository) DO UPDATE SET last_processed_tip=$3 WHERE monitor_status.last_processed_tip=''`
		arguments = arguments[:3]
	}
	tag, err := s.boundary.Exec(ctx, statement, arguments...)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
