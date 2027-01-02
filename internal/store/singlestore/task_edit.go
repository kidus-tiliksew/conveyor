package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// EditTaskCommand edits a task before work starts in one transaction under
// the task-operation lock that claims also take. The field writes, the
// context link events, the audit event, and the replay record commit
// together, or nothing does.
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
		return s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
			changed = false
			ws := documentWorkspace(ctx)
			if err := lockKey(ctx, tx, "task-setup-request:"+request.RequestID); err != nil {
				return err
			}
			identity := core.JSONPayload(store.EditTaskIdentity(request, actor))
			var priorWorkspace string
			var priorRequest, priorResult []byte
			err := tx.QueryRowContext(ctx, `SELECT workspace_id,request_json,result_json FROM task_setup_changes WHERE request_id=?`, request.RequestID).Scan(&priorWorkspace, &priorRequest, &priorResult)
			if err == nil {
				if priorWorkspace != ws || !equalJSON(identity, priorRequest) {
					return fmt.Errorf("%w: request_id %s was already used for different inputs", store.ErrSetupChangeConflict, request.RequestID)
				}
				return json.Unmarshal(priorResult, &result)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			task, err := lockedTaskRow(ctx, tx, request.TaskID)
			if err != nil {
				return err
			}
			orders, err := s.listOrders(ctx, tx, []string{task.ID})
			if err != nil {
				return err
			}
			events, err := documentTaskEvents(ctx, tx, task.ID)
			if err != nil {
				return err
			}
			prOpened := false
			for _, event := range events {
				if event.Kind == "pull_request.opened" {
					prOpened = true
					break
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
				return insertTaskEditReplay(ctx, tx, ws, request, task.ID, identity, result, actor)
			}
			versions, err := validateTaskContextTx(ctx, tx, ws, plan.Context.Add)
			if err != nil {
				return err
			}
			values := map[string]any{"title": plan.Task.Title, "body": plan.Task.Body, "base_branch": plan.Task.BaseBranch}
			if plan.RepoChanged {
				// Lock the old and new open-branch claim rows in one order so
				// two moves cannot deadlock; the task write then releases the
				// old claim and takes the new one.
				keys := []string{taskBranchClaimKey(ws, task.Repo, task.Branch), taskBranchClaimKey(ws, plan.Task.Repo, task.Branch)}
				sort.Strings(keys)
				for _, key := range keys {
					if err := lockKey(ctx, tx, key); err != nil {
						return err
					}
				}
				values["repo_name"] = plan.Task.Repo
			}
			if err := taskWrite(ctx, tx, task.ID, values); err != nil {
				return err
			}
			now := time.Now().UTC()
			for _, event := range store.TaskEditContextEvents(task.ID, events, plan.Context, versions, now, actor) {
				if err := taskEvent(ctx, tx, event); err != nil {
					return err
				}
			}
			if err := taskEvent(ctx, tx, store.TaskEditedAuditEvent(task.ID, request, plan, now, actor)); err != nil {
				return err
			}
			updated, err := getTaskRow(ctx, tx, task.ID)
			if err != nil {
				return err
			}
			result = store.EditTaskPlanResult(request, updated, plan)
			if err := insertTaskEditReplay(ctx, tx, ws, request, task.ID, identity, result, actor); err != nil {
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
func insertTaskEditReplay(ctx context.Context, tx *sql.Tx, ws string, request store.EditTaskRequest, taskID string, identity []byte, result store.EditTaskResult, actor store.Actor) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO task_setup_changes(workspace_id,request_id,task_id,request_json,result_json,actor_id,created_at) VALUES(?,?,?,?,?,?,?)`,
		ws, request.RequestID, taskID, identity, core.JSONPayload(result), actor.ID, time.Now().UTC())
	return err
}
