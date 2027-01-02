package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Store) CreateTask(ctx context.Context, task core.Task) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateTask")
	return s.CreateTaskWithDependencies(ctx, task, nil)
}

func (s *Store) CreateTaskWithDependencies(ctx context.Context, task core.Task, dependencyIDs []string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateTaskWithDependencies")
	return s.CreateTaskWithDependenciesAndContext(ctx, task, dependencyIDs, store.TaskContextInput{})
}

func (s *Store) CreateTaskWithDependenciesAndContext(ctx context.Context, task core.Task, dependencyIDs []string, attached store.TaskContextInput) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateTaskWithDependenciesAndContext")
	if task.Workspace != workspace(ctx) {
		return fmt.Errorf("task workspace %q does not match store workspace %q", task.Workspace, workspace(ctx))
	}
	var err error
	attached, err = store.NormalizeTaskContextInput(attached)
	if err != nil {
		return err
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	if task.NextStage == "" && (task.State == core.TaskQueued || task.State == core.TaskClaiming) {
		task.NextStage = core.InitialStage(task.Level)
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		return s.createTaskTx(ctx, tx, q, task, dependencyIDs, attached, nil)
	})
}

func (s *Store) createTaskTx(ctx context.Context, tx pgx.Tx, q *db.Queries, task core.Task, dependencyIDs []string, attached store.TaskContextInput, pinned map[string]int) error {
	if err := store.PrepareTaskPlanState(&task); err != nil {
		return err
	}
	var approver store.Actor
	if task.IntakePlan != nil && task.IntakePlan.Approved {
		var err error
		if approver, err = store.IntakePlanApprover(store.ActorFromContext(ctx)); err != nil {
			return err
		}
	}
	// The named crate is locked before the dependency-edges lock and any
	// existing-task lock, so a concurrent close waits or is seen and a closed
	// crate never gains a task (component-crates invariants 6 and 7). The
	// same lock holds the single repository check of a crate with a branch.
	consolidated, err := lockIntakeCrateTx(ctx, tx, task)
	if err != nil {
		return err
	}
	if len(dependencyIDs) > 0 {
		if err := lockDependencyEdgesTx(ctx, tx, task.Workspace); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, dependencyID := range dependencyIDs {
		dependencyID = strings.TrimSpace(dependencyID)
		if dependencyID == "" || seen[dependencyID] {
			return store.NewTaskDependencyError(dependencyID, "empty or duplicate")
		}
		seen[dependencyID] = true
		var dependencyWorkspace, dependencyState string
		if err := tx.QueryRow(ctx, `SELECT workspace_id, state FROM tasks WHERE id=$1`, dependencyID).
			Scan(&dependencyWorkspace, &dependencyState); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrNotFound) {
				return store.NewTaskDependencyError(dependencyID, "not found")
			}
			return err
		}
		if dependencyWorkspace != task.Workspace {
			return store.NewTaskDependencyError(dependencyID, "belongs to another workspace")
		}
		if core.TaskTerminal(core.TaskState(dependencyState)) {
			return store.NewTaskDependencyError(dependencyID, "is not open")
		}
	}
	versions, err := validateTaskContextTx(ctx, tx, task.Workspace, attached)
	if err != nil {
		return err
	}
	designVersions := versions.Designs
	if pinned != nil {
		designVersions = pinned
	}
	if occupant, err := occupyingOpenTaskID(ctx, tx, task.Repo, task.Branch, task.ID); err != nil {
		return err
	} else if occupant != "" {
		return store.TaskBranchInUseError(task.Branch, occupant)
	}
	if err := writeOccupyingBranch(ctx, tx, task.Repo, task.Branch, task.ID, func(sp pgx.Tx) error {
		_, err := q.WithTx(sp).InsertTask(ctx, taskInsertParams(task))
		return err
	}); err != nil {
		return err
	}
	if err := writeTaskPlanState(ctx, tx, task); err != nil {
		return err
	}
	// The crate is written beside the insert in the creating transaction, as
	// the plan state is, so the insert names no column newer than the oldest
	// schema a fixture creates a task in (component-crates invariant 7).
	if crateID := task.TaskCrateID(); crateID != "" {
		if _, err := tx.Exec(ctx, `UPDATE tasks SET crate_id=$3 WHERE workspace_id=$1 AND id=$2`, task.Workspace, task.ID, crateID); err != nil {
			return err
		}
	}
	if task.Supersedes != "" || task.SupersededBy != "" || task.IntakeOperatorDirection != "" {
		if _, err := tx.Exec(ctx, `UPDATE tasks SET supersedes=NULLIF($3,''),superseded_by=NULLIF($4,''),intake_operator_direction=$5 WHERE workspace_id=$1 AND id=$2`, task.Workspace, task.ID, task.Supersedes, task.SupersededBy, task.IntakeOperatorDirection); err != nil {
			return err
		}
	}
	if err := store.ValidateRepositoryInstallTask(task); err != nil {
		return err
	}
	if task.RepositoryInstallAttempt > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO repository_install_tasks(workspace_id,repository_name,attempt,task_id) VALUES($1,$2,$3,$4)`, task.Workspace, task.Repo, task.RepositoryInstallAttempt, task.ID); err != nil {
			return err
		}
	}
	_, err = insertEventWithID(ctx, q, core.Event{
		TaskID:  task.ID,
		Kind:    "task.created",
		Payload: store.TaskCreatedPayload(ctx, task),
		At:      task.CreatedAt,
	})
	if err != nil {
		return err
	}
	if consolidated != nil {
		if err = linkCrateConsolidationTx(ctx, tx, q, *consolidated, task.ID); err != nil {
			return err
		}
	}
	if err = recordIntakePlanStateTx(ctx, tx, q, task, approver); err != nil {
		return err
	}
	for dependencyID := range seen {
		if _, err := tx.Exec(ctx, `INSERT INTO task_dependencies (workspace_id, task_id, depends_on_task_id)
				VALUES ($1,$2,$3)`, task.Workspace, task.ID, dependencyID); err != nil {
			return fmt.Errorf("depends_on %s: %w", dependencyID, err)
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: task.ID, Kind: "task.dependency_added", At: task.CreatedAt,
			Payload: core.JSONPayload(map[string]string{"task_id": task.ID, "depends_on_task_id": dependencyID})}); err != nil {
			return err
		}
	}
	for _, id := range attached.RequirementIDs {
		if err := insertEvent(ctx, q, core.Event{TaskID: task.ID, Kind: store.TaskContextRequirementAdded, At: task.CreatedAt,
			Payload: core.JSONPayload(store.RequirementAttachmentPayload(id, versions.Requirements[id]))}); err != nil {
			return err
		}
	}
	for _, id := range attached.DesignIDs {
		if err := insertEvent(ctx, q, core.Event{TaskID: task.ID, Kind: store.TaskContextDesignAdded, At: task.CreatedAt,
			Payload: core.JSONPayload(map[string]any{"id": id, "version": designVersions[id]})}); err != nil {
			return err
		}
	}
	if task.State == core.TaskQueued {
		_, err := s.enqueueTaskTx(ctx, tx, task.ID, task.Workspace)
		return err
	}
	return nil
}

// recordIntakePlanStateTx appends the intake plan-state move and, for a task
// filed with a plan, plan version 1 and any filer approval, inside the
// creating transaction (component-task-lifecycle invariant 20;
// component-plan-state invariants 2 and 3).
func recordIntakePlanStateTx(ctx context.Context, tx pgx.Tx, q *db.Queries, task core.Task, approver store.Actor) error {
	if err := insertEvent(ctx, q, store.IntakePlanStateEvent(task)); err != nil {
		return err
	}
	if task.IntakePlan == nil {
		return nil
	}
	spec := store.IntakePlanSpecVersion(task)
	if _, err := tx.Exec(ctx, `INSERT INTO task_specs (task_id,version,content,acceptance_count,acceptance,decomposition,approved,created_at,approved_at,agent,model,review_seats,origin,base_commit)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'','',$10,$11,$12)`,
		spec.TaskID, spec.Version, spec.Content, spec.AcceptanceCount, spec.Acceptance, spec.Decomposition,
		spec.Approved, timestamp(spec.CreatedAt), nullableTimestamp(spec.ApprovedAt), spec.ReviewSeats, string(spec.Origin), spec.BaseCommit); err != nil {
		return err
	}
	if err := insertEvent(ctx, q, store.IntakePlanVersionCreatedEvent(spec)); err != nil {
		return err
	}
	if !spec.Approved {
		// A plan filed for approval gets its risk order in the creating
		// transaction; a plan the filer approves gets none
		// (req-risk-based-review AC-4.7; component-plan-state invariant 9).
		if request, ok := store.PlanRiskOrderRequest(task, nil, spec.Version, task.CreatedAt); ok {
			_, _, err := createRiskOrderTx(ctx, tx, q, task, request)
			return err
		}
		return nil
	}
	intervention := store.IntakePlanApproval(task, approver)
	if _, err := q.InsertIntervention(ctx, interventionInsertParams(intervention)); err != nil {
		return err
	}
	if err := insertEvent(ctx, q, store.InterventionEvent(intervention)); err != nil {
		return err
	}
	return insertEvent(ctx, q, store.IntakePlanApprovedEvent(spec))
}

func (s *Store) GetTask(ctx context.Context, id string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTask")
	task, err := s.queries.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
	if err != nil {
		return core.Task{}, notFound(err, "task %s", id)
	}
	result := taskFromDB(task)
	if err = s.hydrateTaskRelations(ctx, &result); err != nil {
		return core.Task{}, err
	}
	if err = s.hydrateGitHubLifecycle(ctx, &result); err != nil {
		return core.Task{}, err
	}
	return result, nil
}

// ListTasksForRecovery reads the fields the recovery refusal and the
// plan-revision gate read in one query, decoding them as GetTask does.
func (s *Store) ListTasksForRecovery(ctx context.Context, taskIDs []string) (map[string]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasksForRecovery")
	out := make(map[string]core.Task, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT id,state,next_stage,recovery_stage,setup_contract,approval_stale,reviewed_head_sha,refresh_head_sha,polish_fast_close_active,polish_fallback_delta,polish_head_sha FROM tasks WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row db.Task
		if err = rows.Scan(&row.ID, &row.State, &row.NextStage, &row.RecoveryStage, &row.SetupContract, &row.ApprovalStale, &row.ReviewedHeadSha, &row.RefreshHeadSha, &row.PolishFastCloseActive, &row.PolishFallbackDelta, &row.PolishHeadSha); err != nil {
			return nil, err
		}
		out[row.ID] = taskFromDB(row)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range taskIDs {
		if _, ok := out[id]; !ok {
			return nil, notFound(pgx.ErrNoRows, "task %s", id)
		}
	}
	return out, nil
}

func (s *Store) GetTaskByIntakeKey(ctx context.Context, key string) (core.Task, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTaskByIntakeKey")
	task, err := s.queries.GetTaskByIntakeKey(ctx, db.GetTaskByIntakeKeyParams{WorkspaceID: workspace(ctx), IntakeKey: nullableText(key)})
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Task{}, false, nil
	}
	if err != nil {
		return core.Task{}, false, err
	}
	result := taskFromDB(task)
	if err = s.hydrateTaskRelations(ctx, &result); err != nil {
		return core.Task{}, false, err
	}
	if err = s.hydrateGitHubLifecycle(ctx, &result); err != nil {
		return core.Task{}, false, err
	}
	return result, true, nil
}

func (s *Store) ListTasks(ctx context.Context) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasks")
	rows, err := s.queries.ListTasks(ctx, workspace(ctx))
	if err != nil {
		return nil, err
	}
	result := make([]core.Task, len(rows))
	dependencyTaskIDs := make([]string, 0, len(rows))
	parentTaskIDs := make([]string, 0, len(rows))
	for i := range rows {
		result[i] = taskFromDB(rows[i].Task)
		if rows[i].HasDependencies {
			dependencyTaskIDs = append(dependencyTaskIDs, result[i].ID)
		}
		if rows[i].HasChildren {
			parentTaskIDs = append(parentTaskIDs, result[i].ID)
		}
	}
	if err = s.hydrateTaskRelationsBatch(ctx, result, dependencyTaskIDs, parentTaskIDs); err != nil {
		return nil, err
	}
	if err = s.hydrateGitHubLifecyclesBatch(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

// ListBlueprintPage reads the count of the workspace's tasks with a child, one
// page of them, and the relations of the page's tasks only.
func (s *Store) ListBlueprintPage(ctx context.Context, page store.PageQuery) ([]core.Task, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListBlueprintPage")
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	total, err := s.queries.CountBlueprints(ctx, workspace(ctx))
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.queries.ListBlueprintPage(ctx, db.ListBlueprintPageParams{
		WorkspaceID: workspace(ctx), PageLimit: int32(page.Limit), PageOffset: int32(page.Offset),
	})
	if err != nil {
		return nil, 0, err
	}
	tasks, ids := make([]core.Task, len(rows)), make([]string, len(rows))
	for i, row := range rows {
		tasks[i] = taskFromDB(row.Task)
		ids[i] = tasks[i].ID
	}
	if err = s.hydrateTaskRelationsBatch(ctx, tasks, ids, ids); err != nil {
		return nil, 0, err
	}
	if err = s.hydrateGitHubLifecyclesBatch(ctx, tasks); err != nil {
		return nil, 0, err
	}
	return tasks, int(total), nil
}

// ListTasksFiltered narrows the workspace with the shared Tasks/Board predicate
// (AC-2.4) over the list column set, so a list read transfers no task body.
// Frozen policy remains available to next-action projection; ListTasks is the
// whole-row read (req-operator-next-action AC-2.7).
func (s *Store) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasksFiltered")
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	// A zero page limit is the query's own "no LIMIT" spelling, so the paged
	// Tasks read and this unpaged one stay one SQL predicate.
	rows, err := s.queries.ListTaskOperationsTasksForList(ctx, taskOperationsListParams(ctx, filter, 0, 0))
	if err != nil {
		return nil, err
	}
	return s.hydrateTaskRows(ctx, rows)
}

// ListTasksFilteredWithoutBody is the explicit body-free spelling of
// ListTasksFiltered for callers that state the guarantee, such as the attention
// count (req-operator-next-action AC-2.7).
func (s *Store) ListTasksFilteredWithoutBody(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasksFilteredWithoutBody")
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListTaskOperationsTasksForList(ctx, taskOperationsListParams(ctx, filter, 0, 0))
	if err != nil {
		return nil, err
	}
	return s.hydrateTaskRows(ctx, rows)
}

// taskFilterParams binds the shared predicate. Every member is a store-side
// argument: nothing about the filter is decided after the rows come back.
func taskFilterParams(ctx context.Context, filter store.TaskFilter) db.CountTaskOperationsTasksParams {
	// Empty arrays rather than nil: every list member binds as text[], and the
	// query's cardinality guard is what turns an empty list into "inactive".
	states := make([]string, len(filter.States))
	for i, state := range filter.States {
		states[i] = string(state)
	}
	planStates := make([]string, len(filter.PlanStates))
	for i, state := range filter.PlanStates {
		planStates[i] = string(state)
	}
	return db.CountTaskOperationsTasksParams{
		WorkspaceID: workspace(ctx), TaskStates: states, PlanStates: planStates,
		Repositories: emptyIfNil(filter.Repositories),
		Search:       filter.Query, CreatedFrom: nullableTimestamp(filter.CreatedFrom),
		CreatedTo: nullableTimestamp(filter.CreatedTo), ServesRequirements: emptyIfNil(filter.ServesRequirementIDs),
		GoverningDesigns: emptyIfNil(filter.GoverningDesignIDs), Assignee: filter.Assignee,
		UpdatedFrom: nullableTimestamp(filter.UpdatedFrom), UpdatedTo: nullableTimestamp(filter.UpdatedTo),
		OpenOnly: filter.Open, ExcludeAnchors: filter.ExcludeBlueprintAnchors, Crate: filter.Crate, NoCrate: filter.NoCrate, StaleOnly: filter.Stale,
	}
}

func taskOperationsListParams(ctx context.Context, filter store.TaskFilter, limit, offset int) db.ListTaskOperationsTasksParams {
	bound := taskFilterParams(ctx, filter)
	return db.ListTaskOperationsTasksParams{
		WorkspaceID: bound.WorkspaceID, TaskStates: bound.TaskStates, Repositories: bound.Repositories,
		Search: bound.Search, CreatedFrom: bound.CreatedFrom, CreatedTo: bound.CreatedTo,
		ServesRequirements: bound.ServesRequirements, GoverningDesigns: bound.GoverningDesigns,
		Assignee:    bound.Assignee,
		UpdatedFrom: bound.UpdatedFrom, UpdatedTo: bound.UpdatedTo,
		PageLimit: int32(limit), PageOffset: int32(offset), OpenOnly: bound.OpenOnly,
		ExcludeAnchors: bound.ExcludeAnchors, PlanStates: bound.PlanStates, Crate: bound.Crate, NoCrate: bound.NoCrate, StaleOnly: bound.StaleOnly,
	}
}

// hydrateTaskRows fills the relations and GitHub lifecycle every task list
// projection carries, so the paged and unpaged reads return identical rows.
func (s *Store) hydrateTaskRows(ctx context.Context, rows []db.ListTaskOperationsTasksRow) ([]core.Task, error) {
	result := make([]core.Task, len(rows))
	dependencyTaskIDs := make([]string, 0, len(rows))
	parentTaskIDs := make([]string, 0, len(rows))
	for i := range rows {
		result[i] = taskFromDB(rows[i].Task)
		if rows[i].HasDependencies {
			dependencyTaskIDs = append(dependencyTaskIDs, result[i].ID)
		}
		if rows[i].HasChildren {
			parentTaskIDs = append(parentTaskIDs, result[i].ID)
		}
	}
	if err := s.hydrateTaskRelationsBatch(ctx, result, dependencyTaskIDs, parentTaskIDs); err != nil {
		return nil, err
	}
	if err := s.hydrateGitHubLifecyclesBatch(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) ListTaskOperations(ctx context.Context, query store.TaskOperationsQuery) (store.TaskOperationsPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskOperations")
	if err := query.Validate(); err != nil {
		return store.TaskOperationsPage{}, err
	}
	filter := taskFilterParams(ctx, query.TaskFilter)
	total, err := s.queries.CountTaskOperationsTasks(ctx, filter)
	if err != nil {
		return store.TaskOperationsPage{}, err
	}
	rows, err := s.queries.ListTaskOperationsTasksForList(ctx, taskOperationsListParams(ctx, query.TaskFilter, query.Limit, query.Offset))
	if err != nil {
		return store.TaskOperationsPage{}, err
	}
	page := store.TaskOperationsPage{
		Tasks: make([]core.Task, len(rows)), Events: map[string][]core.Event{},
		Plans: map[string]core.SpecVersion{}, Total: int(total),
	}
	dependencyTaskIDs := make([]string, 0, len(rows))
	parentTaskIDs := make([]string, 0, len(rows))
	taskIDs := make([]string, 0, len(rows))
	for i := range rows {
		page.Tasks[i] = taskFromDB(rows[i].Task)
		taskIDs = append(taskIDs, page.Tasks[i].ID)
		if rows[i].HasDependencies {
			dependencyTaskIDs = append(dependencyTaskIDs, page.Tasks[i].ID)
		}
		if rows[i].HasChildren {
			parentTaskIDs = append(parentTaskIDs, page.Tasks[i].ID)
		}
	}
	if err = s.hydrateTaskRelationsBatch(ctx, page.Tasks, dependencyTaskIDs, parentTaskIDs); err != nil {
		return store.TaskOperationsPage{}, err
	}
	if len(taskIDs) == 0 {
		return page, nil
	}
	if err = s.hydrateGitHubLifecyclesBatch(ctx, page.Tasks); err != nil {
		return store.TaskOperationsPage{}, err
	}
	if err = s.taskOperationsDetails(ctx, &page, filter.WorkspaceID, taskIDs, query.IncludePlanText); err != nil {
		return store.TaskOperationsPage{}, err
	}
	return page, nil
}

// taskOperationsDetails reads the operations events, latest plans, and legacy
// plan-gate marks of the given tasks into page for ListTaskOperations.
func (s *Store) taskOperationsDetails(ctx context.Context, page *store.TaskOperationsPage, workspaceID string, taskIDs []string, includePlanText bool) error {
	events, err := s.queries.ListTaskOperationsEvents(ctx, db.ListTaskOperationsEventsParams{WorkspaceID: workspaceID, TaskIds: taskIDs})
	if err != nil {
		return err
	}
	for _, event := range events {
		converted := eventFromDB(event)
		page.Events[converted.TaskID] = append(page.Events[converted.TaskID], converted)
	}
	if includePlanText {
		plans, err := s.queries.ListTaskOperationsLatestPlans(ctx, db.ListTaskOperationsLatestPlansParams{WorkspaceID: workspaceID, TaskIds: taskIDs})
		if err != nil {
			return err
		}
		for _, plan := range plans {
			page.Plans[plan.TaskID] = specFromDB(plan)
		}
	} else if err := s.taskOperationsPlanMetadata(ctx, page, workspaceID, taskIDs); err != nil {
		return err
	}
	legacyRows, err := s.boundary.Query(ctx, `SELECT task_id,spec_version FROM legacy_spec_gate_versions
		WHERE workspace_id=$1 AND task_id=ANY($2::text[])`, workspaceID, taskIDs)
	if err != nil {
		return err
	}
	defer legacyRows.Close()
	for legacyRows.Next() {
		var taskID string
		var version int
		if err = legacyRows.Scan(&taskID, &version); err != nil {
			return err
		}
		plan, ok := page.Plans[taskID]
		if ok && plan.Version == version {
			plan.LegacyGate = true
			page.Plans[taskID] = plan
		}
	}
	return legacyRows.Err()
}

// taskOperationsPlanMetadata reads the page's latest plan versions without
// their text: the Tasks projection renders plan status from version and
// approval alone (component-persistence, Metrics and database read accounting).
func (s *Store) taskOperationsPlanMetadata(ctx context.Context, page *store.TaskOperationsPage, workspaceID string, taskIDs []string) error {
	rows, err := s.boundary.Query(ctx, `SELECT DISTINCT ON (s.task_id) s.task_id,s.version,s.approved,s.created_at,s.approved_at
		FROM task_specs s
		JOIN tasks t ON t.id = s.task_id
		WHERE t.workspace_id=$1 AND s.task_id=ANY($2::text[])
		ORDER BY s.task_id, s.version DESC`, workspaceID, taskIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var plan core.SpecVersion
		var approvedAt *time.Time
		if err = rows.Scan(&plan.TaskID, &plan.Version, &plan.Approved, &plan.CreatedAt, &approvedAt); err != nil {
			return err
		}
		if approvedAt != nil {
			plan.ApprovedAt = *approvedAt
		}
		page.Plans[plan.TaskID] = plan
	}
	return rows.Err()
}

func (s *Store) ListTaskPage(ctx context.Context, query store.TaskOperationsQuery) (store.TaskPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskPage")
	if err := query.Validate(); err != nil {
		return store.TaskPage{}, err
	}
	filter := taskFilterParams(ctx, query.TaskFilter)
	total, err := s.queries.CountTaskOperationsTasks(ctx, filter)
	if err != nil {
		return store.TaskPage{}, err
	}
	rows, err := s.queries.ListTaskOperationsTasksForList(ctx, taskOperationsListParams(ctx, query.TaskFilter, query.Limit, query.Offset))
	if err != nil {
		return store.TaskPage{}, err
	}
	tasks, err := s.hydrateTaskRows(ctx, rows)
	if err != nil {
		return store.TaskPage{}, err
	}
	return store.TaskPage{Tasks: tasks, Total: int(total)}, nil
}

func (s *Store) ListCallerAttentionTaskPage(ctx context.Context, query store.CallerAttentionQuery) (store.TaskPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCallerAttentionTaskPage")
	if err := query.Validate(); err != nil {
		return store.TaskPage{}, err
	}
	rows, err := s.boundary.Query(ctx, `
