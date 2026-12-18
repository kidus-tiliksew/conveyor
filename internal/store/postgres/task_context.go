package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

func activatePendingTaskContextTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, documentID string, version int, design bool) error {
	addedKind, removedKind, activeKind := store.TaskContextRequirementAdded, store.TaskContextRequirementRemoved, store.TaskContextRequirementActive
	if design {
		addedKind, removedKind, activeKind = store.TaskContextDesignAdded, store.TaskContextDesignRemoved, store.TaskContextDesignActive
	}
	rows, err := tx.Query(ctx, `SELECT task_id,kind,payload_json FROM events
		WHERE workspace_id=$1 AND task_id IS NOT NULL AND kind=ANY($2::text[])
		  AND payload_json->>'id'=$3 ORDER BY task_id,at,id`, workspaceID, []string{addedKind, removedKind}, documentID)
	if err != nil {
		return err
	}
	byTask := map[string][]core.Event{}
	for rows.Next() {
		var taskID, kind string
		var payload json.RawMessage
		if err = rows.Scan(&taskID, &kind, &payload); err != nil {
			rows.Close()
			return err
		}
		byTask[taskID] = append(byTask[taskID], core.Event{TaskID: taskID, Kind: kind, Payload: payload})
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for taskID, events := range byTask {
		if !store.PendingTaskContextAttachment(events, documentID, version, design) {
			continue
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: activeKind,
			Payload: core.JSONPayload(map[string]any{"id": documentID, "version": version})}); err != nil {
			return err
		}
	}
	return nil
}

// repinTaskDesignContextTx advances each attached design of a task to its
// current confirmed version at an implement queue entry or a recovery. It
// reads each design row FOR SHARE.
func repinTaskDesignContextTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, taskID string, at time.Time) error {
	return advanceTaskDesignContextTx(ctx, tx, q, workspaceID, taskID, at, true)
}

// claimRepinTaskDesignContextTx advances the pins at an implement claim. It
// reads each design's committed current_version with a plain SELECT, so the
// claim, which already holds the task lock, never waits for a confirmation
// that holds the design row and then activates task context (DEC-185(2);
// feature-stops-clear-themselves).
func claimRepinTaskDesignContextTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, taskID string, at time.Time) error {
	return advanceTaskDesignContextTx(ctx, tx, q, workspaceID, taskID, at, false)
}

// advanceTaskDesignContextTx folds the task's active design attachments and
// appends one task.context_design_added event for each pin that
// store.AdvancedTaskContextDesignPins moves. shareDesigns reads each design
// row FOR SHARE; otherwise the read takes no row lock.
func advanceTaskDesignContextTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, taskID string, at time.Time, shareDesigns bool) error {
	rows, err := tx.Query(ctx, `SELECT kind,payload_json FROM events
		WHERE workspace_id=$1 AND task_id=$2 AND kind=ANY($3::text[]) ORDER BY at,id`,
		workspaceID, taskID, []string{store.TaskContextDesignAdded, store.TaskContextDesignRemoved})
	if err != nil {
		return err
	}
	events := make([]core.Event, 0)
	for rows.Next() {
		var event core.Event
		if err = rows.Scan(&event.Kind, &event.Payload); err != nil {
			rows.Close()
			return err
		}
		events = append(events, event)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	_, pinned := store.ActiveTaskContextReferences(events)
	confirmed := make(map[string]int, len(pinned))
	for id := range pinned {
		var current pgtype.Int4
		query := `SELECT current_version FROM system_designs
			WHERE workspace_id=$1 AND id=$2`
		if shareDesigns {
			query = `SELECT current_version FROM system_designs
			WHERE workspace_id=$1 AND id=$2 FOR SHARE`
		}
		err = tx.QueryRow(ctx, query, workspaceID, id).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if current.Valid {
			confirmed[id] = int(current.Int32)
		}
	}
	for _, design := range store.AdvancedTaskContextDesignPins(pinned, confirmed) {
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: store.TaskContextDesignAdded, At: at,
			Payload: core.JSONPayload(map[string]any{"id": design.ID, "version": design.Version})}); err != nil {
			return err
		}
	}
	return nil
}

