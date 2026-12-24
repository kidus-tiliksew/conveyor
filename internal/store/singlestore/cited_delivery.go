package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// claimRowTx reads only what a claim check compares: the order's identity,
// stage, state, owner, attempt, and clocks. The caller holds the task lock that
// every writer of the row takes.
func claimRowTx(ctx context.Context, tx *sql.Tx, workOrderID string) (core.WorkOrder, error) {
	var order core.WorkOrder
	var lease, deadline sql.NullTime
	err := documentRow(ctx, tx, `SELECT id,task_id,job_id,stage,state,claimant_id,session_id,attempt_id,worker_id,
		COALESCE(companion_id,''),COALESCE(owner_user_id,''),COALESCE(agent_handle,''),lease_expires_at,execution_deadline
		FROM work_orders WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), workOrderID).
		Scan(&order.ID, &order.TaskID, &order.JobID, &order.Stage, &order.State, &order.ClaimantID, &order.SessionID, &order.AttemptID, &order.WorkerID,
			&order.CompanionID, &order.OwnerUserID, &order.AgentHandle, &lease, &deadline)
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", workOrderID)
	}
	if lease.Valid {
		order.LeaseExpiresAt = lease.Time.UTC()
	}
	if deadline.Valid {
		order.ExecutionDeadline = deadline.Time.UTC()
	}
	return order, nil
}

// taskAssigneePairTx reads only the task's two assignee columns. With lock it
// takes the row lock, so it waits for an assignment that wrote the row and
// returns what that assignment committed.
func taskAssigneePairTx(ctx context.Context, tx *sql.Tx, taskID string, lock bool) (*core.TaskAssignee, error) {
	query := `SELECT COALESCE(assignee_user_id,''),COALESCE(assignee_companion_id,'') FROM tasks WHERE workspace_id=? AND id=?`
	if lock {
		query += ` FOR UPDATE`
	}
	var userID, companionID string
	if err := documentRow(ctx, tx, query, documentWorkspace(ctx), taskID).Scan(&userID, &companionID); err != nil {
		return nil, notFound(err, "task %s", taskID)
	}
	switch {
	case companionID != "":
		return &core.TaskAssignee{CompanionID: companionID}, nil
	case userID != "":
		return &core.TaskAssignee{UserID: userID}, nil
	}
	return nil, nil
}

// attemptObservationsTx reads the observations of one kind that an attempt
// already recorded. A replay repeats one of them exactly.
func attemptObservationsTx(ctx context.Context, tx *sql.Tx, taskID string, observation core.ContextObservation) ([]core.Event, error) {
	rows, err := documentRows(ctx, tx, `SELECT kind,payload_json FROM events_columnstore
		WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind=? AND JSON_EXTRACT_STRING(payload_json,'attempt_id')=? ORDER BY at,id`,
		documentWorkspace(ctx), taskID, observation.Kind, observation.AttemptID)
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
func insertClaimDeliveryTx(ctx context.Context, tx *sql.Tx, workOrderID, attemptID string, record core.ClaimDelivery) error {
	if err := store.ValidateClaimDelivery(workOrderID, attemptID, record); err != nil {
		return err
	}
	record = record.Clone()
	_, err := documentExec(ctx, tx, `INSERT INTO work_order_delivery
		(workspace_id,work_order_id,attempt_id,selected_ids,diff_design_ids,parent_present,parent_digest,parent_bytes,parent_fence_bytes)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		documentWorkspace(ctx), workOrderID, attemptID, record.SelectedIDs, record.DiffDesignIDs,
		record.Parent.Present, record.Parent.Digest, record.Parent.Bytes, record.Parent.FenceBytes)
	return err
}