SELECT t.supersedes, t.superseded_by, t.intake_operator_direction, t.id, t.workspace_id,
	t.source, t.title, t.body, t.class, t.escalation_level, t.repo_name, t.base_branch, t.branch,
	t.state, t.parent_task_id, t.created_at, t.updated_at, t.next_stage, t.recovery_stage, t.intake_key,
	t.mode, t.spec_approval, t.merge_approval, t.policy_version, t.setup_name, t.setup_contract, t.hold,
	t.reviewed_head_sha, t.approved_head_sha, t.approval_stale, t.refresh_baseline_sha, t.refresh_head_sha,
	t.refresh_review_scope, t.origin_spec_version, t.origin_sub_id, t.assignee_user_id, t.gate_kind, t.check_status_deadline, t.check_status_deadline_head, t.plan_state, t.crate_id, t.assignee_companion_id,
	t.polish_pending, t.polish_fast_close_active, t.polish_fallback_delta, t.polish_baseline_sha, t.polish_head_sha, t.polish_round, t.polish_cited_paths
FROM tasks t
WHERE t.workspace_id=$1 AND t.assignee_user_id=$2
  AND t.state NOT IN ('merged','closed')
  AND NOT EXISTS (
      SELECT 1 FROM tasks child
      WHERE child.workspace_id=t.workspace_id AND child.parent_task_id=t.id
  )