func validateTaskContextTx(ctx context.Context, tx pgx.Tx, workspaceID string, input store.TaskContextInput) (store.TaskContextVersions, error) {
	versions := store.TaskContextVersions{Requirements: map[string]int{}, Designs: map[string]int{}}
	for _, id := range input.RequirementIDs {
		var current pgtype.Int4
		var archivedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT current_version,archived_at FROM requirements WHERE workspace_id=$1 AND id=$2 FOR SHARE`, workspaceID, id).Scan(&current, &archivedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.TaskContextVersions{}, &store.TaskContextReferenceError{Kind: "requirement", ID: id, Reason: store.ContextReasonNotFound}
		}
		if err != nil {
			return store.TaskContextVersions{}, err
		}
		if err := store.ValidateContextDocument("requirement", id, int(current.Int32), archivedAt != nil); err != nil {
			return store.TaskContextVersions{}, err
		}
		versions.Requirements[id] = int(current.Int32)
	}
	for _, id := range input.DesignIDs {
		var current pgtype.Int4
		var archivedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT current_version,archived_at FROM system_designs WHERE workspace_id=$1 AND id=$2 FOR SHARE`, workspaceID, id).Scan(&current, &archivedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.TaskContextVersions{}, &store.TaskContextReferenceError{Kind: "system design", ID: id, Reason: store.ContextReasonNotFound}
		}
		if err != nil {
			return store.TaskContextVersions{}, err
		}
		if err := store.ValidateContextDocument("system design", id, int(current.Int32), archivedAt != nil); err != nil {
			return store.TaskContextVersions{}, err
		}
		versions.Designs[id] = int(current.Int32)
	}
	return versions, nil
}

func (s *Store) UpdateTaskContext(ctx context.Context, taskID string, change store.TaskContextChange) (core.TaskContext, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateTaskContext")
	add, err := store.NormalizeTaskContextInput(change.Add)
	if err != nil {
		return core.TaskContext{}, err
	}
	remove, err := store.NormalizeTaskContextInput(change.Remove)
	if err != nil {
		return core.TaskContext{}, err
	}
	// wrote is set by the attempt that appends a context event; a retried
	// attempt starts over (component-operator-notifications invariant 17).
	wrote := false
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		wrote = false
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), taskID).Scan(&state); err != nil {
			return notFound(err, "task %s", taskID)
		}
		if core.TaskTerminal(core.TaskState(state)) {
			return store.ErrTaskTerminal
		}
		rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: pgtype.Text{String: taskID, Valid: true}, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		events := make([]core.Event, len(rows))
		for i := range rows {
			events[i] = eventFromDB(rows[i])
		}
		activeRequirements, activeDesigns := store.ActiveTaskContextReferences(events)
		versions, err := validateTaskContextTx(ctx, tx, workspace(ctx), add)
		if err != nil {
			return err
		}
		for _, id := range remove.RequirementIDs {
			if !activeRequirements[id] {
				return &store.TaskContextReferenceError{Kind: "requirement", ID: id, Reason: "is not attached to this task"}
			}
		}
		for _, id := range remove.DesignIDs {
			if activeDesigns[id] == 0 {
				return &store.TaskContextReferenceError{Kind: "system design", ID: id, Reason: "is not attached to this task"}
			}
		}
		now := time.Now().UTC()
		appendEvent := func(kind string, payload map[string]any) error {
			event := core.Event{TaskID: taskID, Kind: kind, At: now, Payload: core.JSONPayload(payload)}
			events = append(events, event)
			wrote = true
			return insertEvent(ctx, q, event)
		}
		for _, id := range add.RequirementIDs {
			if err := appendEvent(store.TaskContextRequirementAdded, store.RequirementAttachmentPayload(id, versions.Requirements[id])); err != nil {
				return err
			}
		}
		recordedVersions := store.ActiveTaskContextRequirementVersions(events)
		for _, id := range remove.RequirementIDs {
			if err := appendEvent(store.TaskContextRequirementRemoved, store.RequirementRemovalPayload(id, recordedVersions[id])); err != nil {
				return err
			}
		}
		for _, id := range add.DesignIDs {
			if err := appendEvent(store.TaskContextDesignAdded, map[string]any{"id": id, "version": versions.Designs[id]}); err != nil {
				return err
			}
			activeDesigns[id] = versions.Designs[id]
		}
		for _, id := range remove.DesignIDs {
			version := activeDesigns[id]
			if version == 0 {
				version = versions.Designs[id]
			}
			if err := appendEvent(store.TaskContextDesignRemoved, map[string]any{"id": id, "version": version}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return core.TaskContext{}, fmt.Errorf("update task context: %w", err)
	}
	if wrote {
		store.NoteMutationCommitted(ctx)
	}
	updated, err := store.TaskContextForTask(ctx, s, taskID)
	if err != nil && wrote {
		// The change is committed and only the response read failed
		// (component-operator-notifications invariant 17). An empty change
		// wrote nothing, so its failed read is a plain error.
		return core.TaskContext{}, &store.TaskContextCommittedError{Err: err}
	}
	return updated, err
}

