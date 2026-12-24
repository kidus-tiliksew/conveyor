package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// lockClaimRowTx locks one order row and reads only what a claim check
// compares: its identity, stage, state, owner, attempt, and clocks.
func lockClaimRowTx(ctx context.Context, tx pgx.Tx, workOrderID string) (core.WorkOrder, error) {
	var order core.WorkOrder
	var lease, deadline *time.Time
	err := tx.QueryRow(ctx, `SELECT id,task_id,job_id,stage,state,claimant_id,session_id,attempt_id,worker_id,
		COALESCE(companion_id,''),COALESCE(owner_user_id,''),COALESCE(agent_handle,''),lease_expires_at,execution_deadline
		FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), workOrderID).
		Scan(&order.ID, &order.TaskID, &order.JobID, &order.Stage, &order.State, &order.ClaimantID, &order.SessionID, &order.AttemptID, &order.WorkerID,
			&order.CompanionID, &order.OwnerUserID, &order.AgentHandle, &lease, &deadline)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if lease != nil {
		order.LeaseExpiresAt = lease.UTC()
	}
	if deadline != nil {
		order.ExecutionDeadline = deadline.UTC()
	}
	return order, nil
}

// attemptObservationsTx reads the observations of one kind that an attempt
// already recorded. A replay repeats one of them exactly.
func attemptObservationsTx(ctx context.Context, tx pgx.Tx, taskID string, observation core.ContextObservation) ([]core.Event, error) {
	rows, err := tx.Query(ctx, `SELECT kind,payload_json FROM events
		WHERE workspace_id=$1 AND task_id=$2 AND kind=$3 AND payload_json->>'attempt_id'=$4 ORDER BY at,id`,
		workspace(ctx), taskID, observation.Kind, observation.AttemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []core.Event{}
	for rows.Next() {
		var event core.Event
		if err = rows.Scan(&event.Kind, &event.Payload); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// insertClaimDeliveryTx saves one claim's record in the claim transaction, so
// a failed write also undoes the claim.
func insertClaimDeliveryTx(ctx context.Context, tx pgx.Tx, workOrderID, attemptID string, record core.ClaimDelivery) error {
	if err := store.ValidateClaimDelivery(workOrderID, attemptID, record); err != nil {
		return err
	}
	record = record.Clone()
	_, err := tx.Exec(ctx, `INSERT INTO work_order_delivery
		(workspace_id,work_order_id,attempt_id,selected_ids,diff_design_ids,parent_present,parent_digest,parent_bytes,parent_fence_bytes)
		VALUES ($1,$2,$3,$4::jsonb,$5::jsonb,$6,$7,$8,$9)`,
		workspace(ctx), workOrderID, attemptID, core.JSONPayload(record.SelectedIDs), core.JSONPayload(record.DiffDesignIDs),
		record.Parent.Present, record.Parent.Digest, record.Parent.Bytes, record.Parent.FenceBytes)
	return err
}

// GetClaimDelivery reads one attempt's row by its whole key.
func (s *Store) GetClaimDelivery(ctx context.Context, workOrderID, attemptID string) (core.ClaimDelivery, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetClaimDelivery")
	var record core.ClaimDelivery
	var selected, diffDesigns []byte
	err := s.boundary.QueryRow(ctx, `SELECT selected_ids,diff_design_ids,parent_present,parent_digest,parent_bytes,parent_fence_bytes
		FROM work_order_delivery WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id=$3`, workspace(ctx), workOrderID, attemptID).
		Scan(&selected, &diffDesigns, &record.Parent.Present, &record.Parent.Digest, &record.Parent.Bytes, &record.Parent.FenceBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ClaimDelivery{}, false, nil
	}
	if err != nil {
		return core.ClaimDelivery{}, false, err
	}
	if err = json.Unmarshal(selected, &record.SelectedIDs); err != nil {
		return core.ClaimDelivery{}, false, err
	}
	if err = json.Unmarshal(diffDesigns, &record.DiffDesignIDs); err != nil {
		return core.ClaimDelivery{}, false, err
	}
	return record, true, nil
}

// GetDeliveryTask selects the task's identity columns and its dependency IDs.
func (s *Store) GetDeliveryTask(ctx context.Context, id string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDeliveryTask")
	var task core.Task
	err := s.boundary.QueryRow(ctx, `SELECT id,workspace_id,repo_name,COALESCE(parent_task_id,''),origin_spec_version,origin_sub_id
		FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id).
		Scan(&task.ID, &task.Workspace, &task.Repo, &task.ParentTaskID, &task.OriginSpecVersion, &task.OriginSubID)
	if err != nil {
		return core.Task{}, notFound(err, "task %s", id)
	}
	rows, err := s.boundary.Query(ctx, `SELECT dependency.id
		FROM task_dependencies edge
		JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
			AND dependency.id=edge.depends_on_task_id
		WHERE edge.workspace_id=$1 AND edge.task_id=$2
		ORDER BY dependency.id`, workspace(ctx), id)
	if err != nil {
		return core.Task{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var relation core.TaskRelation
		if err = rows.Scan(&relation.ID); err != nil {
			return core.Task{}, err
		}
		task.Dependencies = append(task.Dependencies, relation)
	}
	if err = rows.Err(); err != nil {
		return core.Task{}, err
	}
	return task, nil
}

// GetLiveDeliveryMetadata applies the scope test of ListGovernanceDesigns in
// the database and selects no design content.
func (s *Store) GetLiveDeliveryMetadata(ctx context.Context, repository string, attached map[string]int) (store.DeliveryDesigns, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetLiveDeliveryMetadata")
	var result store.DeliveryDesigns
	rows, err := s.boundary.Query(ctx, `SELECT d.id,d.title,v.version
		FROM system_designs d JOIN system_design_versions v
		  ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
		WHERE d.workspace_id=$1 AND d.archived_at IS NULL AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(v.governs) AS governed_scope
			WHERE jsonb_typeof(governed_scope)='object' AND governed_scope->>'repository'=$2
			  AND jsonb_typeof(governed_scope->'paths')='array' AND governed_scope->'paths'<>'[]'::jsonb
		) ORDER BY d.id`, workspace(ctx), repository)
	if err != nil {
		return store.DeliveryDesigns{}, err
	}
	defer rows.Close()
	heads := []core.GovernanceDesignContext{}
	for rows.Next() {
		var design core.GovernanceDesignContext
		if err = rows.Scan(&design.ID, &design.Title, &design.Version); err != nil {
			return store.DeliveryDesigns{}, err
		}
		heads = append(heads, design)
	}
	if err = rows.Err(); err != nil {
		return store.DeliveryDesigns{}, err
	}
	pinned, err := s.attachedDeliveryDesigns(ctx, attached)
	if err != nil {
		return store.DeliveryDesigns{}, err
	}
	result.Designs = store.MergeDeliveryDesigns(heads, pinned)
	counts, err := s.boundary.Query(ctx, `SELECT status,COUNT(*) FROM decisions WHERE workspace_id=$1 GROUP BY status`, workspace(ctx))
	if err != nil {
		return store.DeliveryDesigns{}, err
	}
	defer counts.Close()
	for counts.Next() {
		var status string
		var count int
		if err = counts.Scan(&status, &count); err != nil {
			return store.DeliveryDesigns{}, err
		}
		result.ConfirmedDecisions, result.HasDecisions = store.CountDeliveryDecision(core.DecisionStatus(status), count, result.ConfirmedDecisions, result.HasDecisions)
	}
	if err = counts.Err(); err != nil {
		return store.DeliveryDesigns{}, err
	}
	return result, nil
}

// attachedDeliveryDesigns reads the attached designs at their attached
// versions. The outer join keeps a design whose version is missing, so the
// read can refuse it instead of dropping it.
func (s *Store) attachedDeliveryDesigns(ctx context.Context, attached map[string]int) ([]core.GovernanceDesignContext, error) {
	designs := []core.GovernanceDesignContext{}
	if len(attached) == 0 {
		return designs, nil
	}
	ids, versions := make([]string, 0, len(attached)), make([]int32, 0, len(attached))
	for id, version := range attached {
		ids, versions = append(ids, id), append(versions, int32(version))
	}
	rows, err := s.boundary.Query(ctx, `SELECT d.id,d.title,d.archived_at IS NOT NULL,d.superseded_by,q.version,v.version IS NOT NULL
		FROM unnest($2::text[],$3::integer[]) AS q(id,version)
		JOIN system_designs d ON d.workspace_id=$1 AND d.id=q.id
		LEFT JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=q.version
		ORDER BY d.id`, workspace(ctx), ids, versions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var design core.GovernanceDesignContext
		var found bool
		if err = rows.Scan(&design.ID, &design.Title, &design.Archived, &design.SupersededBy, &design.Version, &found); err != nil {
			return nil, err
		}
		if !found {
			return nil, notFound(pgx.ErrNoRows, "system design %s version %d", design.ID, design.Version)
		}
		designs = append(designs, design)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return designs, nil
}

// GetDeliveryAuthority extracts the identities inside the database, so neither
// snapshot leaves it.
func (s *Store) GetDeliveryAuthority(ctx context.Context, workOrderID string) (store.DeliveryAuthority, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDeliveryAuthority")
	var requirements, governance []byte
	err := s.boundary.QueryRow(ctx, `SELECT
		CASE WHEN wo.served_requirement_snapshot IS NULL OR jsonb_typeof(wo.served_requirement_snapshot)='null' THEN NULL ELSE COALESCE((
			SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object('id',r.value->'id','title',r.value->'title','version',r.value->'version','archived',r.value->'archived')) ORDER BY r.ordinality)
			FROM jsonb_array_elements(CASE WHEN jsonb_typeof(wo.served_requirement_snapshot)='array' THEN wo.served_requirement_snapshot ELSE '[]'::jsonb END) WITH ORDINALITY AS r(value,ordinality)
		),'[]'::jsonb) END,
		CASE WHEN gs.digest IS NULL THEN NULL ELSE jsonb_build_object('designs',COALESCE((
			SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object('id',d.value->'id','title',d.value->'title','version',d.value->'version')) ORDER BY d.ordinality)
			FROM jsonb_array_elements(CASE WHEN jsonb_typeof(gs.content->'designs')='array' THEN gs.content->'designs' ELSE '[]'::jsonb END) WITH ORDINALITY AS d(value,ordinality)
		),'[]'::jsonb)) END
		FROM work_orders wo
		LEFT JOIN governance_snapshots gs ON gs.workspace_id=wo.workspace_id AND gs.digest=wo.governance_snapshot_digest
		WHERE wo.workspace_id=$1 AND wo.id=$2`, workspace(ctx), workOrderID).Scan(&requirements, &governance)
	if err != nil {
		return store.DeliveryAuthority{}, notFound(err, "work order %s", workOrderID)
	}
	var authority store.DeliveryAuthority
	if requirements != nil {
		if err = json.Unmarshal(requirements, &authority.Requirements); err != nil {
			return store.DeliveryAuthority{}, err
		}
	}
	if governance != nil {
		if err = json.Unmarshal(governance, &authority.Governance); err != nil {
			return store.DeliveryAuthority{}, err
		}
	}
	return authority, nil
}

// RefusesLapsedLease reports that a claim which finds a lapsed lease saves the
// expiry and is refused.
func (s *Store) RefusesLapsedLease() bool { return true }