ORDER BY t.created_at DESC, t.id`, workspace(ctx), query.UserID)
	if err != nil {
		return store.TaskPage{}, err
	}
	defer rows.Close()
	persisted, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Task])
	if err != nil {
		return store.TaskPage{}, err
	}
	tasks := make([]core.Task, len(persisted))
	taskIDs := make([]string, len(persisted))
	for index := range persisted {
		tasks[index] = taskFromDB(persisted[index])
		taskIDs[index] = tasks[index].ID
	}
	if err = s.hydrateTaskRelationsBatch(ctx, tasks, taskIDs, taskIDs); err != nil {
		return store.TaskPage{}, err
	}
	if err = s.hydrateGitHubLifecyclesBatch(ctx, tasks); err != nil {
		return store.TaskPage{}, err
	}
	return store.PageOperatorAttention(ctx, s, tasks, query.Offset, query.Limit)
}

func (s *Store) hydrateTaskRelations(ctx context.Context, task *core.Task) error {
	rows, err := s.boundary.Query(ctx, `SELECT dependency.id, dependency.title, dependency.state,
		dependency.origin_spec_version, dependency.origin_sub_id
		FROM task_dependencies edge
		JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
			AND dependency.id=edge.depends_on_task_id
		WHERE edge.workspace_id=$1 AND edge.task_id=$2
		ORDER BY dependency.id`, workspace(ctx), task.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var relation core.TaskRelation
		if err = rows.Scan(&relation.ID, &relation.Title, &relation.State, &relation.OriginSpecVersion, &relation.OriginSubID); err != nil {
			return err
		}
		task.Dependencies = append(task.Dependencies, relation)
		if relation.State != core.TaskMerged {
			task.BlockingTaskIDs = append(task.BlockingTaskIDs, relation.ID)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	childRows, err := s.boundary.Query(ctx, `SELECT id,title,state,origin_spec_version,origin_sub_id
		FROM tasks WHERE workspace_id=$1 AND parent_task_id=$2
		ORDER BY origin_spec_version,origin_sub_id,id`, workspace(ctx), task.ID)
	if err != nil {
		return err
	}
	defer childRows.Close()
	for childRows.Next() {
		var relation core.TaskRelation
		if err = childRows.Scan(&relation.ID, &relation.Title, &relation.State, &relation.OriginSpecVersion, &relation.OriginSubID); err != nil {
			return err
		}
		task.Children = append(task.Children, relation)
	}
	return childRows.Err()
}

func (s *Store) hydrateTaskRelationsBatch(ctx context.Context, tasks []core.Task, dependencyTaskIDs, parentTaskIDs []string) error {
	byID := make(map[string]*core.Task, len(tasks))
	for index := range tasks {
		byID[tasks[index].ID] = &tasks[index]
	}
	if len(dependencyTaskIDs) > 0 {
		rows, err := s.boundary.Query(ctx, `SELECT edge.task_id,dependency.id,dependency.title,dependency.state,
			dependency.origin_spec_version,dependency.origin_sub_id
			FROM task_dependencies edge
			JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
				AND dependency.id=edge.depends_on_task_id
			WHERE edge.workspace_id=$1 AND edge.task_id=ANY($2::text[])
			ORDER BY edge.task_id,dependency.id`, workspace(ctx), dependencyTaskIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var taskID string
			var relation core.TaskRelation
			if err = rows.Scan(&taskID, &relation.ID, &relation.Title, &relation.State,
				&relation.OriginSpecVersion, &relation.OriginSubID); err != nil {
				rows.Close()
				return err
			}
			task := byID[taskID]
			task.Dependencies = append(task.Dependencies, relation)
			if relation.State != core.TaskMerged {
				task.BlockingTaskIDs = append(task.BlockingTaskIDs, relation.ID)
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	if len(parentTaskIDs) == 0 {
		return nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT parent_task_id,id,title,state,origin_spec_version,origin_sub_id
		FROM tasks
		WHERE workspace_id=$1 AND parent_task_id=ANY($2::text[])
		ORDER BY parent_task_id,origin_spec_version,origin_sub_id,id`, workspace(ctx), parentTaskIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var parentTaskID string
		var relation core.TaskRelation
		if err = rows.Scan(&parentTaskID, &relation.ID, &relation.Title, &relation.State,
			&relation.OriginSpecVersion, &relation.OriginSubID); err != nil {
			return err
		}
		byID[parentTaskID].Children = append(byID[parentTaskID].Children, relation)
	}
	return rows.Err()
}

// taskAssigneeSelect reads each listed task's assignee: a member joined to
// its workspace binding and account, or a Companion connection joined by
// workspace and ID, with its name, capabilities, allowed stages, revocation,
// and its owner's account and binding. The connection join is independent
// of the member join (component-task-lifecycle invariant 26;
// component-companions invariants 2, 3, and 10).
const taskAssigneeSelect = `SELECT t.id, COALESCE(t.assignee_user_id,''), u.id IS NOT NULL, COALESCE(u.email,''), COALESCE(u.display_name,''),
	COALESCE(t.assignee_companion_id,''), c.id IS NOT NULL, COALESCE(c.name,''), c.capabilities, c.allowed_stages, c.revoked_at IS NOT NULL,
	COALESCE(ou.status,''), COALESCE(ob.role,''), ob.user_id IS NOT NULL
FROM tasks t
LEFT JOIN workspace_role_bindings b ON b.workspace_id=t.workspace_id AND b.user_id=t.assignee_user_id
LEFT JOIN users u ON u.id=b.user_id
LEFT JOIN companion_connections c ON c.workspace_id=t.workspace_id AND c.id=t.assignee_companion_id
LEFT JOIN users ou ON ou.id=c.owner_user_id
LEFT JOIN workspace_role_bindings ob ON ob.workspace_id=c.workspace_id AND ob.user_id=c.owner_user_id
WHERE t.workspace_id=$1 AND t.id=ANY($2::text[]) AND (t.assignee_user_id IS NOT NULL OR t.assignee_companion_id IS NOT NULL)`