func (s *Store) AttachSourcedTaskContext(ctx context.Context, taskID string, attachments []store.SourcedTaskContextAttachment) ([]store.SourcedTaskContextAttachment, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AttachSourcedTaskContext")
	normalized, err := store.NormalizeSourcedAttachments(attachments)
	if err != nil {
		return nil, err
	}
	var appended []store.SourcedTaskContextAttachment
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), taskID).Scan(&state); err != nil {
			return notFound(err, "task %s", taskID)
		}
		if core.TaskTerminal(core.TaskState(state)) {
			return store.ErrTaskTerminal
		}
		appended, err = attachSourcedTaskContextTx(ctx, tx, q, taskID, normalized)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("attach sourced task context: %w", err)
	}
	return appended, nil
}

// attachSourcedTaskContextTx appends sourced attachments on an open transaction.
// The caller holds the task lock when the public method is the caller.
func attachSourcedTaskContextTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string, attachments []store.SourcedTaskContextAttachment) ([]store.SourcedTaskContextAttachment, error) {
	requirements := make([]string, 0)
	designs := make([]string, 0)
	for _, item := range attachments {
		if item.Kind == store.TaskContextKindRequirement {
			requirements = append(requirements, item.ID)
		} else {
			designs = append(designs, item.ID)
		}
	}
	versions, err := validateTaskContextTx(ctx, tx, workspace(ctx), store.TaskContextInput{RequirementIDs: requirements, DesignIDs: designs})
	if err != nil {
		return nil, err
	}
	rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: pgtype.Text{String: taskID, Valid: true}, WorkspaceID: workspace(ctx)})
	if err != nil {
		return nil, err
	}
	events := make([]core.Event, len(rows))
	for i := range rows {
		events[i] = eventFromDB(rows[i])
	}
	activeRequirements, activeDesigns := store.ActiveTaskContextReferences(events)
	appended := make([]store.SourcedTaskContextAttachment, 0)
	now := time.Now().UTC()
	for _, item := range attachments {
		if store.SourcedAttachmentActive(activeRequirements, activeDesigns, item) {
			continue
		}
		version := versions.Requirements[item.ID]
		kind := store.TaskContextRequirementAdded
		if item.Kind == store.TaskContextKindSystemDesign {
			version = versions.Designs[item.ID]
			kind = store.TaskContextDesignAdded
			activeDesigns[item.ID] = version
		} else {
			activeRequirements[item.ID] = true
		}
		event := core.Event{TaskID: taskID, Kind: kind, At: now, Payload: core.JSONPayload(store.SourcedAttachmentPayload(item.Kind, item.ID, version, item.Source, item.Justification))}
		if err := insertEvent(ctx, q, event); err != nil {
			return nil, err
		}
		appended = append(appended, item)
	}
	return appended, nil
}

func (s *Store) AttachSubmissionGovernance(ctx context.Context, taskID, repository string, changedPaths []string, attribution store.SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AttachSubmissionGovernance")
	var result core.SubmissionGovernanceResult
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), taskID).Scan(&state); err != nil {
			return notFound(err, "task %s", taskID)
		}
		if core.TaskTerminal(core.TaskState(state)) {
			return store.ErrTaskTerminal
		}
		rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: pgtype.Text{String: taskID, Valid: true}, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		events := make([]core.Event, len(rows))
		for i := range rows {
			events[i] = eventFromDB(rows[i])
		}
		_, active := store.ActiveTaskContextReferences(events)

		scope, _ := json.Marshal([]map[string]string{{"repository": repository}})
		designRows, err := tx.Query(ctx, `SELECT d.id,d.title,d.category,v.version,v.content,v.governs
			FROM system_designs d JOIN system_design_versions v
			  ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
			WHERE d.workspace_id=$1 AND d.archived_at IS NULL AND v.governs @> $2::jsonb ORDER BY d.id
			FOR SHARE OF d,v`, workspace(ctx), scope)
		if err != nil {
			return err
		}
		designs := make([]core.GovernanceDesignContext, 0)
		for designRows.Next() {
			var item core.GovernanceDesignContext
			var governs []byte
			if err = designRows.Scan(&item.ID, &item.Title, &item.Category, &item.Version, &item.Content, &governs); err != nil {
				designRows.Close()
				return err
			}
			if err = json.Unmarshal(governs, &item.Governs); err != nil {
				designRows.Close()
				return err
			}
			designs = append(designs, item)
		}
		if err = designRows.Err(); err != nil {
			designRows.Close()
			return err
		}
		designRows.Close()
		planned, plannedEvents, err := store.PlanSubmissionGovernance(core.ResolveGovernedDesigns(designs, repository, changedPaths), active, attribution)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for _, event := range plannedEvents {
			event.TaskID = taskID
			event.At = now
			if err = insertEvent(ctx, q, event); err != nil {
				return err
			}
		}
		result = planned
		return nil
	})
	if err != nil {
		return core.SubmissionGovernanceResult{}, fmt.Errorf("attach submission governance: %w", err)
	}
	return result, nil
}