// GetClaimDelivery reads one attempt's row by its whole key.
func (s *Store) GetClaimDelivery(ctx context.Context, workOrderID, attemptID string) (core.ClaimDelivery, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetClaimDelivery")
	var record core.ClaimDelivery
	err := documentRow(ctx, s.db, `SELECT selected_ids,diff_design_ids,parent_present,parent_digest,parent_bytes,parent_fence_bytes
		FROM work_order_delivery WHERE workspace_id=? AND work_order_id=? AND attempt_id=?`, documentWorkspace(ctx), workOrderID, attemptID).
		Scan(&record.SelectedIDs, &record.DiffDesignIDs, &record.Parent.Present, &record.Parent.Digest, &record.Parent.Bytes, &record.Parent.FenceBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ClaimDelivery{}, false, nil
	}
	if err != nil {
		return core.ClaimDelivery{}, false, err
	}
	return record, true, nil
}

// GetDeliveryTask selects the task's identity columns and its dependency IDs.
func (s *Store) GetDeliveryTask(ctx context.Context, id string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDeliveryTask")
	var task core.Task
	var repository sql.NullString
	err := documentRow(ctx, s.db, `SELECT id,workspace_id,repo_name,COALESCE(parent_task_id,''),origin_spec_version,origin_sub_id
		FROM tasks WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id).
		Scan(&task.ID, &task.Workspace, &repository, &task.ParentTaskID, &task.OriginSpecVersion, &task.OriginSubID)
	if err != nil {
		return core.Task{}, notFound(err, "task %s", id)
	}
	task.Repo = repository.String
	rows, err := documentRows(ctx, s.db, `SELECT dependency.id
		FROM task_dependencies edge
		JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
			AND dependency.id=edge.depends_on_task_id
		WHERE edge.workspace_id=? AND edge.task_id=?
		ORDER BY dependency.id`, documentWorkspace(ctx), id)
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

// GetLiveDeliveryMetadata applies the scope test of ListGovernanceDesigns to
// the governed scopes alone and selects no design content.
func (s *Store) GetLiveDeliveryMetadata(ctx context.Context, repository string, attached map[string]int) (store.DeliveryDesigns, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetLiveDeliveryMetadata")
	var result store.DeliveryDesigns
	rows, err := documentRows(ctx, s.db, `SELECT d.id,d.title,v.version,v.governs
		FROM system_designs d JOIN system_design_versions v
		  ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
		WHERE d.workspace_id=? AND d.archived_at IS NULL ORDER BY d.id`, documentWorkspace(ctx))
	if err != nil {
		return store.DeliveryDesigns{}, err
	}
	defer rows.Close()
	heads := []core.GovernanceDesignContext{}
	for rows.Next() {
		var design core.GovernanceDesignContext
		var raw []byte
		if err = rows.Scan(&design.ID, &design.Title, &design.Version, &raw); err != nil {
			return store.DeliveryDesigns{}, err
		}
		var governs []core.GovernedScope
		if err = json.Unmarshal(raw, &governs); err != nil {
			return store.DeliveryDesigns{}, err
		}
		if core.GovernsRepositoryPaths(governs, repository) {
			heads = append(heads, design)
		}
	}
	if err = rows.Err(); err != nil {
		return store.DeliveryDesigns{}, err
	}
	pinned, err := s.attachedDeliveryDesigns(ctx, attached)
	if err != nil {
		return store.DeliveryDesigns{}, err
	}
	result.Designs = store.MergeDeliveryDesigns(heads, pinned)
	counts, err := documentRows(ctx, s.db, `SELECT status,COUNT(*) FROM decisions WHERE workspace_id=? GROUP BY status`, documentWorkspace(ctx))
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
	clauses := make([]string, 0, len(attached))
	args := make([]any, 0, 2*len(attached)+1)
	for id, version := range attached {
		clauses = append(clauses, "(v.document_id=? AND v.version=?)")
		args = append(args, id, version)
	}
	placeholders := make([]string, 0, len(attached))
	args = append(args, documentWorkspace(ctx))
	for id := range attached {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := documentRows(ctx, s.db, `SELECT d.id,d.title,d.archived_at IS NOT NULL,d.superseded_by,v.version
		FROM system_designs d
		LEFT JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND (`+strings.Join(clauses, " OR ")+`)
		WHERE d.workspace_id=? AND d.id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY d.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var design core.GovernanceDesignContext
		var version sql.NullInt64
		if err = rows.Scan(&design.ID, &design.Title, &design.Archived, &design.SupersededBy, &version); err != nil {
			return nil, err
		}
		if !version.Valid {
			return nil, notFound(sql.ErrNoRows, "system design %s version %d", design.ID, attached[design.ID])
		}
		design.Version = int(version.Int64)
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
	var authority store.DeliveryAuthority
	var hasRequirements bool
	var digest string
	err := documentRow(ctx, s.db, `SELECT COALESCE(JSON_GET_TYPE(wo.served_requirement_snapshot),'null')<>'null',COALESCE(gs.digest,'')
		FROM work_orders wo
		LEFT JOIN governance_snapshots gs ON gs.workspace_id=wo.workspace_id AND gs.digest=wo.governance_snapshot_digest
		WHERE wo.workspace_id=? AND wo.id=?`, documentWorkspace(ctx), workOrderID).Scan(&hasRequirements, &digest)
	if err != nil {
		return store.DeliveryAuthority{}, notFound(err, "work order %s", workOrderID)
	}
	if hasRequirements {
		authority.Requirements = []core.ServedRequirementContext{}
		rows, err := documentRows(ctx, s.db, `SELECT COALESCE(JSON_EXTRACT_STRING(r.table_col,'id'),''),COALESCE(JSON_EXTRACT_STRING(r.table_col,'title'),''),
			COALESCE(JSON_EXTRACT_BIGINT(r.table_col,'version'),0),JSON_EXTRACT_JSON(r.table_col,'archived')
			FROM work_orders wo JOIN TABLE(JSON_TO_ARRAY(CASE WHEN JSON_GET_TYPE(wo.served_requirement_snapshot)='array' THEN wo.served_requirement_snapshot ELSE '[]' END)) r
			WHERE wo.workspace_id=? AND wo.id=?`, documentWorkspace(ctx), workOrderID)
		if err != nil {
			return store.DeliveryAuthority{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var requirement core.ServedRequirementContext
			var version int64
			var archived []byte
			if err = rows.Scan(&requirement.ID, &requirement.Title, &version, &archived); err != nil {
				return store.DeliveryAuthority{}, err
			}
			requirement.Version = int(version)
			if err = decodeOptionalJSON(archived, &requirement.Archived); err != nil {
				return store.DeliveryAuthority{}, err
			}
			authority.Requirements = append(authority.Requirements, requirement)
		}
		if err = rows.Err(); err != nil {
			return store.DeliveryAuthority{}, err
		}
	}
	if digest == "" {
		return authority, nil
	}
	authority.Governance = &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}}
	rows, err := documentRows(ctx, s.db, `SELECT COALESCE(JSON_EXTRACT_STRING(d.table_col,'id'),''),COALESCE(JSON_EXTRACT_STRING(d.table_col,'title'),''),
		COALESCE(JSON_EXTRACT_BIGINT(d.table_col,'version'),0)
		FROM governance_snapshots gs JOIN TABLE(JSON_TO_ARRAY(`+governancePinArraySQL("designs")+`)) d
		WHERE gs.workspace_id=? AND gs.digest=?`, documentWorkspace(ctx), digest)
	if err != nil {
		return store.DeliveryAuthority{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var design core.GovernanceDesignContext
		var version int64
		if err = rows.Scan(&design.ID, &design.Title, &version); err != nil {
			return store.DeliveryAuthority{}, err
		}
		design.Version = int(version)
		authority.Governance.Designs = append(authority.Governance.Designs, design)
	}
	if err = rows.Err(); err != nil {
		return store.DeliveryAuthority{}, err
	}
	return authority, nil
}

// RefusesLapsedLease reports that a claim which finds a lapsed lease saves the
// expiry and is refused.
func (s *Store) RefusesLapsedLease() bool { return true }