// readTaskAssignees returns the assignee of each listed task that has one.
// A query, scan, decode, or iteration error returns no partial result.
func readTaskAssignees(ctx context.Context, q rowsQuerier, workspaceID string, taskIDs []string) (map[string]*core.TaskAssignee, error) {
	assignees := map[string]*core.TaskAssignee{}
	if len(taskIDs) == 0 {
		return assignees, nil
	}
	rows, err := q.Query(ctx, taskAssigneeSelect, workspaceID, taskIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var taskID string
		var row store.AssigneeRow
		if err = rows.Scan(&taskID, &row.UserID, &row.MemberFound, &row.Email, &row.DisplayName,
			&row.CompanionID, &row.CompanionFound, &row.Name, &row.Capabilities, &row.AllowedStages, &row.Revoked,
			&row.OwnerStatus, &row.OwnerRole, &row.OwnerBound); err != nil {
			return nil, err
		}
		assignee, decodeErr := row.Assignee()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if assignee != nil {
			assignees[taskID] = assignee
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return assignees, nil
}

func (s *Store) hydrateTaskAssignee(ctx context.Context, task *core.Task) error {
	assignees, err := readTaskAssignees(ctx, s.boundary, workspace(ctx), []string{task.ID})
	if err != nil {
		return err
	}
	task.Assignee = assignees[task.ID]
	return nil
}

func (s *Store) hydrateTaskAssignees(ctx context.Context, tasks []core.Task) error {
	ids := make([]string, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].ID
	}
	assignees, err := readTaskAssignees(ctx, s.boundary, workspace(ctx), ids)
	if err != nil {
		return err
	}
	for i := range tasks {
		tasks[i].Assignee = assignees[tasks[i].ID]
	}
	return nil
}

func (s *Store) SetTaskAssigneeCommand(ctx context.Context, lease taskops.TaskLease, id, assigneeUserID, assigneeCompanionID string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetTaskAssigneeCommand")
	if !lease.ValidForCommand(id, taskops.SetAssigneeCommand) {
		return core.Task{}, fmt.Errorf("task assignment requires a valid taskops lease")
	}
	target, err := store.NormalizeAssigneeTarget(assigneeUserID, assigneeCompanionID)
	if err != nil {
		return core.Task{}, err
	}
	changed := false
	companionName := ""
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// Lock order: the task-operation lock, the task row, then the
		// target connection row. A claim holds the same task-operation lock
		// before it reads the assignee, and a revoke locks the connection
		// row, so a revoke that commits first refuses the assignment
		// (component-persistence invariant 7; component-companions
		// invariant 10).
		if err := lockTaskOperationTx(ctx, tx, workspace(ctx), id); err != nil {
			return err
		}
		var currentUser, currentCompanion pgtype.Text
		if err := tx.QueryRow(ctx, `SELECT assignee_user_id, assignee_companion_id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), id).Scan(&currentUser, &currentCompanion); err != nil {
			return notFound(err, "task %s", id)
		}
		switch {
		case target.IsCompanion():
			record, err := lockedCompanionRecordTx(ctx, tx, workspace(ctx), target.CompanionID)
			found := err == nil
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := store.CompanionAssigneeRefusal(record.CompanionConnection, found, workspace(ctx), target.CompanionID); err != nil {
				return err
			}
			// The event keeps the name the locked row holds now.
			companionName = record.Name
		case target != nil:
			var active bool
			var role core.WorkspaceRole
			err := tx.QueryRow(ctx, `SELECT u.status='active',b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id`+liveWorkspaceJoin+`
				WHERE b.workspace_id=$1 AND b.user_id=$2`, workspace(ctx), target.UserID).Scan(&active, &role)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !active) {
				return fmt.Errorf("assignee %s is not an active member of workspace %s: %w", target.UserID, workspace(ctx), store.ErrAssigneeNotMember)
			}
			if err != nil {
				return err
			}
			if !core.RoleAllows(role, core.CapabilityClaimWork) {
				return fmt.Errorf("assignee %s role %s lacks %s capability in workspace %s: %w", target.UserID, role, core.CapabilityClaimWork, workspace(ctx), store.ErrAssigneeLacksCapability)
			}
		}
		var current *core.TaskAssignee
		switch {
		case currentCompanion.Valid:
			current = &core.TaskAssignee{CompanionID: currentCompanion.String}
		case currentUser.Valid:
			current = &core.TaskAssignee{UserID: currentUser.String}
		}
		if current.SameIdentity(target) {
			return nil
		}
		params := db.UpdateTaskAssigneeParams{ID: id, WorkspaceID: workspace(ctx)}
		if target.IsCompanion() {
			params.AssigneeCompanionID = nullableText(target.CompanionID)
		} else if target != nil {
			params.AssigneeUserID = nullableText(target.UserID)
		}
		if _, err := q.UpdateTaskAssignee(ctx, params); err != nil {
			return err
		}
		kind, payload := store.AssignmentEventPayload(target, companionName)
		if err := insertEvent(ctx, q, core.Event{TaskID: id, Kind: kind, Payload: core.JSONPayload(payload)}); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return core.Task{}, err
	}
	// The committed assignment is kept apart from the response read: a
	// concurrent clear or reassignment can land before the read, and the
	// read itself can fail. The command plane subscribes the committed
	// assignee either way (component-operator-notifications invariant 17;
	// req-operator-notifications AC-5.3).
	committed := core.Task{ID: id, Workspace: workspace(ctx), Assignee: target.Clone()}
	if committed.Assignee.IsCompanion() {
		committed.Assignee.Name = companionName
	}
	if changed {
		taskops.NoteCommittedAssignment(ctx, committed)
	} else {
		taskops.NoteUnchangedAssignment(ctx)
	}
	task, err := s.GetTask(ctx, id)
	if err != nil && changed {
		return core.Task{}, &taskops.CommittedAssignmentError{Task: committed, Err: err}
	}
	return task, err
}

func (s *Store) RequestChangesCommand(ctx context.Context, lease taskops.TaskLease, request taskops.RequestChanges) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RequestChangesCommand")
	if !lease.ValidForCommand(request.TaskID, taskops.RequestChangesCommand) {
		return core.Task{}, fmt.Errorf("request changes requires a valid taskops lease")
	}
	if strings.TrimSpace(request.Feedback) == "" {
		return core.Task{}, fmt.Errorf("feedback is required")
	}
	actor := store.ActorFromContext(ctx)
	if actor.Role != core.ActorUser {
		return core.Task{}, fmt.Errorf("request changes requires a user actor")
	}
	var result core.Task
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		key := "conveyor:task-operation:" + workspace(ctx) + ":" + request.TaskID
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
			return err
		}
		row, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		before := taskFromDB(row)
		var latestPayload []byte
		events := []core.Event{}
		if err = tx.QueryRow(ctx, `SELECT e.payload_json FROM events e JOIN tasks t ON t.id=e.task_id WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.kind='task.state_changed' ORDER BY e.at DESC, e.id DESC LIMIT 1`, workspace(ctx), request.TaskID).Scan(&latestPayload); err != nil {
			return err
		}
		events = append(events, core.Event{Kind: "task.state_changed", Payload: latestPayload})
		if !store.AtMergeGate(before, events) {
			return store.NotAtMergeGateError(before)
		}
		if request.JobID != "" {
			job, jobErr := q.GetJob(ctx, db.GetJobParams{ID: request.JobID, WorkspaceID: workspace(ctx)})
			if jobErr != nil || job.TaskID != request.TaskID || core.Stage(job.Stage) != core.StageReview {
				return fmt.Errorf("review job %s does not belong to task %s", request.JobID, request.TaskID)
			}
		}
		count, err := q.CountEvents(ctx, db.CountEventsParams{TaskID: nullableText(request.TaskID), Kind: "pipeline.bounced", WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		window, err := q.CountEventsSinceHumanIntervention(ctx, db.CountEventsSinceHumanInterventionParams{TaskID: nullableText(request.TaskID), Kind: "pipeline.bounced", WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		plan := store.PlanChangesRequested(store.ChangesRequestedInput{
			TaskID: request.TaskID, JobID: request.JobID, ActorID: actor.ID, ActorRole: actor.Role,
			ReasonCode: store.UserRequestChangesReason, Feedback: request.Feedback, Source: store.UserRequestChangesSource,
			Count: int(count) + 1, Window: int(window) + 1, MaxBounces: request.MaxBounces, ReviewPolicy: store.FrozenReviewPolicySummaryFor(before.SetupContract),
			Requeue: core.TaskInterventionRedirect, EnforceLimit: true,
		})
		result, err = s.applyChangesRequestedTx(ctx, tx, q, before, actor, plan)
		return err
	})
	return result, err
}

// applyChangesRequestedTx writes a person's request for changes: the
// intervention, its events, the transition that the plan chose, and the queue
// job, all in the caller's transaction.
func (s *Store) applyChangesRequestedTx(ctx context.Context, tx pgx.Tx, q *db.Queries, before core.Task, actor core.Actor, plan store.ChangesRequestedPlan) (core.Task, error) {
	state, err := core.TransitionTask(before.State, plan.Command)
	if err != nil {
		return core.Task{}, err
	}
	if _, err = q.InsertIntervention(ctx, interventionInsertParams(plan.Intervention)); err != nil {
		return core.Task{}, err
	}
	for _, event := range plan.Events {
		if err = insertEvent(ctx, q, event); err != nil {
			return core.Task{}, err
		}
	}
	updated, err := q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{ID: before.ID, WorkspaceID: workspace(ctx), ExpectedState: string(before.State), State: string(state), NextStage: string(plan.NextStage), RecoveryStage: string(plan.Recovery), GateKind: string(core.GateKindFor(state, plan.Command))})
	if err != nil {
		return core.Task{}, taskStateGuardError(ctx, q, before.ID, string(plan.Command), err)
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: before.ID, Kind: "task.state_changed", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"from": before.State, "to": state, "command": plan.Command})}); err != nil {
		return core.Task{}, err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: before.ID, Kind: "pipeline.transition_decided", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"from_stage": before.NextStage, "next_stage": plan.NextStage, "recovery_stage": plan.Recovery, "state": state})}); err != nil {
		return core.Task{}, err
	}
	if _, err = s.enqueueTaskTx(ctx, tx, before.ID, updated.WorkspaceID); err != nil {
		return core.Task{}, err
	}
	return taskFromDB(updated), nil
}

func (s *Store) UpdateTaskClassification(ctx context.Context, id, class string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateTaskClassification")
	return s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		if _, err := q.UpdateTaskClassification(ctx, db.UpdateTaskClassificationParams{ID: id, WorkspaceID: workspace(ctx), Class: class}); err != nil {
			return notFound(err, "task %s", id)
		}
		return insertEvent(ctx, q, core.Event{TaskID: id, Kind: "task.classified", Payload: core.JSONPayload(map[string]any{"class": class})})
	})
}

func (s *Store) EnsureTaskEnqueued(ctx context.Context, id string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "EnsureTaskEnqueued")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		task, err := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if core.TaskState(task.State) != core.TaskQueued {
			return fmt.Errorf("task %s is not queued", id)
		}
		// A task held by a mint-blocking order waits for its claim or the order
		// clock; a task redispatch cannot move it, so the operator is pointed at
		// the order. Prefer the newest stored same-stage claim when several
		// historical claims exist (component-durable-queue; DEC-62). The held
		// order is never a risk order, which holds no stage (component-work-orders
		// invariants 2 and 62).
		var holding string
		err = tx.QueryRow(ctx, `SELECT wo.id FROM tasks t JOIN work_orders wo ON wo.workspace_id=t.workspace_id AND wo.task_id=t.id
WHERE t.workspace_id=$1 AND t.id=$2 AND (
  (wo.stage=t.next_stage AND wo.stage<>'review' AND wo.state='claimed')
  OR (`+blockingOrderSQL("t")+` AND wo.stage<>'risk' AND wo.state IN ('queued','claimed','stale','timed_out'))
)
ORDER BY CASE WHEN wo.stage=t.next_stage AND wo.state='claimed' THEN 0 ELSE 1 END, wo.created_at DESC, wo.id DESC LIMIT 1`, task.WorkspaceID, id).Scan(&holding)
		if err == nil {
			return fmt.Errorf("%w: task %s waits on work order %s", store.ErrTaskHeldByWorkOrder, id, holding)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		inserted, err := s.enqueueTaskTx(ctx, tx, id, task.WorkspaceID)
		if err != nil || !inserted {
			return err
		}
		return insertEvent(ctx, q, core.Event{
			TaskID: id, Kind: "dispatch.reconciled",
			Payload: core.JSONPayload(map[string]string{"reason": "missing durable queue job"}),
		})
	})
}

// ReconcileBlueprintClosures repairs missed close edges for blueprint parents.
// Candidate discovery is a pure read; each close revalidates under the
// parent's lifecycle and row locks so concurrent ticks and commands are
// exactly-once.
func (s *Store) ReconcileBlueprintClosures(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReconcileBlueprintClosures")
	rows, err := s.boundary.Query(ctx, `
SELECT parent.id
FROM tasks parent
WHERE parent.workspace_id=$1
  AND parent.state='queued'
  AND EXISTS (
      SELECT 1 FROM tasks child
      WHERE child.workspace_id=parent.workspace_id
        AND child.parent_task_id=parent.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM tasks child
      WHERE child.workspace_id=parent.workspace_id
        AND child.parent_task_id=parent.id
        AND child.state NOT IN ('merged','closed')
  )
ORDER BY parent.created_at,parent.id`, workspace(ctx))
	if err != nil {
		return 0, err
	}
	var parentIDs []string
	for rows.Next() {
		var parentID string
		if err = rows.Scan(&parentID); err != nil {
			rows.Close()
			return 0, err
		}
		parentIDs = append(parentIDs, parentID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	closed := 0
	for _, parentID := range parentIDs {
		didClose := false
		err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			// The parent's task-operation lock comes first, before its row
			// lock (lockParentTaskOperationTx).
			if lockErr := lockTaskOperationTx(ctx, tx, workspace(ctx), parentID); lockErr != nil {
				return lockErr
			}
			var closeErr error
			didClose, closeErr = s.closeBlueprintParentTx(ctx, tx, q, parentID)
			return closeErr
		})
		if err != nil {
			return closed, err
		}
		if didClose {
			closed++
			store.ReportDriftRepair(ctx, store.DriftBlueprintParentOpen.For(parentID))
		}
	}
	return closed, nil
}

func (s *Store) CreateJob(ctx context.Context, job core.Job) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateJob")
	return s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		if _, err := q.GetTask(ctx, db.GetTaskParams{ID: job.TaskID, WorkspaceID: workspace(ctx)}); err != nil {
			return notFound(err, "task %s", job.TaskID)
		}
		if err := insertJob(ctx, q, job); err != nil {
			return err
		}
		return insertEvent(ctx, q, core.Event{
			TaskID: job.TaskID, JobID: job.ID, Kind: "job.created",
			Payload: core.JSONPayload(job),
		})
	})
}

func (s *Store) UpdateJob(ctx context.Context, job core.Job) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateJob")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// A bound claim act updates only the job of the order it was judged
		// for, checked on the locked order row before the job row lock
		// (component-mcp-protocol v48 invariant 8).
		if err := claimBindingRefusalTx(ctx, tx, job.TaskID, job.ID); err != nil {
			return err
		}
		var current core.JobState
		if err := tx.QueryRow(ctx, `SELECT j.state
			FROM jobs j
			JOIN tasks t ON t.id=j.task_id
			WHERE t.workspace_id=$1 AND j.id=$2
			FOR UPDATE OF j`, workspace(ctx), job.ID).Scan(&current); err != nil {
			return notFound(err, "job %s", job.ID)
		}
		if err := store.ValidateJobTransition(current, job.State); err != nil {
			return err
		}
		row, err := q.UpdateJob(ctx, jobUpdateParams(job, workspace(ctx)))
		if err != nil {
			return notFound(err, "job %s", job.ID)
		}
		return insertEvent(ctx, q, core.Event{
			TaskID: row.TaskID, JobID: row.ID, Kind: "job.updated", Payload: core.JSONPayload(job),
		})
	})
}

func (s *Store) ListJobs(ctx context.Context, taskID string) ([]core.Job, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListJobs")
	rows, err := s.queries.ListJobs(ctx, db.ListJobsParams{TaskID: taskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return nil, err
	}
	result := make([]core.Job, len(rows))
	for i := range rows {
		result[i] = jobFromDB(rows[i])
	}
	return result, nil
}

// ListJobPage reads one page of ListJobs with its task-wide count. The count
// runs first, so a page past the end still states it.
func (s *Store) ListJobPage(ctx context.Context, taskID string, page store.PageQuery) (store.JobPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListJobPage")
	if err := page.Validate(); err != nil {
		return store.JobPage{}, err
	}
	var total int
	if err := s.boundary.QueryRow(ctx, `
		SELECT COUNT(*) FROM jobs j
		JOIN tasks t ON t.id = j.task_id
		WHERE j.task_id = $1 AND t.workspace_id = $2`, taskID, workspace(ctx)).Scan(&total); err != nil {
		return store.JobPage{}, err
	}
	rows, err := s.boundary.Query(ctx, `
		SELECT j.id, j.task_id, j.stage, j.harness, j.model_tier, j.runner, j.pack_version, j.confinement_tier, j.cost_usd, j.tokens_in, j.tokens_out, j.state, j.started_at, j.ended_at, j.updated_at, j.auth_mode, j.cache_read_tokens, j.cache_write_tokens FROM jobs j
		JOIN tasks t ON t.id = j.task_id
		LEFT JOIN work_orders wo ON wo.job_id = j.id
		WHERE j.task_id = $1 AND t.workspace_id = $2
		ORDER BY COALESCE(j.started_at, wo.queue_entered_at), j.id
		LIMIT $3 OFFSET $4`, taskID, workspace(ctx), page.Limit, page.Offset)
	if err != nil {
		return store.JobPage{}, err
	}
	defer rows.Close()
	persisted, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Job])
	if err != nil {
		return store.JobPage{}, err
	}
	jobs := make([]core.Job, len(persisted))
	for i := range persisted {
		jobs[i] = jobFromDB(persisted[i])
	}
	return store.JobPage{Jobs: jobs, Total: total}, nil
}

func (s *Store) GetLatestJob(ctx context.Context, taskID string) (core.Job, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetLatestJob")
	row, err := s.queries.GetLatestJob(ctx, db.GetLatestJobParams{TaskID: taskID, WorkspaceID: workspace(ctx)})
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Job{}, false, nil
	}
	if err != nil {
		return core.Job{}, false, err
	}
	return jobFromDB(row), true, nil
}

func (s *Store) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MaterializeApprovedSpecVersionAtGate")
	var children []core.Task
	var materialized bool
	titleSecrets := store.ReadTaskTitleSecrets(ctx, s)
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockDependencyEdgesTx(ctx, tx, workspace(ctx)); err != nil {
			return err
		}
		if err := lockTaskOperationTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		parentRow, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", taskID)
		}
		parent := taskFromDB(parentRow)
		var latestVersion int
		var latestApproved bool
		specErr := tx.QueryRow(ctx, `SELECT version, approved FROM task_specs WHERE task_id=$1 ORDER BY version DESC LIMIT 1`, taskID).Scan(&latestVersion, &latestApproved)
		if errors.Is(specErr, pgx.ErrNoRows) || (specErr == nil && (parent.State != core.TaskAwaiting || parent.GateKind != core.GateKindPlanApproval || latestVersion != version || !latestApproved)) {
			return nil
		}
		if specErr != nil {
			return specErr
		}
		children, _, err = s.approveAndMaterializeTx(ctx, tx, q, taskID, version, titleSecrets)
		if err != nil {
			return err
		}
		materialized = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !materialized {
		return nil, false, nil
	}
	hydrated, err := store.HydrateMaterializedChildren(children, func(id string) (core.Task, error) { return s.GetTask(ctx, id) })
	return hydrated, true, err
}

func (s *Store) ApproveSpecVersionAndMaterialize(ctx context.Context, taskID string, version int) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApproveSpecVersionAndMaterialize")
	var children []core.Task
	// The read precedes the transaction, which holds its own connection. Only
	// an approval that creates a child needs it (req-security-boundaries REQ-3).
	titleSecrets := store.ReadTaskTitleSecrets(ctx, s)
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockDependencyEdgesTx(ctx, tx, workspace(ctx)); err != nil {
			return err
		}
		var err error
		children, _, err = s.approveAndMaterializeTx(ctx, tx, q, taskID, version, titleSecrets)
		return err
	})
	if err != nil {
		return nil, err
	}
	return store.HydrateMaterializedChildren(children, func(id string) (core.Task, error) { return s.GetTask(ctx, id) })
}

// approveAndMaterializeTx approves a materializing version and creates the
// children it has none of yet, with their dispatch intents. It returns every
// child of the decomposition as the transaction holds it and, in the same
// order, the IDs of those this call created. The caller holds the
// dependency-edges lock, which comes before every task lock.
func (s *Store) approveAndMaterializeTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string, version int, titleSecrets store.TaskTitleSecrets) (children []core.Task, created []string, err error) {
	key := "conveyor:blueprint-approval:" + workspace(ctx) + ":" + taskID
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
		return nil, nil, err
	}
	parentRow, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return nil, nil, notFound(err, "task %s", taskID)
	}
	parent := taskFromDB(parentRow)
	// A legacy materializing approval waits for the version's open risk
	// order under enforce, as an ordinary approval does
	// (req-risk-based-review AC-4.8). An open order only ever ends, so
	// the read needs no task lock here.
	if err = planApprovalRiskRefusalTx(ctx, tx, q, taskID, version); err != nil {
		return nil, nil, err
	}
	var decompositionJSON []byte
	var wasApproved bool
	if err = tx.QueryRow(ctx, `SELECT decomposition, approved FROM task_specs
		WHERE task_id=$1 AND version=$2
		  AND version=(SELECT MAX(version) FROM task_specs WHERE task_id=$1)
		FOR UPDATE`, taskID, version).Scan(&decompositionJSON, &wasApproved); err != nil {
		return nil, nil, fmt.Errorf("spec version %d for task %s not found or superseded", version, taskID)
	}
	var decomposition []core.BlueprintDecompositionItem
	if len(decompositionJSON) > 0 {
		if err = json.Unmarshal(decompositionJSON, &decomposition); err != nil {
			return nil, nil, fmt.Errorf("decode blueprint decomposition: %w", err)
		}
	}
	if err = core.ValidateBlueprintDecomposition(decomposition); err != nil {
		return nil, nil, err
	}
	baseBranches := make(map[string]string, len(decomposition))
	for _, item := range decomposition {
		var baseBranch string
		if err = tx.QueryRow(ctx, `SELECT default_base FROM repos WHERE workspace_id=$1 AND name=$2`,
			workspace(ctx), strings.TrimSpace(item.Repo)).Scan(&baseBranch); err != nil {
			return nil, nil, fmt.Errorf("blueprint %s repository %q is not configured in workspace %s", item.ID, item.Repo, workspace(ctx))
		}
		baseBranches[item.ID] = store.NewTaskBaseBranch(baseBranch)
	}
	childrenBySub := map[string]core.Task{}
	rows, err := tx.Query(ctx, `SELECT id,origin_sub_id FROM tasks
		WHERE workspace_id=$1 AND parent_task_id=$2 AND origin_sub_id<>''
		ORDER BY origin_spec_version,created_at,id`, workspace(ctx), taskID)
	if err != nil {
		return nil, nil, err
	}
	existingIDs := map[string]string{}
	for rows.Next() {
		var id, originSubID string
		if scanErr := rows.Scan(&id, &originSubID); scanErr != nil {
			rows.Close()
			return nil, nil, scanErr
		}
		if _, exists := existingIDs[originSubID]; !exists {
			existingIDs[originSubID] = id
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	for originSubID, id := range existingIDs {
		childRow, getErr := q.GetTask(ctx, db.GetTaskParams{ID: id, WorkspaceID: workspace(ctx)})
		if getErr != nil {
			return nil, nil, getErr
		}
		childrenBySub[originSubID] = taskFromDB(childRow)
	}
	createdAt := time.Now().UTC()
	childrenToCreate := 0
	for _, item := range decomposition {
		if _, exists := childrenBySub[item.ID]; !exists {
			childrenToCreate++
		}
	}
	var titleRedactor *redact.Redactor
	if childrenToCreate > 0 {
		if titleRedactor, err = titleSecrets.Redactor(); err != nil {
			return nil, nil, err
		}
		_, err = insertEventWithID(ctx, q, core.Event{
			TaskID: taskID, Kind: "blueprint.materialized", At: createdAt,
			Payload: core.JSONPayload(map[string]any{
				"version": version, "children_created": childrenToCreate, "children_total": len(decomposition),
			}),
		})
		if err != nil {
			return nil, nil, err
		}
	}
	createdSubs := make(map[string]struct{}, len(decomposition))
	for _, item := range decomposition {
		if _, exists := childrenBySub[item.ID]; exists {
			continue
		}
		id := core.NewTaskID()
		title, titleStats := store.BlueprintChildTitle(titleRedactor, item.Summary)
		child := core.Task{
			ID: id, Workspace: parent.Workspace,
			Source: fmt.Sprintf("blueprint:%s@v%d#%s", parent.ID, version, item.ID),
			Title:  title,
			Body:   fmt.Sprintf("%s\n\nDefined by blueprint task %s, spec version %d (%s).", strings.TrimSpace(item.Summary), parent.ID, version, item.ID),
			Class:  parent.Class, Level: parent.Level,
			SpecApproval: parent.SpecApproval, PlanState: parent.PlanState, MergeApproval: parent.MergeApproval,
			PolicyVersion: parent.PolicyVersion,
			SetupContract: parent.SetupContract, Repo: strings.TrimSpace(item.Repo),
			BaseBranch: baseBranches[item.ID], Branch: gitx.BranchName(id),
			State: core.TaskQueued, NextStage: core.StageImplement,
			ParentTaskID: parent.ID, OriginSpecVersion: version, OriginSubID: item.ID,
			CreatedAt: createdAt,
		}
		// A materialized legacy child copies its parent's plan state
		// (component-task-lifecycle invariant 50).
		if err = store.PrepareTaskPlanState(&child); err != nil {
			return nil, nil, err
		}
		if _, err = q.InsertTask(ctx, taskInsertParams(child)); err != nil {
			return nil, nil, fmt.Errorf("materialize %s: %w", item.ID, err)
		}
		if err = writeTaskPlanState(ctx, tx, child); err != nil {
			return nil, nil, err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: child.ID, Kind: "task.created", Payload: store.TaskCreatedPayload(store.WithTaskTitleRedactions(ctx, titleStats), child), At: createdAt}); err != nil {
			return nil, nil, err
		}
		if err = insertEvent(ctx, q, store.IntakePlanStateEvent(child)); err != nil {
			return nil, nil, err
		}
		if _, err = s.enqueueTaskTx(ctx, tx, child.ID, child.Workspace); err != nil {
			return nil, nil, err
		}
		childrenBySub[item.ID] = child
		createdSubs[item.ID] = struct{}{}
	}
	for _, item := range decomposition {
		if _, created := createdSubs[item.ID]; !created {
			continue
		}
		child := childrenBySub[item.ID]
		for _, dependencySubID := range item.DependsOn {
			dependency := childrenBySub[dependencySubID]
			if _, err = tx.Exec(ctx, `INSERT INTO task_dependencies
				(workspace_id,task_id,depends_on_task_id) VALUES ($1,$2,$3)
				ON CONFLICT DO NOTHING`, workspace(ctx), child.ID, dependency.ID); err != nil {
				return nil, nil, fmt.Errorf("materialize dependency %s -> %s: %w", item.ID, dependencySubID, err)
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: child.ID, Kind: "task.dependency_added", At: createdAt,
				Payload: core.JSONPayload(map[string]string{"task_id": child.ID, "depends_on_task_id": dependency.ID})}); err != nil {
				return nil, nil, err
			}
		}
	}
	if !wasApproved {
		if _, err = q.ApproveLatestSpecVersion(ctx, db.ApproveLatestSpecVersionParams{TaskID: taskID, Version: int32(version), WorkspaceID: workspace(ctx)}); err != nil {
			return nil, nil, err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})}); err != nil {
			return nil, nil, err
		}
	}
	for _, item := range decomposition {
		child := childrenBySub[item.ID]
		children = append(children, child)
		if _, isNew := createdSubs[item.ID]; isNew {
			created = append(created, child.ID)
		}
	}
	return children, created, nil
}

func (s *Store) ListBlockingTaskIDs(ctx context.Context, taskID string) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListBlockingTaskIDs")
	rows, err := s.boundary.Query(ctx, `SELECT dependency.id
		FROM task_dependencies edge
		JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
			AND dependency.id=edge.depends_on_task_id
		WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
		ORDER BY dependency.id`, workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func (s *Store) ValidateTaskDependencies(ctx context.Context, dependencyIDs []string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "ValidateTaskDependencies")
	seen := map[string]bool{}
	for _, dependencyID := range dependencyIDs {
		dependencyID = strings.TrimSpace(dependencyID)
		if dependencyID == "" || seen[dependencyID] {
			return store.Refusef("depends_on contains an empty or duplicate task id")
		}
		seen[dependencyID] = true
		var dependencyWorkspace, dependencyState string
		if err := s.boundary.QueryRow(ctx, `SELECT workspace_id, state FROM tasks WHERE id=$1`, dependencyID).
			Scan(&dependencyWorkspace, &dependencyState); err != nil {
			err = notFound(err, "dependency task %s", dependencyID)
			if errors.Is(err, store.ErrNotFound) {
				return store.Refuse(err)
			}
			return err
		}
		if dependencyWorkspace != workspace(ctx) {
			return store.Refusef("dependency task %s belongs to another workspace", dependencyID)
		}
		if core.TaskTerminal(core.TaskState(dependencyState)) {
			return store.Refusef("dependency task %s is not open", dependencyID)
		}
	}
	return nil
}

func (s *Store) ListDependentTaskIDs(ctx context.Context, taskID string) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDependentTaskIDs")
	rows, err := s.boundary.Query(ctx, `SELECT task_id FROM task_dependencies
		WHERE workspace_id=$1 AND depends_on_task_id=$2 ORDER BY task_id`, workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func (s *Store) ListDependencyBlockers(ctx context.Context, taskIDs []string) (map[string]store.DependencyBlockers, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDependencyBlockers")
	if len(taskIDs) == 0 {
		return map[string]store.DependencyBlockers{}, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT edge.task_id, dependency.id, dependency.state
		FROM task_dependencies edge
		JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
			AND dependency.id=edge.depends_on_task_id
		WHERE edge.workspace_id=$1 AND edge.task_id=ANY($2::text[])
			AND dependency.state<>'merged'
		ORDER BY edge.task_id, dependency.id`, workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListDependencyBlockers", "blockers", rows)
	defer rows.Close()
	result := map[string]store.DependencyBlockers{}
	for rows.Next() {
		var taskID, dependencyID, state string
		if err = rows.Scan(&taskID, &dependencyID, &state); err != nil {
			return nil, err
		}
		blockers := result[taskID]
		blockers.BlockingTaskIDs = append(blockers.BlockingTaskIDs, dependencyID)
		if core.TaskTerminal(core.TaskState(state)) {
			blockers.UnsatisfiableTaskIDs = append(blockers.UnsatisfiableTaskIDs, dependencyID)
		}
		result[taskID] = blockers
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) AddTaskDependency(ctx context.Context, request store.DependencyAdditionRequest) (store.DependencyAdditionResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AddTaskDependency")
	request.TaskID = strings.TrimSpace(request.TaskID)
	request.DependsOnTaskID = strings.TrimSpace(request.DependsOnTaskID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.TaskID == "" || request.DependsOnTaskID == "" || request.RequestID == "" {
		return store.DependencyAdditionResult{}, store.ErrTaskDependencyInvalid
	}
	if request.TaskID == request.DependsOnTaskID {
		return store.DependencyAdditionResult{}, fmt.Errorf("%w: task cannot depend on itself", store.ErrTaskDependencyConflict)
	}
	actor := store.ActorFromContext(ctx)
	added, replayed := false, false
	// audited is set by the attempt that records this request's fresh audit
	// row. That row is a committed operator dependency action on the task
	// even when the edge already existed; a request-id replay writes nothing
	// (component-operator-notifications invariant 17).
	audited := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		audited = false
		if err := lockDependencyEdgesTx(ctx, tx, workspace(ctx)); err != nil {
			return err
		}
		prior, priorActor, priorAdded, err := dependencyAdditionTx(ctx, tx, request.RequestID)
		if err != nil {
			return err
		}
		if prior != nil {
			if *prior != request || priorActor.ID != actor.ID || priorActor.Role != actor.Role {
				return fmt.Errorf("%w: request_id %s was already used for different dependency addition inputs", store.ErrTaskDependencyConflict, request.RequestID)
			}
			added, replayed = priorAdded, true
			return nil
		}

		added, err = addTaskDependencyTx(ctx, tx, q, request, actor, time.Now().UTC())
		audited = err == nil
		return err
	})
	if err != nil {
		return store.DependencyAdditionResult{}, err
	}
	if audited {
		store.NoteMutationCommitted(ctx)
	}
	task, err := s.GetTask(ctx, request.TaskID)
	if err != nil {
		// The addition is committed and only the response read failed:
		// Added reports this call's committed edge with the read error
		// (component-operator-notifications invariant 17). A replay
		// committed nothing.
		return store.DependencyAdditionResult{RequestID: request.RequestID, Added: added && !replayed}, err
	}
	return store.DependencyAdditionResult{Task: task, RequestID: request.RequestID, Added: added}, nil
}

// lockDependencyTasksTx locks the task rows of a dependency in ID order and
// returns their states. A task that the workspace does not have is absent.
func lockDependencyTasksTx(ctx context.Context, tx pgx.Tx, ids ...string) (map[string]core.TaskState, error) {
	rows, err := tx.Query(ctx, `SELECT id,state FROM tasks
		WHERE workspace_id=$1 AND id=ANY($2::text[]) ORDER BY id FOR UPDATE`, workspace(ctx), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]core.TaskState{}
	for rows.Next() {
		var id, state string
		if err = rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		states[id] = core.TaskState(state)
	}
	return states, rows.Err()
}

// dependencyAdditionTx reads the receipt of a dependency addition by request
// ID, or nil when the workspace has none.
func dependencyAdditionTx(ctx context.Context, tx pgx.Tx, requestID string) (*store.DependencyAdditionRequest, store.Actor, bool, error) {
	var prior store.DependencyAdditionRequest
	var actor store.Actor
	var added bool
	err := tx.QueryRow(ctx, `SELECT task_id,depends_on_task_id,reason,request_id,actor_id,actor_role,added
		FROM task_dependency_additions WHERE workspace_id=$1 AND request_id=$2`, workspace(ctx), requestID).
		Scan(&prior.TaskID, &prior.DependsOnTaskID, &prior.Reason, &prior.RequestID, &actor.ID, &actor.Role, &added)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.Actor{}, false, nil
	}
	if err != nil {
		return nil, store.Actor{}, false, err
	}
	return &prior, actor, added, nil
}

// addTaskDependencyTx checks a fresh dependency addition and writes its edge,
// receipt, event and queue pause. It reports false for an edge that already
// existed, which records only the receipt. The caller holds the workspace's
// edge lock and has read the request's receipt.
func addTaskDependencyTx(ctx context.Context, tx pgx.Tx, q *db.Queries, request store.DependencyAdditionRequest, actor store.Actor, now time.Time) (bool, error) {
	states, err := lockDependencyTasksTx(ctx, tx, request.TaskID, request.DependsOnTaskID)
	if err != nil {
		return false, err
	}
	if _, exists := states[request.TaskID]; !exists {
		return false, fmt.Errorf("task %s: %w", request.TaskID, store.ErrNotFound)
	}
	if _, exists := states[request.DependsOnTaskID]; !exists {
		return false, fmt.Errorf("dependency task %s: %w", request.DependsOnTaskID, store.ErrNotFound)
	}
	if core.TaskTerminal(states[request.TaskID]) {
		return false, fmt.Errorf("task %s is not open: %w", request.TaskID, store.ErrTaskTerminal)
	}
	if core.TaskTerminal(states[request.DependsOnTaskID]) {
		return false, fmt.Errorf("dependency task %s is not open: %w", request.DependsOnTaskID, store.ErrTaskTerminal)
	}
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_dependencies
		WHERE workspace_id=$1 AND task_id=$2 AND depends_on_task_id=$3)`,
		workspace(ctx), request.TaskID, request.DependsOnTaskID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		var cycle bool
		if err = tx.QueryRow(ctx, `WITH RECURSIVE reachable(id) AS (
			SELECT depends_on_task_id FROM task_dependencies WHERE workspace_id=$1 AND task_id=$2
			UNION
			SELECT edge.depends_on_task_id FROM task_dependencies edge
			JOIN reachable ON reachable.id=edge.task_id WHERE edge.workspace_id=$1
		) SELECT EXISTS (SELECT 1 FROM reachable WHERE id=$3)`,
			workspace(ctx), request.DependsOnTaskID, request.TaskID).Scan(&cycle); err != nil {
			return false, err
		}
		if cycle {
			return false, fmt.Errorf("%w: %s already reaches %s", store.ErrTaskDependencyCycle, request.DependsOnTaskID, request.TaskID)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO task_dependencies (workspace_id,task_id,depends_on_task_id)
			VALUES ($1,$2,$3)`, workspace(ctx), request.TaskID, request.DependsOnTaskID); err != nil {
			return false, err
		}
	}
	added := !exists
	if _, err = tx.Exec(ctx, `INSERT INTO task_dependency_additions
		(workspace_id,request_id,task_id,depends_on_task_id,reason,actor_id,actor_role,added,created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		workspace(ctx), request.RequestID, request.TaskID, request.DependsOnTaskID,
		request.Reason, actor.ID, actor.Role, added, now); err != nil {
		return false, err
	}
	if !added {
		return false, nil
	}
	if err = insertEvent(ctx, q, core.Event{
		TaskID: request.TaskID, Kind: "task.dependency_added", ActorID: actor.ID, ActorRole: actor.Role, At: now,
		Payload: core.JSONPayload(map[string]any{
			"task_id": request.TaskID, "depends_on_task_id": request.DependsOnTaskID,
			"reason": request.Reason, "request_id": request.RequestID,
		}),
	}); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE work_orders SET queue_blocked_at=$1,updated_at=$1
		WHERE workspace_id=$2 AND task_id=$3 AND stage IN ('implement','verify')
			AND state='queued' AND queue_blocked_at IS NULL`, now, workspace(ctx), request.TaskID)
	return err == nil, err
}

