package store

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// EditTaskCommand edits a task before work starts in one memory critical
// section: replay, the pre-claim check, link validation, the branch check of
// a repository move, then every write. Nothing is written until every check
// passes, so a refusal changes nothing.
func (m *memory) EditTaskCommand(ctx context.Context, raw EditTaskRequest) (EditTaskResult, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return EditTaskResult{}, err
	}
	request, err := PrepareEditTaskRequest(raw)
	if err != nil {
		return EditTaskResult{}, err
	}
	var result EditTaskResult
	changed := false
	err = m.WithTaskSideEffectLock(ctx, request.TaskID, func(ctx context.Context) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		workspace := workspaceOrDefault(ctx, "")
		identity := core.JSONPayload(EditTaskIdentity(request, actor))
		if prior, ok := m.setupChanges[request.RequestID]; ok {
			if prior.Workspace != workspace || prior.Edit == nil || !reflect.DeepEqual(prior.Identity, identity) {
				return fmt.Errorf("%w: request_id %s was already used for different inputs", ErrSetupChangeConflict, request.RequestID)
			}
			result = *prior.Edit
			return nil
		}
		task, ok := m.tasks[request.TaskID]
		if !ok || task.Workspace != workspace {
			return fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
		}
		var orders []core.WorkOrder
		for _, order := range m.workOrders {
			if order.TaskID == task.ID {
				orders = append(orders, order)
			}
		}
		prOpened := false
		for _, event := range m.events[task.ID] {
			if event.Kind == "pull_request.opened" {
				prOpened = true
				break
			}
		}
		activeRequirements, activeDesigns := ActiveTaskContextReferences(m.events[task.ID])
		plan, err := PlanTaskEdit(task, request, TaskEditFacts{Orders: orders, PullRequestOpened: prOpened, ActiveRequirements: activeRequirements, ActiveDesigns: activeDesigns})
		if err != nil {
			return err
		}
		if !plan.Changed() {
			// An edit that changes no value still keeps its replay record, so a
			// later retry under its request ID returns this answer and cannot
			// undo a newer edit. It writes no event and notes no mutation.
			result = EditTaskPlanResult(request, task, plan)
			m.setupChanges[request.RequestID] = memorySetupChange{Workspace: workspace, Identity: identity, Edit: &result}
			return nil
		}
		versions, err := m.validateTaskContextLocked(workspace, plan.Context.Add)
		if err != nil {
			return err
		}
		if plan.RepoChanged {
			if holder := openTaskHoldingBranch(m.tasks, workspace, plan.Task.Repo, task.Branch, task.ID); holder != "" {
				return TaskBranchInUseError(task.Branch, holder)
			}
		}
		now := time.Now().UTC()
		contextEvents := TaskEditContextEvents(task.ID, m.events[task.ID], plan.Context, versions, now, actor)
		m.tasks[task.ID] = plan.Task
		for _, event := range contextEvents {
			m.appendEventLocked(ctx, event)
		}
		m.appendEventLocked(ctx, TaskEditedAuditEvent(task.ID, request, plan, now, actor))
		result = EditTaskPlanResult(request, plan.Task, plan)
		m.setupChanges[request.RequestID] = memorySetupChange{Workspace: workspace, Identity: identity, Edit: &result}
		changed = true
		return nil
	})
	if err != nil {
		return EditTaskResult{}, err
	}
	if changed {
		NoteMutationCommitted(ctx)
	}
	return result, nil
}
