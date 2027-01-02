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

// EditTaskCommand edits a task before work starts in one transaction. It
// holds the task-operation and claim locks, so no claim can commit between
// the pre-claim check and the write, then applies the field writes, the
// context link events, the audit event, and the replay record together.
func (s *Store) EditTaskCommand(ctx context.Context, raw store.EditTaskRequest) (store.EditTaskResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "EditTaskCommand")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.EditTaskResult{}, err
	}
	request, err := store.PrepareEditTaskRequest(raw)
	if err != nil {
		return store.EditTaskResult{}, err
	}
	var result store.EditTaskResult
	// changed is set only by the attempt that writes; a retried attempt
	// starts over.
	changed := false
	err = s.WithTaskSideEffectLock(ctx, request.TaskID, func(ctx context.Context) error {
		return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			changed = false
			workspaceID := workspace(ctx)
			if err := lockWorkOrderTaskTx(ctx, tx, workspaceID, request.TaskID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:task-setup-request:"+request.RequestID); err != nil {
				return err
			}
			identityJSON, _ := json.Marshal(store.EditTaskIdentity(request, actor))
			var priorWorkspace string
			var priorRequest, priorResult []byte
			err := tx.QueryRow(ctx, `SELECT workspace_id,request_json,result_json FROM task_setup_changes WHERE request_id=$1`, request.RequestID).Scan(&priorWorkspace, &priorRequest, &priorResult)
			if err == nil {
				if priorWorkspace != workspaceID || !equalJSON(priorRequest, identityJSON) {
					return fmt.Errorf("%w: request_id %s was already used for different inputs", store.ErrSetupChangeConflict, request.RequestID)
				}
				return json.Unmarshal(priorResult, &result)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			var locked string
			if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, request.TaskID).Scan(&locked); err != nil {
				return notFound(err, "task %s", request.TaskID)
			}
			row, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspaceID})
			if err != nil {
				return notFound(err, "task %s", request.TaskID)
			}
			task := taskFromDB(row)
			orders, err := planActOrdersTx(ctx, tx, workspaceID, task.ID)
			if err != nil {
				return err
			}
			rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: pgtype.Text{String: task.ID, Valid: true}, WorkspaceID: workspaceID})
			if err != nil {
				return err
			}
			events := make([]core.Event, len(rows))
			prOpened := false
			for i := range rows {
				events[i] = eventFromDB(rows[i])
				if events[i].Kind == "pull_request.opened" {
					prOpened = true
				}
			}
			activeRequirements, activeDesigns := store.ActiveTaskContextReferences(events)
			plan, err := store.PlanTaskEdit(task, request, store.TaskEditFacts{Orders: orders, PullRequestOpened: prOpened, ActiveRequirements: activeRequirements, ActiveDesigns: activeDesigns})
			if err != nil {
				return err
			}
			if !plan.Changed() {
				// An edit that changes no value still keeps its replay record, so
				// a later retry under its request ID returns this answer and
				// cannot undo a newer edit. It writes no event and notes no
				// mutation.
				result = store.EditTaskPlanResult(request, task, plan)
				return insertTaskEditReplay(ctx, tx, workspaceID, request, task.ID, identityJSON, result, actor)
			}
			versions, err := validateTaskContextTx(ctx, tx, workspaceID, plan.Context.Add)
			if err != nil {
				return err
			}
			write := func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE tasks SET title=$3, body=$4, repo_name=$5, base_branch=$6 WHERE workspace_id=$1 AND id=$2`,
					workspaceID, task.ID, plan.Task.Title, plan.Task.Body, plan.Task.Repo, plan.Task.BaseBranch)
				return err
			}
			if plan.RepoChanged {
				// The open-branch index refuses a branch another open task of
				// the target repository already holds; the savepoint keeps the
				// transaction readable so the refusal names that task.
				err = writeOccupyingBranch(ctx, tx, plan.Task.Repo, task.Branch, task.ID, write)
			} else {
				err = write(tx)
			}
			if err != nil {
				return err
			}
			now := time.Now().UTC()
			for _, event := range store.TaskEditContextEvents(task.ID, events, plan.Context, versions, now, actor) {
				if err := insertEvent(ctx, q, event); err != nil {
					return err
				}
			}
			if err := insertEvent(ctx, q, store.TaskEditedAuditEvent(task.ID, request, plan, now, actor)); err != nil {
				return err
			}
			updated, err := q.GetTask(ctx, db.GetTaskParams{ID: task.ID, WorkspaceID: workspaceID})
			if err != nil {
				return err
			}
			result = store.EditTaskPlanResult(request, taskFromDB(updated), plan)
			if err := insertTaskEditReplay(ctx, tx, workspaceID, request, task.ID, identityJSON, result, actor); err != nil {
				return err
			}
			changed = true
			return nil
		})
	})
	if err != nil {
		return store.EditTaskResult{}, err
	}
	if changed {
		store.NoteMutationCommitted(ctx)
	}
	return result, nil
}

// insertTaskEditReplay records the identity and the answer of one edit, so a
// retry under its request ID returns that answer.
func insertTaskEditReplay(ctx context.Context, tx pgx.Tx, workspaceID string, request store.EditTaskRequest, taskID string, identityJSON []byte, result store.EditTaskResult, actor store.Actor) error {
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_setup_changes (workspace_id,request_id,task_id,request_json,result_json,actor_id,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		workspaceID, request.RequestID, taskID, identityJSON, resultJSON, actor.ID, time.Now().UTC())
	return err
}