func (s *Store) RemoveTaskDependency(ctx context.Context, request store.DependencyRemovalRequest) (store.DependencyRemovalResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RemoveTaskDependency")
	request.TaskID = strings.TrimSpace(request.TaskID)
	request.DependsOnTaskID = strings.TrimSpace(request.DependsOnTaskID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.TaskID == "" || request.DependsOnTaskID == "" || request.RequestID == "" {
		return store.DependencyRemovalResult{}, store.ErrTaskDependencyInvalid
	}
	actor := store.ActorFromContext(ctx)
	removed := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		removed = false
		key := "conveyor:dependency-remove:" + workspace(ctx) + ":" + request.TaskID
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
			return err
		}
		var prior store.DependencyRemovalRequest
		var actorID, actorRole string
		err := tx.QueryRow(ctx, `SELECT task_id,depends_on_task_id,reason,request_id,actor_id,actor_role
			FROM task_dependency_removals WHERE workspace_id=$1 AND request_id=$2`,
			workspace(ctx), request.RequestID).
			Scan(&prior.TaskID, &prior.DependsOnTaskID, &prior.Reason, &prior.RequestID, &actorID, &actorRole)
		if err == nil {
			if prior != request || actorID != actor.ID || actorRole != string(actor.Role) {
				return fmt.Errorf("%w: request_id %s was already used for different dependency removal inputs", store.ErrTaskDependencyConflict, request.RequestID)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		command, err := tx.Exec(ctx, `DELETE FROM task_dependencies
			WHERE workspace_id=$1 AND task_id=$2 AND depends_on_task_id=$3`,
			workspace(ctx), request.TaskID, request.DependsOnTaskID)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return fmt.Errorf("%w: %s -> %s", store.ErrDependencyEdgeNotFound, request.TaskID, request.DependsOnTaskID)
		}
		now := time.Now().UTC()
		if _, err = tx.Exec(ctx, `INSERT INTO task_dependency_removals
			(workspace_id,request_id,task_id,depends_on_task_id,reason,actor_id,actor_role,created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			workspace(ctx), request.RequestID, request.TaskID, request.DependsOnTaskID,
			request.Reason, actor.ID, actor.Role, now); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{
			TaskID: request.TaskID, Kind: "task.dependency_removed", ActorID: actor.ID, ActorRole: actor.Role, At: now,
			Payload: core.JSONPayload(map[string]any{
				"task_id": request.TaskID, "depends_on_task_id": request.DependsOnTaskID,
				"actor": actor.ID, "reason": request.Reason, "request_id": request.RequestID,
			}),
		}); err != nil {
			return err
		}
		if err = s.resumeDependencyQueueClocksTx(ctx, tx, request.TaskID, now); err != nil {
			return err
		}
		removed = true
		return nil
	})
	if err != nil {
		return store.DependencyRemovalResult{}, err
	}
	if removed {
		// A request-id replay wrote nothing and notes nothing
		// (component-operator-notifications invariant 17).
		store.NoteMutationCommitted(ctx)
	}
	task, err := s.GetTask(ctx, request.TaskID)
	if err != nil {
		// The removal is committed and only the response read failed:
		// Removed reports this call's committed removal with the read error
		// (component-operator-notifications invariant 17).
		return store.DependencyRemovalResult{RequestID: request.RequestID, Removed: removed}, err
	}
	return store.DependencyRemovalResult{Task: task, RequestID: request.RequestID, Removed: removed}, nil
}

func (s *Store) CreateIntervention(ctx context.Context, intervention core.Intervention) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateIntervention")
	if !intervention.Action.Valid() {
		return fmt.Errorf("invalid intervention action %q", intervention.Action)
	}
	actor := store.ActorFromContext(ctx)
	if intervention.ActorID == "" {
		intervention.ActorID = actor.ID
	}
	if intervention.ActorRole == "" {
		intervention.ActorRole = actor.Role
	}
	if intervention.At.IsZero() {
		intervention.At = time.Now().UTC()
	}
	return s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		_, err := q.GetTask(ctx, db.GetTaskParams{ID: intervention.TaskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", intervention.TaskID)
		}
		if intervention.JobID != "" {
			job, err := q.GetJob(ctx, db.GetJobParams{ID: intervention.JobID, WorkspaceID: workspace(ctx)})
			if err != nil || job.TaskID != intervention.TaskID {
				return fmt.Errorf("job %s does not belong to task %s in workspace %s", intervention.JobID, intervention.TaskID, workspace(ctx))
			}
		}
		if _, err := q.InsertIntervention(ctx, interventionInsertParams(intervention)); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{
			TaskID:    intervention.TaskID,
			JobID:     intervention.JobID,
			Kind:      "intervention." + string(intervention.Action),
			ActorID:   intervention.ActorID,
			ActorRole: intervention.ActorRole,
			Payload: core.JSONPayload(map[string]any{
				"reason_code": intervention.ReasonCode,
				"comment":     intervention.Comment,
			}),
			At: intervention.At,
		}); err != nil {
			return err
		}
		return nil
	})
}

func (s *Store) CancelTaskCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CancelTaskCommand")
	if !lease.ValidFor(intervention.TaskID) {
		return core.Task{}, fmt.Errorf("task cancellation requires a valid taskops lease")
	}
	if intervention.Action != core.InterventionCancel || strings.TrimSpace(intervention.ReasonCode) == "" {
		return core.Task{}, fmt.Errorf("cancel intervention requires a reason")
	}
	// The lock sits here and not in cancelTaskTx because StartOverTaskCommand
	// already holds it when it calls cancelTaskTx (DEC-50; component-task-lifecycle).
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockTaskOperationTx(ctx, tx, workspace(ctx), intervention.TaskID); err != nil {
			return err
		}
		// A child's cancellation takes its parent's task-operation lock
		// before its own row lock, in the order every terminal child command
		// uses (lockParentTaskOperationTx). It still closes no parent inline.
		if err := lockParentTaskOperationTx(ctx, tx, workspace(ctx), intervention.TaskID); err != nil {
			return err
		}
		if err := s.cancelTaskTx(ctx, tx, q, intervention); err != nil {
			return err
		}
		return s.settleTaskDecisionsTx(ctx, tx, q, intervention.TaskID, core.TaskClosed, false)
	})
	if err != nil {
		return core.Task{}, err
	}
	return s.GetTask(ctx, intervention.TaskID)
}

// MergeTaskAtGateCommand completes a confirmed forge merge at the
// merge_approval gate in one transaction under the task-operation lock
// (DEC-64(1,7); component-task-lifecycle): approve intervention, approval
// binding, merge.confirmed, then intervention.merge.
func (s *Store) MergeTaskAtGateCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention, approvedHead string, confirmed core.Event, final *core.TaskApproval) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MergeTaskAtGateCommand")
	if !lease.ValidFor(intervention.TaskID) {
		return core.Task{}, fmt.Errorf("gate merge requires a valid taskops lease")
	}
	if err := core.ValidateGateMerge(intervention, approvedHead, confirmed); err != nil {
		return core.Task{}, err
	}
	approvedHead = strings.TrimSpace(approvedHead)
	actor := store.ActorFromContext(ctx)
	if intervention.ActorID == "" {
		intervention.ActorID = actor.ID
	}
	if intervention.ActorRole == "" {
		intervention.ActorRole = actor.Role
	}
	if intervention.At.IsZero() {
		intervention.At = time.Now().UTC()
	}
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		key := "conveyor:task-operation:" + workspace(ctx) + ":" + intervention.TaskID
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
			return err
		}
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: intervention.TaskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", intervention.TaskID)
		}
		current := taskFromDB(before)
		if _, err = core.TransitionGateMerge(current.State, current.GateKind); err != nil {
			return err
		}
		if intervention.JobID != "" {
			job, getErr := q.GetJob(ctx, db.GetJobParams{ID: intervention.JobID, WorkspaceID: workspace(ctx)})
			if getErr != nil || job.TaskID != intervention.TaskID {
				return fmt.Errorf("job %s does not belong to task %s", intervention.JobID, intervention.TaskID)
			}
		}
		if before.ParentTaskID.Valid {
			// The merge is terminal and the shared command closes the parent
			// inline, so the parent's task-operation lock comes before the
			// intervention and approval writes (lockParentTaskOperationTx).
			if err = lockTaskOperationTx(ctx, tx, workspace(ctx), before.ParentTaskID.String); err != nil {
				return err
			}
		}
		if _, err = q.InsertIntervention(ctx, interventionInsertParams(intervention)); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: intervention.TaskID, JobID: intervention.JobID, Kind: "intervention." + string(intervention.Action), ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"reason_code": intervention.ReasonCode, "comment": intervention.Comment}), At: intervention.At}); err != nil {
			return err
		}
		bound, err := q.BindTaskApproval(ctx, db.BindTaskApprovalParams{ID: intervention.TaskID, WorkspaceID: workspace(ctx), HeadSha: approvedHead})
		if err != nil {
			return notFound(err, "task %s", intervention.TaskID)
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: intervention.TaskID, Kind: "approval.bound", Payload: core.JSONPayload(map[string]any{"workspace": bound.WorkspaceID, "task_id": intervention.TaskID, "approved_head": approvedHead})}); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, confirmed); err != nil {
			return err
		}
		_, err = s.applyTaskCommandTx(ctx, tx, q, intervention.TaskID, taskops.Command{Kind: core.TaskInterventionMerge, FinalApproval: final})
		return err
	})
	if err != nil {
		return core.Task{}, err
	}
	return s.GetTask(ctx, intervention.TaskID)
}

func (s *Store) cancelTaskTx(ctx context.Context, tx pgx.Tx, q *db.Queries, intervention core.Intervention) error {
	var priorState string
	err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), intervention.TaskID).Scan(&priorState)
	if err != nil {
		return notFound(err, "task %s", intervention.TaskID)
	}
	if core.TaskTerminal(core.TaskState(priorState)) {
		return store.ErrTaskTerminal
	}
	taskState, transitionErr := core.TransitionTask(core.TaskState(priorState), core.TaskCancel)
	if transitionErr != nil {
		return transitionErr
	}
	actor := store.ActorFromContext(ctx)
	if intervention.ActorID == "" {
		intervention.ActorID = actor.ID
	}
	if intervention.ActorRole == "" {
		intervention.ActorRole = actor.Role
	}
	if intervention.At.IsZero() {
		intervention.At = time.Now().UTC()
	}
	if intervention.JobID != "" {
		job, getErr := q.GetJob(ctx, db.GetJobParams{ID: intervention.JobID, WorkspaceID: workspace(ctx)})
		if getErr != nil || job.TaskID != intervention.TaskID {
			return fmt.Errorf("job %s does not belong to task %s", intervention.JobID, intervention.TaskID)
		}
	}
	if _, err = q.InsertIntervention(ctx, interventionInsertParams(intervention)); err != nil {
		return err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: intervention.TaskID, JobID: intervention.JobID, Kind: "intervention.cancel", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"reason_code": intervention.ReasonCode, "comment": intervention.Comment}), At: intervention.At}); err != nil {
		return err
	}
	cancelled, err := cancelTaskWorkOrdersTx(ctx, tx, q, intervention.TaskID, core.TaskCancel, intervention.ActorID, intervention.ActorRole, intervention.At)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE tasks SET state=$1,gate_kind=$2,next_stage='',recovery_stage='',updated_at=$3 WHERE workspace_id=$4 AND id=$5 AND state=$6`, taskState, string(core.GateKindFor(core.TaskState(taskState), core.TaskCancel)), intervention.At, workspace(ctx), intervention.TaskID, priorState); err != nil {
		return err
	}
	if err = deleteProposedTaskContextTx(ctx, tx, intervention.TaskID); err != nil {
		return err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: intervention.TaskID, Kind: "task.state_changed", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"from": priorState, "to": taskState, "command": core.TaskCancel}), At: intervention.At}); err != nil {
		return err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: intervention.TaskID, Kind: "task.cancelled", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"actor": intervention.ActorID, "reason": intervention.ReasonCode, "comment": intervention.Comment, "from": priorState, "cancelled_work_orders": cancelled}), At: intervention.At}); err != nil {
		return err
	}
	if err = s.recordDependencyOutcomeTx(ctx, tx, intervention.TaskID, taskState, intervention.At); err != nil {
		return err
	}
	return nil
}

// cancelTaskWorkOrdersTx is the terminal sweep: every order of the task that
// is not completed or cancelled moves to cancelled under order.cancel, loses its
// claim, has retry suppressed, fails its job, and records one
// work_order.cancelled event. Cancellation and every other edge into merged or
// closed share it (component-task-lifecycle "Terminal retirement of work
// orders"; req-task-lifecycle-and-queue AC-8.1).
func cancelTaskWorkOrdersTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string, taskCommand core.TaskCommand, actorID string, actorRole core.ActorRole, at time.Time) ([]string, error) {
	ids, _, err := cancelWorkOrdersTx(ctx, tx, q, taskID, 0, "", core.TaskTerminalSuppressionReason, func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage {
		return store.TerminalSweepPayload(id, attemptID, sessionID, from, taskCommand)
	}, actorID, actorRole, at)
	return ids, err
}

// cancelWorkOrdersTx retires the task's unfinished orders. reviewRound zero
// selects every order (the terminal sweep); a positive round selects that
// review round's unfinished seats except keepID (a fail-fast settlement). It
// returns the cancelled ids and their review seats.
func cancelWorkOrdersTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string, reviewRound int, keepID, reason string, payload func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage, actorID string, actorRole core.ActorRole, at time.Time) ([]string, []int, error) {
	rows, err := tx.Query(ctx, `SELECT id,job_id,state,attempt_id,session_id,review_seat FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND state NOT IN ('completed','cancelled')
		AND ($3=0 OR (stage='review' AND review_round=$3 AND id<>$4)) ORDER BY id FOR UPDATE`, workspace(ctx), taskID, reviewRound, keepID)
	if err != nil {
		return nil, nil, err
	}
	type cancelledOrder struct {
		id, jobID, attemptID, sessionID string
		state                           core.WorkOrderState
		seat                            int
	}
	var orders []cancelledOrder
	for rows.Next() {
		var order cancelledOrder
		if err = rows.Scan(&order.id, &order.jobID, &order.state, &order.attemptID, &order.sessionID, &order.seat); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if _, err = core.TransitionWorkOrder(order.state, core.WorkOrderCmdCancel); err != nil {
			rows.Close()
			return nil, nil, err
		}
		orders = append(orders, order)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	cancelled, seats, jobIDs := []string{}, []int{}, []string{}
	for _, order := range orders {
		tag, updateErr := tx.Exec(ctx, `UPDATE work_orders SET state='cancelled',
			last_attempt_outcome=CASE WHEN state='claimed' THEN 'cancelled' ELSE last_attempt_outcome END,
			last_attempt_id=CASE WHEN attempt_id<>'' THEN attempt_id ELSE last_attempt_id END,
			attempt_id='',
			claimant_id=CASE WHEN attempt_id<>'' THEN '' ELSE claimant_id END,
			session_id=CASE WHEN attempt_id<>'' THEN '' ELSE session_id END,
			client_token_hash=CASE WHEN attempt_id<>'' THEN '' ELSE client_token_hash END,
			agent=CASE WHEN attempt_id<>'' THEN '' ELSE agent END,
			model=CASE WHEN attempt_id<>'' THEN '' ELSE model END,
			worker_id=CASE WHEN attempt_id<>'' THEN '' ELSE worker_id END,
			model_enforcement=CASE WHEN attempt_id<>'' THEN '' ELSE model_enforcement END,
			lease_expires_at=CASE WHEN attempt_id<>'' THEN NULL ELSE lease_expires_at END,
			execution_started_at=CASE WHEN attempt_id<>'' THEN NULL ELSE execution_started_at END,
			execution_deadline=CASE WHEN attempt_id<>'' THEN NULL ELSE execution_deadline END,
			retry_suppressed=true,retry_suppression_reason=$5,next_retry_at=NULL,
			updated_at=$1 WHERE workspace_id=$2 AND id=$3 AND state=$4`, at, workspace(ctx), order.id, order.state, reason)
		if updateErr != nil {
			return nil, nil, updateErr
		}
		if tag.RowsAffected() != 1 {
			return nil, nil, fmt.Errorf("work order %s changed during retirement", order.id)
		}
		cancelled, seats, jobIDs = append(cancelled, order.id), append(seats, order.seat), append(jobIDs, order.jobID)
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: order.jobID, Kind: "work_order.cancelled", ActorID: actorID, ActorRole: actorRole, Payload: payload(order.id, order.attemptID, order.sessionID, order.state), At: at}); err != nil {
			return nil, nil, err
		}
	}
	if len(jobIDs) != 0 {
		if _, err = tx.Exec(ctx, `UPDATE jobs SET state='failed',ended_at=$1,updated_at=$1 WHERE task_id=$2 AND id=ANY($3) AND state<>'done'`, at, taskID, jobIDs); err != nil {
			return nil, nil, err
		}
	}
	return cancelled, seats, nil
}

func (s *Store) ListInterventions(ctx context.Context, taskID string) ([]core.Intervention, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListInterventions")
	rows, err := s.queries.ListInterventions(ctx, db.ListInterventionsParams{TaskID: taskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return nil, err
	}
	result := make([]core.Intervention, len(rows))
	for i := range rows {
		result[i] = interventionFromDB(rows[i])
	}
	return result, nil
}

func lockDependencyEdgesTx(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	key := "conveyor:dependency-edges:" + workspaceID
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
		return fmt.Errorf("lock dependency edges in workspace %s: %w", workspaceID, err)
	}
	return nil
}

func taskInsertParams(task core.Task) db.InsertTaskParams {
	return db.InsertTaskParams{
		ID: task.ID, WorkspaceID: task.Workspace, Source: task.Source,
		Title: task.Title, Body: task.Body, Class: task.Class,
		EscalationLevel: string(task.Level), RepoName: task.Repo,
		// Every insert stores hold false; a task carries no worker reservation
		// (DEC-125(3); component-persistence).
		Mode: string(task.Mode), Hold: false, SpecApproval: task.SpecApproval, MergeApproval: task.MergeApproval,
		PolicyVersion: int32(task.PolicyVersion),
		SetupName:     task.SetupName, SetupContract: setupContractJSON(task.SetupContract),
		ReviewedHeadSha: task.ReviewedHeadSHA, ApprovedHeadSha: task.ApprovedHeadSHA, ApprovalStale: task.ApprovalStale,
		RefreshBaselineSha: task.RefreshBaselineSHA, RefreshHeadSha: task.RefreshHeadSHA, RefreshReviewScope: task.RefreshReviewScope,
		BaseBranch: task.BaseBranch, Branch: task.Branch, State: string(task.State),
		NextStage: string(task.NextStage), RecoveryStage: string(task.RecoveryStage),
		ParentTaskID: nullableText(task.ParentTaskID), OriginSpecVersion: int32(task.OriginSpecVersion), OriginSubID: task.OriginSubID,
		IntakeKey: nullableText(task.IntakeKey), CreatedAt: timestamp(task.CreatedAt),
	}
}

func taskFromDB(task db.Task) core.Task {
	var setup config.PolicyContract
	_ = json.Unmarshal(task.SetupContract, &setup)
	var checkStatusDeadline *time.Time
	if task.CheckStatusDeadline.Valid {
		deadline := task.CheckStatusDeadline.Time.UTC()
		checkStatusDeadline = &deadline
	}
	var polishCitedPaths []string
	if task.PolishCitedPaths != "" {
		_ = json.Unmarshal([]byte(task.PolishCitedPaths), &polishCitedPaths)
	}
	return core.Task{
		CheckStatusDeadline: checkStatusDeadline, CheckStatusDeadlineHead: task.CheckStatusDeadlineHead.String,
		ID: task.ID, Workspace: task.WorkspaceID, Source: task.Source, IntakeKey: task.IntakeKey.String,
		Supersedes: task.Supersedes.String, SupersededBy: task.SupersededBy.String, IntakeOperatorDirection: task.IntakeOperatorDirection,
		Title: task.Title, Body: task.Body, Class: task.Class,
		Level: core.EscalationLevel(task.EscalationLevel), Repo: task.RepoName,
		Mode: core.TaskMode(task.Mode), Hold: task.Hold, SpecApproval: task.SpecApproval, PlanState: core.PlanState(task.PlanState), MergeApproval: task.MergeApproval,
		PolicyVersion: int(task.PolicyVersion),
		SetupName:     task.SetupName, SetupContract: setup,
		ReviewedHeadSHA: task.ReviewedHeadSha, ApprovedHeadSHA: task.ApprovedHeadSha, ApprovalStale: task.ApprovalStale,
		RefreshBaselineSHA: task.RefreshBaselineSha, RefreshHeadSHA: task.RefreshHeadSha, RefreshReviewScope: task.RefreshReviewScope,
		PolishPending: task.PolishPending, PolishFastCloseActive: task.PolishFastCloseActive, PolishFallbackDelta: task.PolishFallbackDelta,
		PolishBaselineSHA: task.PolishBaselineSha, PolishHeadSHA: task.PolishHeadSha, PolishRound: int(task.PolishRound), PolishCitedPaths: polishCitedPaths,
		BaseBranch: task.BaseBranch, Branch: task.Branch,
		State: core.TaskState(task.State), GateKind: core.GateKind(task.GateKind.String), NextStage: core.Stage(task.NextStage), RecoveryStage: core.Stage(task.RecoveryStage),
		ParentTaskID: task.ParentTaskID.String, OriginSpecVersion: int(task.OriginSpecVersion), OriginSubID: task.OriginSubID,
		CreatedAt: task.CreatedAt.Time, Crate: taskCrateFromDB(task.CrateID),
	}
}

// taskCrateFromDB carries the stored crate ID. A task row read adds the
// crate's name (component-crates, Public surfaces).
func taskCrateFromDB(crateID pgtype.Text) *core.TaskCrate {
	if !crateID.Valid || crateID.String == "" {
		return nil
	}
	return &core.TaskCrate{ID: crateID.String}
}

func setupContractJSON(setup config.PolicyContract) []byte {
	data, _ := json.Marshal(setup)
	return data
}

func jobInsertParams(job core.Job) db.InsertJobParams {
	return db.InsertJobParams{
		ID: job.ID, TaskID: job.TaskID, Stage: string(job.Stage), Harness: job.Harness,
		ModelTier: job.ModelTier, AuthMode: job.AuthMode, Runner: job.Runner,
		PackVersion: job.PackVersion, ConfinementTier: job.Confinement,
		CostUsd: nullableFloat(job.CostUSD), TokensIn: job.TokensIn,
		TokensOut: job.TokensOut, State: string(job.State),
		StartedAt: nullableTimestamp(job.StartedAt), EndedAt: nullableTimestamp(job.EndedAt),
	}
}

func insertJob(ctx context.Context, q *db.Queries, job core.Job) error {
	if _, err := q.InsertJob(ctx, jobInsertParams(job)); err != nil {
		return err
	}
	// The cache counts of migration 199 are written beside the insert, and
	// only when set, so the insert names no column newer than the oldest
	// schema a migration fixture creates a job in (component-persistence).
	if job.CacheReadTokens != 0 || job.CacheWriteTokens != 0 {
		if _, err := q.DB().Exec(ctx, `UPDATE jobs SET cache_read_tokens=$2, cache_write_tokens=$3 WHERE id=$1`, job.ID, job.CacheReadTokens, job.CacheWriteTokens); err != nil {
			return err
		}
	}
	return refreshTaskActivityColumns(ctx, q.DB(), job.TaskID)
}

func jobUpdateParams(job core.Job, workspace string) db.UpdateJobParams {
	return db.UpdateJobParams{
		ID: job.ID, Stage: string(job.Stage), Harness: job.Harness,
		ModelTier: job.ModelTier, AuthMode: job.AuthMode, Runner: job.Runner,
		PackVersion: job.PackVersion, ConfinementTier: job.Confinement,
		CostUsd: nullableFloat(job.CostUSD), TokensIn: job.TokensIn,
		TokensOut: job.TokensOut, State: string(job.State),
		StartedAt: nullableTimestamp(job.StartedAt), EndedAt: nullableTimestamp(job.EndedAt),
		WorkspaceID: workspace, CacheReadTokens: job.CacheReadTokens, CacheWriteTokens: job.CacheWriteTokens,
	}
}

func jobFromDB(job db.Job) core.Job {
	return core.Job{
		ID: job.ID, TaskID: job.TaskID, Stage: core.Stage(job.Stage), Harness: job.Harness,
		ModelTier: job.ModelTier, AuthMode: job.AuthMode, Runner: job.Runner,
		PackVersion: job.PackVersion, Confinement: job.ConfinementTier,
		CostUSD: floatPointer(job.CostUsd), TokensIn: job.TokensIn,
		TokensOut: job.TokensOut, State: core.JobState(job.State),
		StartedAt: job.StartedAt.Time, EndedAt: nullableTime(job.EndedAt),
		CacheReadTokens: job.CacheReadTokens, CacheWriteTokens: job.CacheWriteTokens,
	}
}

func interventionInsertParams(intervention core.Intervention) db.InsertInterventionParams {
	return db.InsertInterventionParams{
		TaskID: intervention.TaskID, JobID: nullableText(intervention.JobID),
		ActorID: intervention.ActorID, ActorRole: string(intervention.ActorRole),
		Action: string(intervention.Action), ReasonCode: intervention.ReasonCode,
		Comment: intervention.Comment, At: timestamp(intervention.At),
	}
}

func interventionFromDB(intervention db.Intervention) core.Intervention {
	return core.Intervention{
		ID: intervention.ID, TaskID: intervention.TaskID, JobID: intervention.JobID.String,
		ActorID: intervention.ActorID, ActorRole: core.ActorRole(intervention.ActorRole),
		Action: core.InterventionAction(intervention.Action), ReasonCode: intervention.ReasonCode,
		Comment: intervention.Comment, At: intervention.At.Time,
	}
}
