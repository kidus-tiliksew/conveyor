package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// All task command writers use taskTx and writeRow. The command lock shares
// the callback identity (DEC-38, component-persistence).
func (s *Store) taskTx(ctx context.Context, id string, fn func(*sql.Tx) error) error {
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTaskOperation(ctx, tx, ws, id); err != nil {
			return err
		}
		return fn(tx)
	})
	if err == nil {
		noteTaskTxCommit(ctx)
	}
	return err
}
func taskWrite(ctx context.Context, tx *sql.Tx, id string, values map[string]any) error {
	values["updated_at"] = time.Now().UTC()
	_, err := writeRow(ctx, tx, rowWrite{table: "tasks", operation: "UPDATE", values: values, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": id}})
	return err
}
func taskEvent(ctx context.Context, tx *sql.Tx, e core.Event) error {
	actor := store.ActorFromContext(ctx)
	// PostgreSQL rejects NUL in text. Enforce the reference input domain here,
	// after the projection write, so a rejected audit insert rolls back the tx.
	if strings.ContainsRune(actor.ID, 0) || strings.ContainsRune(e.ActorID, 0) {
		return fmt.Errorf("audit actor contains NUL")
	}
	return insertEvent(ctx, tx, e)
}

// taskColumns reads a NULL plan_state as needed, the value PostgreSQL's column
// default gives a row a writer from before migration 161 inserts. A SingleStore
// writer from before migration 0035 that still runs during an overlapping
// deployment inserts such a row after the fill, and its reads must not fail
// (component-plan-state invariant 8).
const taskColumns = `id,workspace_id,source,COALESCE(intake_key,''),title,body,class,escalation_level,mode,hold,spec_approval,merge_approval,policy_version,setup_name,setup_contract,reviewed_head_sha,approved_head_sha,approval_stale,refresh_baseline_sha,refresh_head_sha,refresh_review_scope,repo_name,base_branch,branch,state,next_stage,recovery_stage,COALESCE(parent_task_id,''),origin_spec_version,origin_sub_id,created_at,COALESCE(assignee_user_id,''),COALESCE(supersedes,''),COALESCE(superseded_by,''),intake_operator_direction,COALESCE(gate_kind,''),check_status_deadline,COALESCE(check_status_deadline_head,''),COALESCE(plan_state,'needed'),COALESCE(crate_id,''),COALESCE(assignee_companion_id,''),polish_pending,polish_fast_close_active,polish_fallback_delta,polish_baseline_sha,polish_head_sha,polish_round,polish_cited_paths`

func scanTask(row interface{ Scan(...any) error }) (core.Task, error) {
	var t core.Task
	var setup []byte
	var assignee string
	var checkStatusDeadline sql.NullTime
	var crateID, assigneeCompanion string
	var polishCitedPathsJSON string
	err := row.Scan(&t.ID, &t.Workspace, &t.Source, &t.IntakeKey, &t.Title, &t.Body, &t.Class, &t.Level, &t.Mode, &t.Hold, &t.SpecApproval, &t.MergeApproval, &t.PolicyVersion, &t.SetupName, &setup, &t.ReviewedHeadSHA, &t.ApprovedHeadSHA, &t.ApprovalStale, &t.RefreshBaselineSHA, &t.RefreshHeadSHA, &t.RefreshReviewScope, &t.Repo, &t.BaseBranch, &t.Branch, &t.State, &t.NextStage, &t.RecoveryStage, &t.ParentTaskID, &t.OriginSpecVersion, &t.OriginSubID, &t.CreatedAt, &assignee, &t.Supersedes, &t.SupersededBy, &t.IntakeOperatorDirection, &t.GateKind, &checkStatusDeadline, &t.CheckStatusDeadlineHead, &t.PlanState, &crateID, &assigneeCompanion, &t.PolishPending, &t.PolishFastCloseActive, &t.PolishFallbackDelta, &t.PolishBaselineSHA, &t.PolishHeadSHA, &t.PolishRound, &polishCitedPathsJSON)
	if err != nil {
		return core.Task{}, err
	}
	if polishCitedPathsJSON != "" {
		_ = json.Unmarshal([]byte(polishCitedPathsJSON), &t.PolishCitedPaths)
	}
	if checkStatusDeadline.Valid {
		deadline := checkStatusDeadline.Time.UTC()
		t.CheckStatusDeadline = &deadline
	}
	if len(setup) > 0 {
		if err = json.Unmarshal(setup, &t.SetupContract); err != nil {
			return core.Task{}, err
		}
	}
	// At most one arm is set; the writer keeps it so. A connection reads
	// as its ID until hydration adds its name and live read facts.
	if assigneeCompanion != "" {
		t.Assignee = &core.TaskAssignee{CompanionID: assigneeCompanion}
	} else if assignee != "" {
		t.Assignee = &core.TaskAssignee{UserID: assignee}
	}
	if crateID != "" {
		t.Crate = &core.TaskCrate{ID: crateID}
	}
	return t, nil
}
func getTaskRow(ctx context.Context, db s2log.Executor, id string) (core.Task, error) {
	t, err := scanTask(documentRow(ctx, db, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id))
	return t, notFound(err, "task %s", id)
}

// lockedTaskRow reads the task row under its row lock. The lock waits for the
// last writer of the row, and the row commits on its own partition, so the
// read returns the state, gate and plan that writer committed. The operation
// lock alone can be released before a plain read sees that commit.
func lockedTaskRow(ctx context.Context, tx *sql.Tx, id string) (core.Task, error) {
	t, err := scanTask(documentRow(ctx, tx, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id))
	return t, notFound(err, "task %s", id)
}

// taskTerminalKey names the lock row that holds one task's terminal result.
// The workspace is length-framed, so no other workspace and task pair names
// the same key.
func taskTerminalKey(ws, task string) string {
	return "task-terminal:" + strconv.Itoa(len(ws)) + ":" + ws + ":" + task
}

// taskTerminalHolder locks the terminal claim row of one task and returns its
// holder. A caller takes it after the task-operation lock and before the task
// row. A commit that spans partitions can release the task-operation lock
// before the task row it wrote is visible to the next holder (see claimKey).
// The terminal result commits on the claim row itself, together with the
// release of that row, so the next holder of the claim reads it
// (component-persistence; component-submission-merge invariant 66).
func taskTerminalHolder(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	return claimKey(ctx, tx, taskTerminalKey(documentWorkspace(ctx), id))
}

// parseTaskTerminal reads a terminal claim holder: "" when no terminal
// command committed under the claim, or the terminal state it committed.
// Every other value is refused. It is never treated as a terminal result.
func parseTaskTerminal(id, holder string) (core.TaskState, error) {
	switch state := core.TaskState(holder); state {
	case "", core.TaskMerged, core.TaskClosed:
		return state, nil
	}
	return "", fmt.Errorf("task %s has a malformed terminal claim %q", id, holder)
}

// claimTaskTerminal locks the terminal claim of one task for command. It
// refuses the command with the lifecycle error from the recorded terminal
// state, which has no legal successor, and it refuses a malformed holder.
// An empty holder does not prove that the task is live: a task that ended
// before terminal claims existed has none, so the caller reads the task row
// with lockedTaskRow.
func claimTaskTerminal(ctx context.Context, tx *sql.Tx, id string, command core.TaskCommand) error {
	holder, err := taskTerminalHolder(ctx, tx, id)
	if err != nil {
		return err
	}
	terminal, err := parseTaskTerminal(id, holder)
	if err != nil || terminal == "" {
		return err
	}
	if _, err = core.TransitionTask(terminal, command); err != nil {
		return err
	}
	return fmt.Errorf("task %s is %s", id, terminal)
}

// publishTaskTerminal records the terminal state on the claim row that the
// transaction holds. It commits with the state write, or rolls back with it.
func publishTaskTerminal(ctx context.Context, tx *sql.Tx, id string, state core.TaskState) error {
	return setClaim(ctx, tx, taskTerminalKey(documentWorkspace(ctx), id), string(state))
}

// terminalGuardedCommand reports the commands applyTaskCommandTx applies
// under the terminal claim: the commands that merge or close a task, and the
// recovery that can close it. Other commands need only the task row lock
// after the operation lock.
func terminalGuardedCommand(command taskops.Command) bool {
	if command.TriageProceed {
		return false
	}
	switch command.Kind {
	case core.TaskMergeConfirm, core.TaskMergeRecover, core.TaskInterventionMerge, core.TaskInterventionReject,
		core.TaskCancel, core.TaskBlueprintClose, core.TaskRecover:
		return true
	}
	return false
}
func (s *Store) CreateTask(ctx context.Context, t core.Task) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateTask")
	return s.CreateTaskWithDependencies(ctx, t, nil)
}
func (s *Store) CreateTaskWithDependencies(ctx context.Context, t core.Task, ids []string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateTaskWithDependencies")
	return s.CreateTaskWithDependenciesAndContext(ctx, t, ids, store.TaskContextInput{})
}
func (s *Store) CreateTaskWithDependenciesAndContext(ctx context.Context, t core.Task, ids []string, attached store.TaskContextInput) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateTaskWithDependenciesAndContext")
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	if t.Workspace != ws {
		return fmt.Errorf("task workspace %q does not match store workspace %q", t.Workspace, ws)
	}
	attached, err = store.NormalizeTaskContextInput(attached)
	if err != nil {
		return err
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	if t.NextStage == "" && (t.State == core.TaskQueued || t.State == core.TaskClaiming) {
		t.NextStage = core.InitialStage(t.Level)
	}
	return s.taskTx(ctx, t.ID, func(tx *sql.Tx) error { return s.createTaskTx(ctx, tx, t, ids, attached, nil) })
}
func (s *Store) createTaskTx(ctx context.Context, tx *sql.Tx, t core.Task, ids []string, attached store.TaskContextInput, pinned map[string]int) error {
	ws := documentWorkspace(ctx)
	if err := store.PrepareTaskPlanState(&t); err != nil {
		return err
	}
	var approver store.Actor
	if t.IntakePlan != nil && t.IntakePlan.Approved {
		var err error
		if approver, err = store.IntakePlanApprover(store.ActorFromContext(ctx)); err != nil {
			return err
		}
	}
	if err := workspaceRowExists(ctx, tx, ws); err != nil {
		return err
	}
	// The named crate's state is read under its claim row, which closing the
	// crate also takes, so a closed crate never gains a task
	// (component-crates invariants 6 and 7; req-crates AC-2.1). Crate state,
	// crate row, and member claim come before the parent row lock and the
	// dependency-edges lock. Claiming the member key discharges any previous
	// visibility witness before overwriting it with this task, so a concurrent
	// crate edit sees every earlier member (component-persistence, SingleStore
	// claimed records).
	consolidated, err := lockIntakeCrateTx(ctx, tx, ws, t)
	if err != nil {
		return err
	}
	if t.ParentTaskID != "" {
		if err := documentParent(ctx, tx, "tasks", t.ParentTaskID); err != nil {
			return err
		}
	}
	if len(ids) > 0 {
		if err := lockDependencyEdgesTx(ctx, tx, ws); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return store.NewTaskDependencyError(id, "empty or duplicate")
		}
		seen[id] = true
		d, err := getTaskRow(ctx, tx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return store.NewTaskDependencyError(id, "not found")
			}
			return err
		}
		if core.TaskTerminal(d.State) {
			return store.NewTaskDependencyError(id, "is not open")
		}
	}
	versions, err := validateTaskContextTx(ctx, tx, ws, attached)
	if err != nil {
		return err
	}
	designVersions := versions.Designs
	if pinned != nil {
		designVersions = pinned
	}
	if err = insertTaskRow(ctx, tx, t); err != nil {
		return err
	}
	if crateID := t.TaskCrateID(); crateID != "" {
		if err := recordCrateMember(ctx, tx, ws, crateID, t.ID, crateMemberJoined); err != nil {
			return err
		}
	}
	if err := store.ValidateRepositoryInstallTask(t); err != nil {
		return err
	}
	if t.RepositoryInstallAttempt > 0 {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM repos WHERE workspace_id=? AND name=?`, ws, t.Repo).Scan(&exists); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO repository_install_tasks(workspace_id,repository_name,attempt,task_id) VALUES(?,?,?,?)`, ws, t.Repo, t.RepositoryInstallAttempt, t.ID); err != nil {
			return err
		}
	}
	if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: "task.created", Payload: store.TaskCreatedPayload(ctx, t), At: t.CreatedAt}); err != nil {
		return err
	}
	if consolidated != nil {
		if err = linkCrateConsolidationTx(ctx, tx, ws, *consolidated, t.ID); err != nil {
			return err
		}
	}
	if err = s.recordIntakePlanStateTx(ctx, tx, t, approver); err != nil {
		return err
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if _, err = activityExec(ctx, tx, ws, `INSERT INTO task_dependencies(workspace_id,task_id,depends_on_task_id) VALUES (?,?,?)`, ws, t.ID, id); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: "task.dependency_added", At: t.CreatedAt, Payload: core.JSONPayload(map[string]string{"task_id": t.ID, "depends_on_task_id": id})}); err != nil {
			return err
		}
	}
	for _, id := range attached.RequirementIDs {
		if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: store.TaskContextRequirementAdded, At: t.CreatedAt, Payload: core.JSONPayload(store.RequirementAttachmentPayload(id, versions.Requirements[id]))}); err != nil {
			return err
		}
	}
	for _, id := range attached.DesignIDs {
		if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: store.TaskContextDesignAdded, At: t.CreatedAt, Payload: core.JSONPayload(map[string]any{"id": id, "version": designVersions[id]})}); err != nil {
			return err
		}
	}
	if t.State == core.TaskQueued {
		_, err = s.enqueueTaskTx(ctx, tx, t.ID, ws)
	}
	return err
}

// recordIntakePlanStateTx appends the intake plan-state move and, for a task
// filed with a plan, plan version 1 and any filer approval, inside the
// creating transaction (component-task-lifecycle invariant 20;
// component-plan-state invariants 2 and 3). A plan filed for approval gets
// its risk order in the same transaction, and a plan the filer approves gets
// none (req-risk-based-review AC-4.7; component-plan-state invariant 9).
func (s *Store) recordIntakePlanStateTx(ctx context.Context, tx *sql.Tx, t core.Task, approver store.Actor) error {
	if err := taskEvent(ctx, tx, store.IntakePlanStateEvent(t)); err != nil {
		return err
	}
	if t.IntakePlan == nil {
		return nil
	}
	spec := store.IntakePlanSpecVersion(t)
	values := specRowValues(ctx, spec)
	if spec.Approved {
		values["approved"], values["approved_at"] = true, spec.ApprovedAt
	}
	if _, err := writeRow(ctx, tx, rowWrite{table: "task_specs", operation: "INSERT", values: values}); err != nil {
		return err
	}
	if err := taskEvent(ctx, tx, store.IntakePlanVersionCreatedEvent(spec)); err != nil {
		return err
	}
	if !spec.Approved {
		if request, ok := store.PlanRiskOrderRequest(t, nil, spec.Version, t.CreatedAt); ok {
			_, _, err := s.createRiskOrderTx(ctx, tx, t, request)
			return err
		}
		return nil
	}
	intervention := store.IntakePlanApproval(t, approver)
	if err := insertInterventionTx(ctx, tx, intervention); err != nil {
		return err
	}
	if err := taskEvent(ctx, tx, store.InterventionEvent(intervention)); err != nil {
		return err
	}
	return taskEvent(ctx, tx, store.IntakePlanApprovedEvent(spec))
}

func insertTaskRow(ctx context.Context, tx *sql.Tx, t core.Task) error {
	// SingleStore has no CHECK constraint, so the writer enforces the plan
	// state value set (component-plan-state invariant 1).
	if !t.PlanState.Valid() {
		return fmt.Errorf("invalid plan_state %q", t.PlanState)
	}
	lockKeys := []string{"task-id:" + t.ID, taskBranchClaimKey(t.Workspace, t.Repo, t.Branch)}
	if t.IntakeKey != "" {
		lockKeys = append(lockKeys, taskIntakeClaimKey(t.Workspace, t.IntakeKey))
	}
	for _, key := range lockKeys {
		if err := lockKey(ctx, tx, key); err != nil {
			return err
		}
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id=?`, t.ID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("task identifier already exists")
	}
	setup, err := json.Marshal(t.SetupContract)
	if err != nil {
		return err
	}
	_, err = writeRow(ctx, tx, rowWrite{table: "tasks", operation: "INSERT", values: map[string]any{
		"supersedes": nullString(t.Supersedes), "superseded_by": nullString(t.SupersededBy), "intake_operator_direction": t.IntakeOperatorDirection,
		"id":                   t.ID,
		"workspace_id":         t.Workspace,
		"source":               t.Source,
		"intake_key":           nullString(t.IntakeKey),
		"title":                t.Title,
		"body":                 t.Body,
		"class":                t.Class,
		"escalation_level":     t.Level,
		"mode":                 t.Mode,
		"hold":                 false, // a task carries no worker reservation (DEC-125(3))
		"spec_approval":        t.SpecApproval,
		"plan_state":           string(t.PlanState),
		"crate_id":             nullString(t.TaskCrateID()),
		"merge_approval":       t.MergeApproval,
		"policy_version":       t.PolicyVersion,
		"setup_name":           t.SetupName,
		"setup_contract":       setup,
		"reviewed_head_sha":    t.ReviewedHeadSHA,
		"approved_head_sha":    t.ApprovedHeadSHA,
		"approval_stale":       t.ApprovalStale,
		"refresh_baseline_sha": t.RefreshBaselineSHA,
		"refresh_head_sha":     t.RefreshHeadSHA,
		"refresh_review_scope": t.RefreshReviewScope,
		"repo_name":            t.Repo,
		"base_branch":          t.BaseBranch,
		"branch":               t.Branch,
		"state":                t.State,
		"gate_kind":            string(t.GateKind),
		"next_stage":           t.NextStage,
		"recovery_stage":       t.RecoveryStage,
		"parent_task_id":       nullString(t.ParentTaskID),
		"origin_spec_version":  t.OriginSpecVersion,
		"origin_sub_id":        t.OriginSubID,
		"created_at":           t.CreatedAt,
	}})
	return err
}
func (s *Store) GetTask(ctx context.Context, id string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTask")
	t, err := getTaskRow(ctx, s.db, id)
	if err != nil {
		return core.Task{}, err
	}
	if err = s.hydrateTaskRelations(ctx, &t); err != nil {
		return core.Task{}, err
	}
	return t, nil
}

// ListTasksForRecovery reads the fields the recovery refusal and the
// plan-revision gate read in one query, decoding them as GetTask does.
func (s *Store) ListTasksForRecovery(ctx context.Context, taskIDs []string) (map[string]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasksForRecovery")
	out := make(map[string]core.Task, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	// Each ID is one bound parameter here, so duplicates collapse before the
	// statement instead of counting against the driver's parameter limit.
	unique := slices.Clone(taskIDs)
	slices.Sort(unique)
	unique = slices.Compact(unique)
	rows, err := documentRows(ctx, s.db, `SELECT id,state,next_stage,recovery_stage,setup_contract,approval_stale,reviewed_head_sha,refresh_head_sha,polish_fast_close_active,polish_fallback_delta,polish_head_sha FROM tasks WHERE workspace_id=? AND id IN (`+taskMapMarks(len(unique))+`)`, append([]any{ws}, taskMapArgs(unique)...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t core.Task
		var setup []byte
		if err = rows.Scan(&t.ID, &t.State, &t.NextStage, &t.RecoveryStage, &setup, &t.ApprovalStale, &t.ReviewedHeadSHA, &t.RefreshHeadSHA, &t.PolishFastCloseActive, &t.PolishFallbackDelta, &t.PolishHeadSHA); err != nil {
			return nil, err
		}
		if len(setup) > 0 {
			if err = json.Unmarshal(setup, &t.SetupContract); err != nil {
				return nil, err
			}
		}
		out[t.ID] = t
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range taskIDs {
		if _, ok := out[id]; !ok {
			return nil, notFound(sql.ErrNoRows, "task %s", id)
		}
	}
	return out, nil
}

func (s *Store) GetTaskByIntakeKey(ctx context.Context, key string) (core.Task, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTaskByIntakeKey")
	t, err := scanTask(documentRow(ctx, s.db, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id=? AND BINARY intake_key=BINARY ?`, documentWorkspace(ctx), key))
	if errors.Is(err, sql.ErrNoRows) {
		return core.Task{}, false, nil
	}
	if err != nil {
		return core.Task{}, false, err
	}
	err = s.hydrateTaskRelations(ctx, &t)
	return t, err == nil, err
}
func (s *Store) hydrateTaskRelations(ctx context.Context, t *core.Task) error {
	closeProjection, exists, closeErr := s.GetPullRequestClose(ctx, t.ID)
	if closeErr != nil {
		return closeErr
	}
	if exists {
		t.PullRequestClose = &closeProjection
		t.PullRequestCloseState = closeProjection.State
	}
	rows, err := documentRows(ctx, s.db, `SELECT d.id,d.title,d.state,d.origin_spec_version,d.origin_sub_id FROM task_dependencies e JOIN tasks d ON d.workspace_id=e.workspace_id AND d.id=e.depends_on_task_id WHERE e.workspace_id=? AND e.task_id=? ORDER BY d.id`, documentWorkspace(ctx), t.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r core.TaskRelation
		if err = rows.Scan(&r.ID, &r.Title, &r.State, &r.OriginSpecVersion, &r.OriginSubID); err != nil {
			rows.Close()
			return err
		}
		t.Dependencies = append(t.Dependencies, r)
		if r.State != core.TaskMerged {
			t.BlockingTaskIDs = append(t.BlockingTaskIDs, r.ID)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = documentRows(ctx, s.db, `SELECT id,title,state,origin_spec_version,origin_sub_id FROM tasks WHERE workspace_id=? AND parent_task_id=? ORDER BY origin_spec_version,origin_sub_id,id`, documentWorkspace(ctx), t.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r core.TaskRelation
		if err = rows.Scan(&r.ID, &r.Title, &r.State, &r.OriginSpecVersion, &r.OriginSubID); err != nil {
			rows.Close()
			return err
		}
		t.Children = append(t.Children, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if t.Assignee.IsCompanion() {
		if err = hydrateCompanionAssignees(ctx, s.db, []*core.Task{t}); err != nil {
			return err
		}
	} else if t.Assignee != nil {
		err = documentRow(ctx, s.db, `SELECT u.email,u.display_name FROM users u JOIN workspace_role_bindings b ON b.user_id=u.id WHERE b.workspace_id=? AND u.id=?`, documentWorkspace(ctx), t.Assignee.UserID).Scan(&t.Assignee.Email, &t.Assignee.DisplayName)
		if errors.Is(err, sql.ErrNoRows) {
			t.Assignee = nil
			err = nil
		}
		if err != nil {
			return err
		}
	}
	// Task reads include the persisted forge projection; forge writers remain sibling-owned.
	var lifecycle core.GitHubLifecycle
	err = documentRow(ctx, s.db, `SELECT task_id,repository,spec_version,source,source_issue_number,issue_number,issue_url,outcome,state,create_state,create_attempts,reconcile_misses,attempts,forge_error_category,last_error,forge_author_class,forge_author_user_id,created_at,updated_at FROM github_lifecycles WHERE workspace_id=? AND task_id=?`, documentWorkspace(ctx), t.ID).Scan(&lifecycle.TaskID, &lifecycle.Repository, &lifecycle.SpecVersion, &lifecycle.Source, &lifecycle.SourceIssueNumber, &lifecycle.IssueNumber, &lifecycle.IssueURL, &lifecycle.Outcome, &lifecycle.State, &lifecycle.CreateState, &lifecycle.CreateAttempts, &lifecycle.ReconcileMisses, &lifecycle.Attempts, &lifecycle.ForgeErrorCategory, &lifecycle.LastError, &lifecycle.ForgeAuthorClass, &lifecycle.ForgeAuthorUserID, &lifecycle.CreatedAt, &lifecycle.UpdatedAt)
	if err == nil {
		t.GitHub = &lifecycle
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// hydrationChunk bounds the IN list of each set-based hydration read. The
// protocol caps a prepared statement at 65,535 placeholders; a list of up to
// this many tasks costs one read per relation, independent of its length.
var hydrationChunk = 10000

// eachIDChunk calls fn once per chunk of ids with the chunk's placeholder
// marks and arguments, so every batched read stays below the placeholder cap.
func eachIDChunk(ids []string, fn func(marks string, args []any) error) error {
	for start := 0; start < len(ids); start += hydrationChunk {
		chunk := ids[start:min(start+hydrationChunk, len(ids))]
		padded := padStrings(chunk)
		args := make([]any, len(padded))
		for i, id := range padded {
			args[i] = id
		}
		if err := fn(paddedPlaceholders(len(chunk)), args); err != nil {
			return err
		}
	}
	return nil
}

// hydrateTaskRelationsBatch fills the relations hydrateTaskRelations reads
// for every listed task with one workspace-scoped read per relation (per
// hydrationChunk tasks), restoring PostgreSQL's set-based list hydration
// (component-persistence; req-task-lifecycle-and-queue REQ-2, REQ-4). Each
// task's fields, slice order, BlockingTaskIDs, removed-binding nil assignee,
// and absent-lifecycle nil GitHub equal the per-task read's.
func (s *Store) hydrateTaskRelationsBatch(ctx context.Context, tasks []core.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	ws := documentWorkspace(ctx)
	ids := make([]string, len(tasks))
	byID := make(map[string]*core.Task, len(tasks))
	assignees := []string{}
	seenAssignee := map[string]bool{}
	for i := range tasks {
		ids[i] = tasks[i].ID
		byID[tasks[i].ID] = &tasks[i]
		if a := tasks[i].Assignee; a != nil && !a.IsCompanion() && !seenAssignee[a.UserID] {
			seenAssignee[a.UserID] = true
			assignees = append(assignees, a.UserID)
		}
	}
	err := eachIDChunk(ids, func(marks string, args []any) error {
		bound := append([]any{ws}, args...)
		rows, err := documentRows(ctx, s.db, `SELECT task_id,payload_json FROM pull_request_closes WHERE workspace_id=? AND task_id IN (`+marks+`)`, bound...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var taskID string
			var raw []byte
			var p core.PullRequestClose
			if err = rows.Scan(&taskID, &raw); err == nil {
				err = json.Unmarshal(raw, &p)
			}
			if err != nil {
				rows.Close()
				return err
			}
			if t := byID[taskID]; t != nil {
				t.PullRequestClose = &p
				t.PullRequestCloseState = p.State
			}
		}
		if err = closeRows(rows); err != nil {
			return err
		}
		rows, err = documentRows(ctx, s.db, `SELECT e.task_id,d.id,d.title,d.state,d.origin_spec_version,d.origin_sub_id FROM task_dependencies e JOIN tasks d ON d.workspace_id=e.workspace_id AND d.id=e.depends_on_task_id WHERE e.workspace_id=? AND e.task_id IN (`+marks+`) ORDER BY e.task_id,d.id`, bound...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var taskID string
			var r core.TaskRelation
			if err = rows.Scan(&taskID, &r.ID, &r.Title, &r.State, &r.OriginSpecVersion, &r.OriginSubID); err != nil {
				rows.Close()
				return err
			}
			if t := byID[taskID]; t != nil {
				t.Dependencies = append(t.Dependencies, r)
				if r.State != core.TaskMerged {
					t.BlockingTaskIDs = append(t.BlockingTaskIDs, r.ID)
				}
			}
		}
		if err = closeRows(rows); err != nil {
			return err
		}
		rows, err = documentRows(ctx, s.db, `SELECT parent_task_id,id,title,state,origin_spec_version,origin_sub_id FROM tasks WHERE workspace_id=? AND parent_task_id IN (`+marks+`) ORDER BY parent_task_id,origin_spec_version,origin_sub_id,id`, bound...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var parentID string
			var r core.TaskRelation
			if err = rows.Scan(&parentID, &r.ID, &r.Title, &r.State, &r.OriginSpecVersion, &r.OriginSubID); err != nil {
				rows.Close()
				return err
			}
			if t := byID[parentID]; t != nil {
				t.Children = append(t.Children, r)
			}
		}
		if err = closeRows(rows); err != nil {
			return err
		}
		// Task reads include the persisted forge projection; forge writers remain sibling-owned.
		rows, err = documentRows(ctx, s.db, `SELECT task_id,repository,spec_version,source,source_issue_number,issue_number,issue_url,outcome,state,create_state,create_attempts,reconcile_misses,attempts,forge_error_category,last_error,forge_author_class,forge_author_user_id,created_at,updated_at FROM github_lifecycles WHERE workspace_id=? AND task_id IN (`+marks+`)`, bound...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var l core.GitHubLifecycle
			if err = rows.Scan(&l.TaskID, &l.Repository, &l.SpecVersion, &l.Source, &l.SourceIssueNumber, &l.IssueNumber, &l.IssueURL, &l.Outcome, &l.State, &l.CreateState, &l.CreateAttempts, &l.ReconcileMisses, &l.Attempts, &l.ForgeErrorCategory, &l.LastError, &l.ForgeAuthorClass, &l.ForgeAuthorUserID, &l.CreatedAt, &l.UpdatedAt); err != nil {
				rows.Close()
				return err
			}
			if t := byID[l.TaskID]; t != nil {
				t.GitHub = &l
			}
		}
		return closeRows(rows)
	})
	if err != nil {
		return err
	}
	// An assignee whose workspace binding is gone reads as no assignee, as in
	// hydrateTaskRelations.
	type profile struct{ email, displayName string }
	profiles := make(map[string]profile, len(assignees))
	err = eachIDChunk(assignees, func(marks string, args []any) error {
		rows, err := documentRows(ctx, s.db, `SELECT u.id,u.email,u.display_name FROM users u JOIN workspace_role_bindings b ON b.user_id=u.id WHERE b.workspace_id=? AND u.id IN (`+marks+`)`, append([]any{ws}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var p profile
			if err = rows.Scan(&id, &p.email, &p.displayName); err != nil {
				rows.Close()
				return err
			}
			profiles[id] = p
		}
		return closeRows(rows)
	})
	if err != nil {
		return err
	}
	companions := make([]*core.Task, 0)
	for i := range tasks {
		if a := tasks[i].Assignee; a.IsCompanion() {
			companions = append(companions, &tasks[i])
		} else if a != nil {
			p, ok := profiles[a.UserID]
			if !ok {
				tasks[i].Assignee = nil
				continue
			}
			a.Email, a.DisplayName = p.email, p.displayName
		}
	}
	return hydrateCompanionAssignees(ctx, s.db, companions)
}

// hydrateCompanionAssignees gives each listed task that is assigned to a
// Companion connection the connection's current name and live read facts:
// its allowed stages, and whether revocation, a missing claim_work, or an
// owner who is not an active operator makes it unavailable
// (component-task-lifecycle invariant 26; component-companions invariants 2,
// 3, and 10). It reads the distinct connections with one workspace-scoped
// read per hydrationChunk IDs. A connection whose row is gone keeps its ID
// and reads as unavailable. A query, scan, decode, or iteration error returns
// the error and leaves no partial result.
func hydrateCompanionAssignees(ctx context.Context, db s2log.Executor, tasks []*core.Task) error {
	ids := []string{}
	seen := map[string]bool{}
	for _, task := range tasks {
		if a := task.Assignee; a.IsCompanion() && !seen[a.CompanionID] {
			seen[a.CompanionID] = true
			ids = append(ids, a.CompanionID)
		}
	}
	found := make(map[string]*core.TaskAssignee, len(ids))
	err := eachIDChunk(ids, func(marks string, args []any) error {
		rows, err := documentRows(ctx, db, `SELECT c.id,c.name,c.capabilities,c.allowed_stages,c.revoked_at IS NOT NULL,COALESCE(u.status,''),COALESCE(b.role,''),b.user_id IS NOT NULL
FROM companion_connections c LEFT JOIN users u ON u.id=c.owner_user_id
LEFT JOIN workspace_role_bindings b ON b.workspace_id=c.workspace_id AND b.user_id=c.owner_user_id
WHERE c.workspace_id=? AND c.id IN (`+marks+`)`, append([]any{documentWorkspace(ctx)}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			row := store.AssigneeRow{CompanionFound: true}
			if err = rows.Scan(&row.CompanionID, &row.Name, &row.Capabilities, &row.AllowedStages, &row.Revoked, &row.OwnerStatus, &row.OwnerRole, &row.OwnerBound); err != nil {
				rows.Close()
				return err
			}
			assignee, decodeErr := row.Assignee()
			if decodeErr != nil {
				rows.Close()
				return decodeErr
			}
			found[row.CompanionID] = assignee
		}
		return closeRows(rows)
	})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if a := task.Assignee; a.IsCompanion() {
			if live, ok := found[a.CompanionID]; ok {
				task.Assignee = live.Clone()
			} else {
				store.CompanionAssigneeFacts(a, store.CompanionConnection{}, false, false)
			}
		}
	}
	return nil
}

// closeRows closes a hydration result set and returns its iteration error.
func closeRows(rows *documentResultSet) error {
	err := rows.Err()
	rows.Close()
	return err
}
func (s *Store) AttachTaskBranch(ctx context.Context, taskID, branch string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AttachTaskBranch")
	branch = strings.TrimSpace(branch)
	if !gitx.LegalBranchName(branch) {
		return core.Task{}, fmt.Errorf("%w", store.ErrInvalidBranch)
	}
	var result core.Task
	// changed is set only by the attempt that writes a new branch; a retried
	// attempt starts over (component-operator-notifications invariant 17).
	changed := false
	err := s.WithTaskSideEffectLock(ctx, taskID, func(ctx context.Context) error {
		task, err := s.GetTask(ctx, taskID)
		if err != nil {
			return err
		}
		if err := s.lockOnTaskSession(ctx, documentWorkspace(ctx), taskID, store.BranchCloseLockKey(task.Repo, branch)); err != nil {
			return err
		}
		return s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
			changed = false
			ws := documentWorkspace(ctx)
			var err error
			result, err = getTaskRow(ctx, tx, taskID)
			if err != nil {
				return err
			}
			var claimed, prOpened bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_orders WHERE workspace_id=? AND task_id=? AND state='claimed'), EXISTS(SELECT 1 FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind='pull_request.opened')`, ws, taskID, ws, taskID).Scan(&claimed, &prOpened); err != nil {
				return err
			}
			// Lock the old and new branch rows in one order so concurrent swaps
			// cannot deadlock; writeRow then releases and claims them (DEC-70,
			// component-persistence Lock and transaction contract).
			keys := []string{taskBranchClaimKey(ws, result.Repo, result.Branch), taskBranchClaimKey(ws, result.Repo, branch)}
			sort.Strings(keys)
			for _, key := range keys {
				if err := lockKey(ctx, tx, key); err != nil {
					return err
				}
			}
			// Exact bytes, as in claimTaskBranch (DEC-70).
			var occupant string
			err = tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE workspace_id=? AND BINARY repo_name=BINARY ? AND BINARY branch=BINARY ? AND state NOT IN ('merged','closed') AND id<>? LIMIT 1`, ws, result.Repo, branch, taskID).Scan(&occupant)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if errors.Is(err, sql.ErrNoRows) {
				occupant = ""
			}
			if err := store.EvaluateTaskBranchAttach(result, branch, claimed, prOpened, occupant); err != nil {
				return err
			}
			if result.Branch == branch {
				return nil
			}
			if err = taskWrite(ctx, tx, taskID, map[string]any{"branch": branch}); err != nil {
				return err
			}
			previous := result.Branch
			result.Branch = branch
			if err := taskEvent(ctx, tx, core.Event{TaskID: taskID, Kind: "task.branch_attached", Payload: core.JSONPayload(map[string]string{"previous": previous, "branch": branch})}); err != nil {
				return err
			}
			changed = true
			return nil
		})
	})
	if err == nil && changed {
		// Attaching the branch the task already uses writes nothing and
		// notes nothing.
		store.NoteMutationCommitted(ctx)
	}
	return result, err
}
func (s *Store) UpdateTaskClassification(ctx context.Context, id, class string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateTaskClassification")
	return s.taskTx(ctx, id, func(tx *sql.Tx) error {
		if _, err := getTaskRow(ctx, tx, id); err != nil {
			return err
		}
		if err := taskWrite(ctx, tx, id, map[string]any{"class": class}); err != nil {
			return err
		}
		return taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "task.classified", Payload: core.JSONPayload(map[string]any{"class": class})})
	})
}

func approvalValues(head string) map[string]any {
	return map[string]any{"reviewed_head_sha": head, "approved_head_sha": head, "approval_stale": false, "refresh_baseline_sha": "", "refresh_head_sha": "", "refresh_review_scope": ""}
}

// gateReturnValues are the task columns of a gate refresh that returns to
// merge_approval at head: the reviewed head moves, and the stale mark, the
// refresh fields, and the approved head are cleared
// (req-review-gates-evidence AC-4.7).
func gateReturnValues(head string) map[string]any {
	return map[string]any{"reviewed_head_sha": head, "approved_head_sha": "", "approval_stale": false, "refresh_baseline_sha": "", "refresh_head_sha": "", "refresh_review_scope": ""}
}
func (s *Store) BindTaskApproval(ctx context.Context, id, head string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "BindTaskApproval")
	head = strings.TrimSpace(head)
	if head == "" {
		return fmt.Errorf("approved head SHA is required")
	}
	return s.taskTx(ctx, id, func(tx *sql.Tx) error {
		t, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if err = taskWrite(ctx, tx, id, approvalValues(head)); err != nil {
			return err
		}
		return taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "approval.bound", Payload: core.JSONPayload(map[string]any{"workspace": t.Workspace, "task_id": id, "approved_head": head})})
	})
}
func (s *Store) MarkTaskApprovalStale(ctx context.Context, id, approved, newHead, scope, reason string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MarkTaskApprovalStale")
	if approved == "" || newHead == "" || approved == newHead {
		return false, fmt.Errorf("distinct approved and new head SHAs are required")
	}
	created := false
	err := s.taskTx(ctx, id, func(tx *sql.Tx) error {
		t, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.ApprovalStale && t.RefreshBaselineSHA == approved && t.RefreshHeadSHA == newHead {
			return nil
		}
		if err = taskWrite(ctx, tx, id, map[string]any{"approved_head_sha": approved, "approval_stale": true, "refresh_baseline_sha": approved, "refresh_head_sha": newHead, "reviewed_head_sha": newHead, "refresh_review_scope": scope}); err != nil {
			return err
		}
		if err = s.supersedeVerificationTx(ctx, tx, id, newHead); err != nil {
			return err
		}
		created = true
		return taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "approval.stale", Payload: core.JSONPayload(map[string]any{"workspace": t.Workspace, "task_id": id, "reason_code": reason, "approved_head": approved, "new_head": newHead, "review_scope": scope})})
	})
	return created, err
}
func (s *Store) AdvanceTaskRefreshHead(ctx context.Context, id, head string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AdvanceTaskRefreshHead")
	head = strings.TrimSpace(head)
	if head == "" {
		return fmt.Errorf("new head SHA is required")
	}
	return s.taskTx(ctx, id, func(tx *sql.Tx) error {
		t, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if !t.ApprovalStale {
			return fmt.Errorf("task %s has no stale approval to refresh", id)
		}
		// The clean-rebase exemption belongs to the recorded head alone
		// (req-review-gates-evidence AC-4.4).
		scope := store.ClearedRefreshExemption(t.RefreshReviewScope)
		if t.RefreshHeadSHA == head && t.RefreshReviewScope == scope {
			return nil
		}
		if err = taskWrite(ctx, tx, id, map[string]any{"refresh_head_sha": head, "reviewed_head_sha": head, "refresh_review_scope": scope}); err != nil {
			return err
		}
		if err = s.supersedeVerificationTx(ctx, tx, id, head); err != nil {
			return err
		}
		return taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "review.refresh_head_advanced", Payload: core.JSONPayload(map[string]any{"workspace": t.Workspace, "task_id": id, "approved_head": t.RefreshBaselineSHA, "prior_head": t.RefreshHeadSHA, "new_head": head, "review_scope": scope})})
	})
}
func (s *Store) SkipTaskRefresh(ctx context.Context, id, head, reason string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "SkipTaskRefresh")
	return s.taskTx(ctx, id, func(tx *sql.Tx) error {
		t, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.SetupContract.VerifyStage {
			return fmt.Errorf("verify-stage tasks cannot skip refresh verification")
		}
		if store.AtMergeApprovalGate(t) {
			// At the merge approval gate the skip moves the reviewed head
			// only (req-review-gates-evidence AC-4.7).
			if !store.GateRefreshSkipDue(t, head) {
				return nil
			}
			if err = taskWrite(ctx, tx, id, gateReturnValues(head)); err != nil {
				return err
			}
			if err = s.supersedeVerificationTx(ctx, tx, id, head); err != nil {
				return err
			}
			return taskEvent(ctx, tx, store.RefreshSkippedEvent(t.Workspace, id, reason, t.ReviewedHeadSHA, head))
		}
		if err = taskWrite(ctx, tx, id, approvalValues(head)); err != nil {
			return err
		}
		return taskEvent(ctx, tx, store.RefreshSkippedEvent(t.Workspace, id, reason, t.ApprovedHeadSHA, head))
	})
}

// taskStatePredicate keeps the original state comparison authoritative. The
// negative form deliberately does not enumerate open states: legacy or future
// nonterminal states must remain open just as they were before preparation.
func (s *Store) taskStatePredicate(column string, states []string, exclude bool) (string, []any) {
	operator := " IN "
	if exclude {
		operator = " NOT IN "
	}
	padded := padStrings(states)
	raw := column + operator + "(" + paddedPlaceholders(len(states)) + ")"
	args := make([]any, 0, 2*len(padded))
	if s.hotReadIndexReady("tasks_workspace_state_created_idx") {
		prefix := strings.TrimSuffix(column, "state")
		hash := prefix + "task_state_key" + operator + "(" + strings.TrimSuffix(strings.Repeat("SHA2(?,256),", len(padded)), ",") + ")"
		raw = hash + " AND " + raw
		for _, state := range padded {
			args = append(args, state)
		}
	}
	for _, state := range padded {
		args = append(args, state)
	}
	return raw, args
}

// Predicates execute before LIMIT/OFFSET. All values remain bound arguments.
func (s *Store) taskPredicate(ctx context.Context, f store.TaskFilter) (string, []any, error) {
	q := "workspace_id=?"
	args := []any{documentWorkspace(ctx)}
	addIn := func(column string, values []string) {
		if len(values) == 0 {
			return
		}
		q += " AND " + column + " IN (" + paddedPlaceholders(len(values)) + ")"
		for _, v := range padStrings(values) {
			args = append(args, v)
		}
	}
	states := make([]string, len(f.States))
	for i, v := range f.States {
		states[i] = string(v)
	}
	if len(states) > 0 {
		predicate, values := s.taskStatePredicate("state", states, false)
		q += " AND " + predicate
		args = append(args, values...)
	}
	addIn("repo_name", f.Repositories)
	// plan_state applies before paging and totals like every other member,
	// reading a NULL left by a pre-migration writer as needed, as taskColumns
	// does (component-http-api invariant 20; DEC-125(5)).
	planStates := make([]string, len(f.PlanStates))
	for i, v := range f.PlanStates {
		planStates[i] = string(v)
	}
	addIn("COALESCE(plan_state,'needed')", planStates)
	// crate applies before paging and totals like every other member, and no
	// delivery read sets it (component-crates invariant 1).
	if f.Crate != "" {
		q += " AND crate_id=?"
		args = append(args, f.Crate)
	}
	if f.NoCrate {
		q += " AND crate_id IS NULL"
	}
	// stale narrows to the tasks the shared comparison finds stale, before
	// paging and totals, behind the same store contract as the other stores.
	if f.Stale {
		ids, err := s.staleTaskIDs(ctx, documentWorkspace(ctx))
		if err != nil {
			return "", nil, err
		}
		if len(ids) == 0 {
			q += " AND 1=0"
		}
		addIn("id", ids)
	}
	// Open selects the inbox's candidates: no merged or closed task and no
	// blueprint anchor (component-http-api, Activity and attention reads).
	if f.Open {
		predicate, values := s.taskStatePredicate("state", []string{string(core.TaskMerged), string(core.TaskClosed)}, true)
		q += " AND " + predicate + " AND NOT EXISTS (SELECT 1 FROM tasks child WHERE child.workspace_id=tasks.workspace_id AND child.parent_task_id=tasks.id)"
		args = append(args, values...)
	}
	// ExcludeBlueprintAnchors drops every task another task names as its
	// parent before LIMIT/OFFSET and in the count, so the Board's page and
	// total share one anchor rule (component-web-task-surfaces invariant 15).
	if f.ExcludeBlueprintAnchors {
		q += " AND NOT EXISTS (SELECT 1 FROM tasks child WHERE child.workspace_id=tasks.workspace_id AND child.parent_task_id=tasks.id)"
	}
	if f.Assignee == "unassigned" {
		q += " AND assignee_user_id IS NULL AND assignee_companion_id IS NULL"
	} else if f.Assignee != "" {
		q += " AND (assignee_user_id=? OR assignee_companion_id=?)"
		args = append(args, f.Assignee, f.Assignee)
	}
	if f.Query != "" {
		q += " AND (LOCATE(LOWER(?),LOWER(title))>0 OR LOCATE(LOWER(?),LOWER(id))>0 OR LOCATE(LOWER(?),LOWER(source))>0 OR LOCATE(LOWER(?),LOWER(branch))>0)"
		for range 4 {
			args = append(args, f.Query)
		}
	}
	// Updated is the stored tasks.last_event_at column, compared directly with
	// no read of events: the store keeps it at the task's newest event time in
	// its own workspace, or created_at before any event, and migration 0060
	// backfilled it. It is the instant activity markers report as LastEventAt
	// (component-web-task-surfaces invariant 6; component-persistence
	// invariant 39). Between partition commits a reader can see the stored
	// mark and the event at different times; they agree once both writes are
	// visible.
	const lastActivity = "tasks.last_event_at"
	if !f.UpdatedFrom.IsZero() {
		q += " AND " + lastActivity + ">=?"
		args = append(args, f.UpdatedFrom)
	}
	if !f.UpdatedTo.IsZero() {
		q += " AND " + lastActivity + "<?"
		args = append(args, f.UpdatedTo)
	}
	if !f.CreatedFrom.IsZero() {
		q += " AND created_at>=?"
		args = append(args, f.CreatedFrom)
	}
	if !f.CreatedTo.IsZero() {
		q += " AND created_at<?"
		args = append(args, f.CreatedTo)
	}
	for _, pair := range []struct {
		ids            []string
		added, removed string
	}{{f.ServesRequirementIDs, store.TaskContextRequirementAdded, store.TaskContextRequirementRemoved}, {f.GoverningDesignIDs, store.TaskContextDesignAdded, store.TaskContextDesignRemoved}} {
		if len(pair.ids) == 0 {
			continue
		}
		q += ` AND EXISTS (SELECT 1 FROM events_columnstore e WHERE e.workspace_id=tasks.workspace_id AND e.event_shard_key=tasks.id AND e.task_id=tasks.id AND e.kind=? AND JSON_EXTRACT_STRING(e.payload_json,'id') IN (` + paddedPlaceholders(len(pair.ids)) + `) AND NOT EXISTS (SELECT 1 FROM events_columnstore later WHERE later.workspace_id=e.workspace_id AND later.event_shard_key=e.event_shard_key AND later.task_id=e.task_id AND (later.at>e.at OR later.at=e.at AND later.id>e.id) AND later.kind IN (?,?) AND JSON_EXTRACT_STRING(later.payload_json,'id')=JSON_EXTRACT_STRING(e.payload_json,'id')))`
		args = append(args, pair.added)
		for _, id := range padStrings(pair.ids) {
			args = append(args, id)
		}
		args = append(args, pair.added, pair.removed)
	}
	return q, args, nil
}

// ListTasks reads every workspace row with its body and frozen policy, for the
// callers that state a whole task: the planner's approved-spec listing, the
// blueprint and requirement detail projections, and the review-policy drift
// pass, which decides enforcement from the frozen policy
// (component-persistence, Metrics and database read accounting).
func (s *Store) ListTasks(ctx context.Context) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasks")
	return s.listTaskRowsSelecting(ctx, taskColumns, store.TaskOperationsQuery{TaskFilter: store.TaskFilter{}})
}

// ListTasksFiltered reads taskListColumns without bodies but retains frozen
// policy for next-action projections (component-web-task-surfaces
// invariant 15).
func (s *Store) ListTasksFiltered(ctx context.Context, f store.TaskFilter) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasksFiltered")
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return s.listTaskRows(ctx, store.TaskOperationsQuery{TaskFilter: f})
}

// ListTasksFilteredWithoutBody is the explicit body-free spelling of
// ListTasksFiltered for callers that state the guarantee, such as the
// attention count (req-operator-next-action AC-2.7).
func (s *Store) ListTasksFilteredWithoutBody(ctx context.Context, f store.TaskFilter) ([]core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTasksFilteredWithoutBody")
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return s.listTaskRows(ctx, store.TaskOperationsQuery{TaskFilter: f})
}
func (s *Store) listTaskRows(ctx context.Context, q store.TaskOperationsQuery) ([]core.Task, error) {
	return s.listTaskRowsSelecting(ctx, taskListColumns, q)
}
func (s *Store) listTaskRowsSelecting(ctx context.Context, columns string, q store.TaskOperationsQuery) ([]core.Task, error) {
	predicate, args, err := s.taskPredicate(ctx, q.TaskFilter)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + columns + ` FROM tasks WHERE ` + predicate + ` ORDER BY created_at DESC,id ASC`
	if q.Limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, q.Limit, q.Offset)
	}
	rows, err := documentRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	out := []core.Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err = s.hydrateTaskRelationsBatch(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListBlueprintPage reads the count of the workspace's tasks with a child, one
// page of them, and the relations of the page's tasks only.
func (s *Store) ListBlueprintPage(ctx context.Context, page store.PageQuery) ([]core.Task, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListBlueprintPage")
	tasks, total, err := readDocumentWindow(ctx, s, page, documentWindow{
		selection: `SELECT ` + taskColumns + ` FROM tasks t`, table: `tasks t`,
		where: ` WHERE t.workspace_id=? AND EXISTS (SELECT 1 FROM tasks child WHERE child.workspace_id=t.workspace_id AND child.parent_task_id=t.id)`,
		order: `t.created_at DESC,t.id`,
		args:  []any{documentWorkspace(ctx)},
	}, func(rows *documentResultSet) (core.Task, error) { return scanTask(rows) })
	if err != nil {
		return nil, 0, err
	}
	if err = s.hydrateTaskRelationsBatch(ctx, tasks); err != nil {
		return nil, 0, err
	}
	return tasks, total, nil
}
func (s *Store) ListTaskPage(ctx context.Context, q store.TaskOperationsQuery) (store.TaskPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskPage")
	if err := q.Validate(); err != nil {
		return store.TaskPage{}, err
	}
	predicate, args, err := s.taskPredicate(ctx, q.TaskFilter)
	if err != nil {
		return store.TaskPage{}, err
	}
	var total int
	if err := documentRow(ctx, s.db, `SELECT COUNT(*) FROM tasks WHERE `+predicate, args...).Scan(&total); err != nil {
		return store.TaskPage{}, err
	}
	tasks, err := s.listTaskRows(ctx, q)
	return store.TaskPage{Tasks: tasks, Total: total}, err
}
func (s *Store) ListTaskOperations(ctx context.Context, q store.TaskOperationsQuery) (store.TaskOperationsPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskOperations")
	page, err := s.ListTaskPage(ctx, q)
	if err != nil {
		return store.TaskOperationsPage{}, err
	}
	out := store.TaskOperationsPage{Tasks: page.Tasks, Total: page.Total, Events: map[string][]core.Event{}, Plans: map[string]core.SpecVersion{}}
	if err = s.taskOperationsDetails(ctx, q, &out); err != nil {
		return store.TaskOperationsPage{}, err
	}
	return out, nil
}

// taskOperationsEventKinds are the event kinds the Tasks projection folds:
// the four context attachments and the audited state command. A page read
// states them, so it never transfers a task's whole timeline
// (component-task-lifecycle, Compact event reads).
var taskOperationsEventKinds = []string{
	store.TaskContextRequirementAdded, store.TaskContextRequirementRemoved,
	store.TaskContextDesignAdded, store.TaskContextDesignRemoved, "task.state_changed",
}

// taskOperationsDetails reads the page's operations events, latest plan
// metadata, and legacy gate markers in three statements, and plan text only
// when the caller asked for it, so the statement count does not grow with the
// page (component-persistence, Metrics and database read accounting).
func (s *Store) taskOperationsDetails(ctx context.Context, q store.TaskOperationsQuery, page *store.TaskOperationsPage) error {
	if len(page.Tasks) == 0 {
		return nil
	}
	ids := make([]string, 0, len(page.Tasks))
	for _, t := range page.Tasks {
		ids = append(ids, t.ID)
	}
	in := paddedPlaceholders(len(ids))
	paddedIDs := padStrings(ids)
	pageArgs := make([]any, 0, len(paddedIDs)+1)
	pageArgs = append(pageArgs, documentWorkspace(ctx))
	for _, id := range paddedIDs {
		pageArgs = append(pageArgs, id)
	}
	eventArgs := make([]any, 0, len(pageArgs)+len(taskOperationsEventKinds))
	eventArgs = append(eventArgs, pageArgs...)
	for _, kind := range taskOperationsEventKinds {
		eventArgs = append(eventArgs, kind)
	}
	rows, err := documentRows(ctx, s.db, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,`+compactEventPayloadColumn+`,at FROM events_columnstore WHERE workspace_id=? AND task_id IN (`+in+`) AND task_id=event_shard_key AND kind IN (?,?,?,?,?) ORDER BY task_id,at,id`, eventArgs...)
	if err != nil {
		return err
	}
	events, err := scanDocumentEvents(rows)
	if err != nil {
		return err
	}
	for _, event := range events {
		page.Events[event.TaskID] = append(page.Events[event.TaskID], event)
	}
	if q.IncludePlanText {
		// The caller stated it reads plan text, so the same single statement
		// carries it for the page's latest versions (component-persistence).
		rows, err := documentRows(ctx, s.db, `SELECT `+specColumns+` FROM (SELECT `+specColumns+`,ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY version DESC) AS rn FROM task_specs WHERE workspace_id=? AND task_id IN (`+in+`)) ranked WHERE rn=1`, pageArgs...)
		if err != nil {
			return err
		}
		if err = s.scanPageSpecs(rows, page, true); err != nil {
			return err
		}
	} else {
		rows, err := documentRows(ctx, s.db, `SELECT task_id,version,approved,created_at,approved_at FROM (SELECT task_id,version,approved,created_at,approved_at,ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY version DESC) AS rn FROM task_specs WHERE workspace_id=? AND task_id IN (`+in+`)) ranked WHERE rn=1`, pageArgs...)
		if err != nil {
			return err
		}
		if err = s.scanPageSpecs(rows, page, false); err != nil {
			return err
		}
	}
	legacy, err := documentRows(ctx, s.db, `SELECT task_id,spec_version FROM legacy_spec_gate_versions WHERE workspace_id=? AND task_id IN (`+in+`)`, pageArgs...)
	if err != nil {
		return err
	}
	defer legacy.Close()
	for legacy.Next() {
		var taskID string
		var version int
		if err = legacy.Scan(&taskID, &version); err != nil {
			return err
		}
		plan, ok := page.Plans[taskID]
		if ok && plan.Version == version {
			plan.LegacyGate = true
			page.Plans[taskID] = plan
		}
	}
	return legacy.Err()
}

// scanPageSpecs reads the page's latest spec versions into the page. A
// metadata-only read states no content, acceptance, decomposition, agent,
// model, review seat count, origin, or base commit, so those fields stay
// empty and the row equals what the other backends return for a list read.
func (s *Store) scanPageSpecs(rows *documentResultSet, page *store.TaskOperationsPage, withText bool) error {
	defer rows.Close()
	for rows.Next() {
		if withText {
			spec, err := scanSpec(rows)
			if err != nil {
				return err
			}
			page.Plans[spec.TaskID] = spec
			continue
		}
		var spec core.SpecVersion
		var approvedAt *time.Time
		if err := rows.Scan(&spec.TaskID, &spec.Version, &spec.Approved, &spec.CreatedAt, &approvedAt); err != nil {
			return err
		}
		if approvedAt != nil {
			spec.ApprovedAt = *approvedAt
		}
		page.Plans[spec.TaskID] = spec
	}
	return rows.Err()
}

func (s *Store) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MaterializeApprovedSpecVersionAtGate")
	var children []core.Task
	var materialized bool
	titleSecrets := store.ReadTaskTitleSecrets(ctx, s)
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		// Dependency additions lock the edges before their task rows.
		if err := lockDependencyEdgesTx(ctx, tx, documentWorkspace(ctx)); err != nil {
			return err
		}
		parentRow, err := lockedTaskRow(ctx, tx, taskID)
		if err != nil {
			return err
		}
		var latestVersion int
		var latestApproved bool
		specErr := tx.QueryRowContext(ctx, `SELECT version, approved FROM task_specs WHERE task_id=? AND workspace_id=? ORDER BY version DESC LIMIT 1`, taskID, documentWorkspace(ctx)).Scan(&latestVersion, &latestApproved)
		if errors.Is(specErr, sql.ErrNoRows) || (specErr == nil && (parentRow.State != core.TaskAwaiting || parentRow.GateKind != core.GateKindPlanApproval || latestVersion != version || !latestApproved)) {
			return nil
		}
		if specErr != nil {
			return specErr
		}
		children, _, err = s.approveAndMaterializeTx(ctx, tx, taskID, version, titleSecrets)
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
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		var err error
		children, _, err = s.approveAndMaterializeTx(ctx, tx, taskID, version, titleSecrets)
		return err
	})
	if err != nil {
		return nil, err
	}
	return store.HydrateMaterializedChildren(children, func(id string) (core.Task, error) { return s.GetTask(ctx, id) })
}

// approveAndMaterializeTx approves a materializing version and creates the
// children it has none of yet, with their dispatch intents, in a transaction
// that holds the task's operation lock. It returns every child of the
// decomposition as the transaction holds it and, in the same order, the IDs of
// those this call created.
func (s *Store) approveAndMaterializeTx(ctx context.Context, tx *sql.Tx, taskID string, version int, titleSecrets store.TaskTitleSecrets) (children []core.Task, created []string, err error) {
	if err := lockDependencyEdgesTx(ctx, tx, documentWorkspace(ctx)); err != nil {
		return nil, nil, err
	}
	parentRow, err := getTaskRow(ctx, tx, taskID)
	if err != nil {
		return nil, nil, notFound(err, "task %s", taskID)
	}
	parent := parentRow
	// A legacy materializing approval waits for the version's open risk
	// order under enforce, as an ordinary approval does
	// (req-risk-based-review AC-4.8).
	if err = planApprovalRiskRefusalTx(ctx, tx, taskID, version); err != nil {
		return nil, nil, err
	}
	var decompositionJSON []byte
	var wasApproved bool
	if err = tx.QueryRowContext(ctx, `SELECT decomposition, approved FROM task_specs
		WHERE task_id=? AND version=? AND workspace_id=?
		  AND version=(SELECT MAX(version) FROM task_specs WHERE task_id=? AND workspace_id=?)
		FOR UPDATE`, taskID, version, documentWorkspace(ctx), taskID, documentWorkspace(ctx)).Scan(&decompositionJSON, &wasApproved); err != nil {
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
		if err = tx.QueryRowContext(ctx, `SELECT default_base FROM repos WHERE workspace_id=? AND name=?`,
			documentWorkspace(ctx), strings.TrimSpace(item.Repo)).Scan(&baseBranch); err != nil {
			return nil, nil, fmt.Errorf("blueprint %s repository %q is not configured in workspace %s", item.ID, item.Repo, documentWorkspace(ctx))
		}
		baseBranches[item.ID] = store.NewTaskBaseBranch(baseBranch)
	}
	childrenBySub := map[string]core.Task{}
	rows, err := tx.QueryContext(ctx, `SELECT id,origin_sub_id FROM tasks
		WHERE workspace_id=? AND parent_task_id=? AND origin_sub_id<>''
		ORDER BY origin_spec_version,created_at,id`, documentWorkspace(ctx), taskID)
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
		childRow, getErr := getTaskRow(ctx, tx, id)
		if getErr != nil {
			return nil, nil, getErr
		}
		childrenBySub[originSubID] = childRow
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
		err = taskEvent(ctx, tx, core.Event{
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
		if err = insertTaskRow(ctx, tx, child); err != nil {
			return nil, nil, fmt.Errorf("materialize %s: %w", item.ID, err)
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: child.ID, Kind: "task.created", Payload: store.TaskCreatedPayload(store.WithTaskTitleRedactions(ctx, titleStats), child), At: createdAt}); err != nil {
			return nil, nil, err
		}
		if err = taskEvent(ctx, tx, store.IntakePlanStateEvent(child)); err != nil {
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
			if _, err = activityExec(ctx, tx, documentWorkspace(ctx), `INSERT INTO task_dependencies
				(workspace_id,task_id,depends_on_task_id) VALUES (?,?,?)
				ON DUPLICATE KEY UPDATE task_id=VALUES(task_id)`, documentWorkspace(ctx), child.ID, dependency.ID); err != nil {
				return nil, nil, fmt.Errorf("materialize dependency %s -> %s: %w", item.ID, dependencySubID, err)
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: child.ID, Kind: "task.dependency_added", At: createdAt,
				Payload: core.JSONPayload(map[string]string{"task_id": child.ID, "depends_on_task_id": dependency.ID})}); err != nil {
				return nil, nil, err
			}
		}
	}
	if !wasApproved {
		if err = approveSpecTx(ctx, tx, taskID, version); err != nil {
			return nil, nil, err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})}); err != nil {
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

// dispatchFailureClaimKey names the claim row that names the dispatch.failed
// event of one queue job. The parts are length-framed, so no other workspace,
// task and job name the same key.
func dispatchFailureClaimKey(ws, taskID, jobID string) string {
	return "dispatch-failure:" + strconv.Itoa(len(ws)) + ":" + ws + ":" + strconv.Itoa(len(taskID)) + ":" + taskID + ":" + jobID
}

// claimedDispatchFailureTx locks the job's failure claim and returns the first
// failure the task's whole history records for the job. The caller already
// holds the task-operation lock, and always takes the two in that order. A
// commit that spans partitions can release the task lock before the
// predecessor's event is visible (see claimKey), so the read runs only after
// the event the claim names is visible. A wait that runs out returns
// store.ErrRetryable and is never read as absence.
func claimedDispatchFailureTx(ctx context.Context, tx *sql.Tx, taskID, jobID string) (store.DispatchFailure, bool, error) {
	ws := documentWorkspace(ctx)
	if _, _, err := awaitClaimedRecord(ctx, tx, dispatchFailureClaimKey(ws, taskID, jobID), ws, taskID); err != nil {
		return store.DispatchFailure{}, false, err
	}
	rows, err := documentRows(ctx, tx, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind=? ORDER BY at,id`, ws, taskID, store.DispatchFailedEventKind)
	if err != nil {
		return store.DispatchFailure{}, false, err
	}
	events, err := scanDocumentEvents(rows)
	if err != nil {
		return store.DispatchFailure{}, false, err
	}
	failure, found := store.FirstDispatchFailure(events, jobID)
	return failure, found, nil
}

// appendDispatchFailureTx appends the job's failure event and names it on the
// claim claimedDispatchFailureTx locked, before any other insert of the
// transaction, so the event and its name commit or roll back together.
func appendDispatchFailureTx(ctx context.Context, tx *sql.Tx, taskID, jobID string, event core.Event) error {
	if err := taskEvent(ctx, tx, event); err != nil {
		return err
	}
	ws := documentWorkspace(ctx)
	appended, err := lastInsertedRecord(ctx, tx, claimedEventsTable, ws, true)
	if err != nil {
		return err
	}
	return recordClaimedRecord(ctx, tx, dispatchFailureClaimKey(ws, taskID, jobID), appended)
}

func (s *Store) GetDispatchFailure(ctx context.Context, taskID, jobID string) (failure store.DispatchFailure, found bool, err error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDispatchFailure")
	err = s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		if _, readErr := getTaskRow(ctx, tx, taskID); readErr != nil {
			return readErr
		}
		var readErr error
		failure, found, readErr = claimedDispatchFailureTx(ctx, tx, taskID, jobID)
		return readErr
	})
	if err != nil {
		return store.DispatchFailure{}, false, err
	}
	return failure, found, nil
}

func (s *Store) RecordDispatchFailure(ctx context.Context, taskID string, failure store.DispatchFailure) (store.DispatchFailure, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordDispatchFailure")
	if err := failure.Validate(); err != nil {
		return store.DispatchFailure{}, err
	}
	recorded := failure
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		if _, err := getTaskRow(ctx, tx, taskID); err != nil {
			return err
		}
		existing, found, err := claimedDispatchFailureTx(ctx, tx, taskID, failure.JobID)
		if err != nil {
			return err
		}
		if found {
			recorded = existing
			return nil
		}
		return appendDispatchFailureTx(ctx, tx, taskID, failure.JobID, failure.Event(taskID))
	})
	if err != nil {
		return store.DispatchFailure{}, err
	}
	return recorded, nil
}

func (s *Store) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApplyTaskCommand")
	if command.Kind == core.TaskStartOver {
		return core.Task{}, fmt.Errorf("task start over requires StartOverTaskCommand")
	}
	if !lease.ValidFor(id) {
		return core.Task{}, fmt.Errorf("task lifecycle mutation requires a valid taskops lease")
	}
	decisions, err := store.PrepareTaskDecisions(ctx, s, id, command.Decisions)
	if err != nil {
		return core.Task{}, err
	}
	var result core.Task
	err = s.taskTx(ctx, id, func(tx *sql.Tx) error {
		if decisions != nil {
			// The plan's claim is still live here: its order completes after the
			// plan version commits.
			order, err := lockedOrderRow(ctx, tx, command.Decisions.WorkOrderID)
			if err != nil {
				return err
			}
			if err = recordSubmittedDecisionsTx(ctx, tx, id, "", decisions, order); err != nil {
				return err
			}
		}
		var applyErr error
		result, applyErr = s.applyTaskCommandTx(ctx, tx, id, command)
		return applyErr
	})
	return result, err
}

// applyTaskCommandTx applies one lifecycle command inside a transaction that
// already holds the task-operation lock (component-task-lifecycle).
func (s *Store) applyTaskCommandTx(ctx context.Context, tx *sql.Tx, id string, command taskops.Command) (core.Task, error) {
	return s.applyTaskCommandClaimedTx(ctx, tx, id, command, false)
}

// applyTaskCommandClaimedTx decides every command from the locked task row.
// Guarded commands take the terminal claim first and publish a terminal
// result on it. Only gate merge passes claimed: it already holds the empty
// claim and the task row lock.
func (s *Store) applyTaskCommandClaimedTx(ctx context.Context, tx *sql.Tx, id string, command taskops.Command, claimed bool) (core.Task, error) {
	var result core.Task
	err := func() error {
		guarded := claimed || terminalGuardedCommand(command)
		if guarded && !claimed {
			if err := claimTaskTerminal(ctx, tx, id, command.Kind); err != nil {
				return err
			}
		}
		// A final failure takes its claim after the task-operation lock and
		// before the task row, as the terminal claim does.
		failed, failureDue, err := store.CommandDispatchFailure(id, command, func(jobID string) (bool, error) {
			_, exists, readErr := claimedDispatchFailureTx(ctx, tx, id, jobID)
			return exists, readErr
		})
		if err != nil {
			return err
		}
		before, err := lockedTaskRow(ctx, tx, id)
		if err != nil {
			return notFound(err, "task %s", id)
		}
		if command.ApprovedPlanVersion > 0 {
			var latestVersion int
			var latestApproved bool
			specErr := tx.QueryRowContext(ctx, `SELECT version, approved FROM task_specs WHERE task_id=? AND workspace_id=? ORDER BY version DESC LIMIT 1`, id, documentWorkspace(ctx)).Scan(&latestVersion, &latestApproved)
			if errors.Is(specErr, sql.ErrNoRows) || (specErr == nil && (before.State != core.TaskAwaiting || before.GateKind != core.GateKindPlanApproval || latestVersion != command.ApprovedPlanVersion || !latestApproved)) {
				taskops.NoteNoOpCommand(ctx)
				result = before
				return nil
			}
			if specErr != nil {
				return specErr
			}
		}
		if command.GateRefresh != nil && !store.GateRefreshDue(before, command.GateRefresh) {
			// Another observer or a competing act moved the gate on first
			// (component-submission-merge invariants 21 and 31).
			taskops.NoteNoOpCommand(ctx)
			result = before
			return nil
		}
		if command, err = store.PrepareTaskCommand(command, core.TaskState(before.State), before.GateKind, before.PlanState); err != nil {
			return err
		}
		state, err := core.TransitionTask(core.TaskState(before.State), command.Kind)
		if err != nil {
			return err
		}
		ready, err := verifyReviewReadyTx(ctx, tx, before)
		if err != nil {
			return err
		}
		if !ready {
			if state == core.TaskApproved || state == core.TaskMerged {
				return fmt.Errorf("verification is required before approval or merge")
			}
			failure, failureErr := polishFailureTx(ctx, tx, before)
			if failureErr != nil {
				return failureErr
			}
			returns := store.ReviewReturnsToVerify(before, failure)
			if command.NextStage == core.StageReview && returns {
				command.NextStage = core.StageVerify
			}
			if command.RecoveryStage == core.StageReview && returns {
				command.RecoveryStage = core.StageVerify
			}
		}
		planMove, err := store.TaskCommandPlanStateMove(id, before.PlanState, command.PlanState)
		if err != nil {
			return err
		}
		if err = store.ValidateTaskCommandPlanVersion(command); err != nil {
			return err
		}
		if command.PlanVersion != nil {
			// The submitted plan version commits with its plan-state move and
			// its risk order (taskops.Command.PlanVersion;
			// req-task-plan-state AC-1.2).
			spec := *command.PlanVersion
			spec.TaskID = id
			if _, err = insertSpecVersionTx(ctx, tx, spec); err != nil {
				return err
			}
		}
		var final *core.TaskApproval
		if command.FinalApproval != nil {
			prepared, prepareErr := store.PrepareFinalTaskApproval(before, command.Kind, *command.FinalApproval, time.Now())
			if prepareErr != nil {
				return prepareErr
			}
			final = &prepared
		}
		var bypass *core.Event
		if command.Bypass != nil {
			event, bypassErr := store.PrepareMergeBypass(before, command.Kind, *command.Bypass, final)
			if bypassErr != nil {
				return bypassErr
			}
			bypass = &event
		}
		kind := core.GateKindFor(state, command.Kind)
		values := map[string]any{"state": state, "gate_kind": string(kind)}
		result = before
		if command.GateRefresh != nil {
			// The stale mark commits with the transition, so no reader sees
			// an unreviewed head still offered at the gate
			// (req-review-gates-evidence AC-4.7).
			result = store.ApplyGateRefreshMark(result, *command.GateRefresh)
			values["approved_head_sha"], values["approval_stale"] = "", true
			values["refresh_baseline_sha"], values["refresh_head_sha"] = command.GateRefresh.Baseline, command.GateRefresh.Head
			values["refresh_review_scope"], values["reviewed_head_sha"] = command.GateRefresh.Scope, command.GateRefresh.Head
		}
		result.State = state
		result.GateKind = kind
		if planMove != nil {
			values["plan_state"] = string(command.PlanState.To)
			result.PlanState = command.PlanState.To
		}
		if command.ProjectStages {
			values["next_stage"] = command.NextStage
			values["recovery_stage"] = command.RecoveryStage
			result.NextStage = command.NextStage
			result.RecoveryStage = command.RecoveryStage
		}
		if err := taskWrite(ctx, tx, id, values); err != nil {
			return err
		}
		if guarded && core.TaskTerminal(state) {
			if err := publishTaskTerminal(ctx, tx, id, state); err != nil {
				return err
			}
		}
		if core.TaskTerminal(state) {
			if err := deleteProposedTaskContextTx(ctx, tx, id); err != nil {
				return err
			}
			actor := store.ActorFromContext(ctx)
			if _, err := cancelTaskWorkOrdersTx(ctx, tx, id, command.Kind, actor.ID, actor.Role, time.Now().UTC()); err != nil {
				return err
			}
		}
		if command.GateRefresh != nil {
			if err := s.supersedeVerificationTx(ctx, tx, id, command.GateRefresh.Head); err != nil {
				return err
			}
			if err := taskEvent(ctx, tx, store.GateRefreshStaleEvent(before.Workspace, id, *command.GateRefresh)); err != nil {
				return err
			}
		}
		// The failure that parks the task precedes its state change
		// (component-durable-queue rule 9).
		if failureDue && command.FailureJobID != "" {
			if err := appendDispatchFailureTx(ctx, tx, id, command.FailureJobID, failed); err != nil {
				return err
			}
		} else if failureDue {
			if err := taskEvent(ctx, tx, failed); err != nil {
				return err
			}
		}
		if err := taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": before.State, "to": state, "command": command.Kind})}); err != nil {
			return err
		}
		if planMove != nil {
			if err := taskEvent(ctx, tx, *planMove); err != nil {
				return err
			}
		}
		if recorded := store.CommandRecordsPlan(command); planMove != nil || recorded {
			if err := s.applyPlanRiskMoveTx(ctx, tx, id, before.PlanState, command.PlanState.Cause, recorded, time.Now().UTC()); err != nil {
				return err
			}
		}
		if final != nil {
			// The approval that completes the count commits with the merge
			// (req-risk-based-review AC-8.7).
			if _, _, err := insertTaskApprovalTx(ctx, tx, *final); err != nil {
				return err
			}
		}
		if bypass != nil {
			// The bypass commits with the completion it explains, once per
			// task and head (component-submission-merge invariant 66).
			if err := taskEvent(ctx, tx, *bypass); err != nil {
				return err
			}
		}
		if command.FailureMessage != "" && command.Kind != core.TaskDispatchFailFinal {
			if err := taskEvent(ctx, tx, store.UnkeyedDispatchFailedEvent(id, command)); err != nil {
				return err
			}
		}
		if err := s.recordDependencyOutcomeTx(ctx, tx, id, state, time.Now().UTC()); err != nil {
			return err
		}
		if command.ProjectStages {
			if err := taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{
				"from_stage": before.NextStage, "next_stage": command.NextStage, "recovery_stage": command.RecoveryStage, "state": state,
			})}); err != nil {
				return err
			}
		}
		if before.ParentTaskID != "" && core.TaskTerminal(state) {
			if _, err := s.closeBlueprintParentTx(ctx, tx, before.ParentTaskID); err != nil {
				return err
			}
		}
		if command.Kind == core.TaskRecover {
			// The recovery holds this task's operation lock, terminal claim
			// and row, so the close reuses them.
			closed, closeErr := s.closeBlueprintParentClaimedTx(ctx, tx, id)
			if closeErr != nil {
				return closeErr
			}
			if closed {
				result.State = core.TaskClosed
			}
		}
		// Decisions are documents, so they come after every task lock.
		if core.TaskTerminal(state) {
			if err := settleTaskDecisionsTx(ctx, tx, id, state, store.ReviewedMerge(before.State, before.GateKind, command.Kind)); err != nil {
				return err
			}
		}
		if result.State == core.TaskQueued {
			_, err := s.enqueueTaskTx(ctx, tx, id, before.Workspace)
			return err
		}
		return nil
	}()
	return result, err
}

// closeBlueprintParentTx closes a queued blueprint parent whose children all
// ended. It takes the parent's operation lock, then its terminal claim, then
// its row. A parent whose claim records a terminal state is left as it is.
func (s *Store) closeBlueprintParentTx(ctx context.Context, tx *sql.Tx, parentID string) (bool, error) {
	if err := s.lockTaskOperation(ctx, tx, documentWorkspace(ctx), parentID); err != nil {
		return false, err
	}
	holder, err := taskTerminalHolder(ctx, tx, parentID)
	if err != nil {
		return false, err
	}
	if terminal, err := parseTaskTerminal(parentID, holder); err != nil || terminal != "" {
		return false, err
	}
	return s.closeBlueprintParentClaimedTx(ctx, tx, parentID)
}

// closeBlueprintParentClaimedTx is closeBlueprintParentTx for a caller that
// holds the parent's operation lock and its terminal claim with an empty
// holder. A close publishes the closed state on the claim.
func (s *Store) closeBlueprintParentClaimedTx(ctx context.Context, tx *sql.Tx, parentID string) (bool, error) {
	var parentState core.TaskState
	if err := documentRow(ctx, tx, `SELECT state FROM tasks
		WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), parentID).Scan(&parentState); err != nil {
		return false, notFound(err, "task %s", parentID)
	}
	closed, err := core.TransitionTask(parentState, core.TaskBlueprintClose)
	if err != nil {
		return false, nil
	}
	var childCount, nonTerminal int
	if err = documentRow(ctx, tx, `SELECT count(*),
		COALESCE(SUM(state NOT IN ('merged','closed')),0)
		FROM tasks WHERE workspace_id=? AND parent_task_id=?`,
		documentWorkspace(ctx), parentID).Scan(&childCount, &nonTerminal); err != nil {
		return false, err
	}
	if childCount == 0 || nonTerminal != 0 {
		return false, nil
	}
	if err = taskWrite(ctx, tx, parentID, map[string]any{"state": closed, "gate_kind": string(core.GateKindFor(closed, core.TaskBlueprintClose))}); err != nil {
		return false, err
	}
	if err = publishTaskTerminal(ctx, tx, parentID, closed); err != nil {
		return false, err
	}
	if err = deleteProposedTaskContextTx(ctx, tx, parentID); err != nil {
		return false, err
	}
	actor := store.ActorFromContext(ctx)
	if _, err = cancelTaskWorkOrdersTx(ctx, tx, parentID, core.TaskBlueprintClose, actor.ID, actor.Role, time.Now().UTC()); err != nil {
		return false, err
	}
	if err = taskEvent(ctx, tx, core.Event{TaskID: parentID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{
		"from": parentState, "to": closed, "command": core.TaskBlueprintClose,
	})}); err != nil {
		return false, err
	}
	if err = taskEvent(ctx, tx, core.Event{TaskID: parentID, Kind: "blueprint.closed", Payload: core.JSONPayload(map[string]any{
		"children": childCount, "terminal_states": []core.TaskState{core.TaskMerged, core.TaskClosed},
	})}); err != nil {
		return false, err
	}
	if err = s.recordDependencyOutcomeTx(ctx, tx, parentID, closed, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, settleTaskDecisionsTx(ctx, tx, parentID, closed, false)
}

func deleteProposedTaskContextTx(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := activityExec(ctx, tx, documentWorkspace(ctx), `DELETE FROM task_context_proposals WHERE workspace_id=? AND task_id=? AND state='proposed'`, documentWorkspace(ctx), id)
	return err
}

func normalizeIntervention(ctx context.Context, i core.Intervention) core.Intervention {
	a := store.ActorFromContext(ctx)
	if i.ActorID == "" {
		i.ActorID = a.ID
	}
	if i.ActorRole == "" {
		i.ActorRole = a.Role
	}
	if i.At.IsZero() {
		i.At = time.Now().UTC()
	}
	return i
}
func insertInterventionTx(ctx context.Context, tx *sql.Tx, i core.Intervention) error {
	if !i.Action.Valid() {
		return fmt.Errorf("invalid intervention action %q", i.Action)
	}
	if _, err := getTaskRow(ctx, tx, i.TaskID); err != nil {
		return err
	}
	if i.JobID != "" {
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), i.JobID).Scan(&id); err != nil || id != i.TaskID {
			return fmt.Errorf("job %s does not belong to task %s", i.JobID, i.TaskID)
		}
	}
	if strings.ContainsRune(i.ActorID, 0) {
		return fmt.Errorf("audit actor contains NUL")
	}
	_, err := writeRow(ctx, tx, rowWrite{table: "interventions", operation: "INSERT", values: map[string]any{"workspace_id": documentWorkspace(ctx), "task_id": i.TaskID, "job_id": nullString(i.JobID), "actor_id": i.ActorID, "actor_role": i.ActorRole, "action": i.Action, "reason_code": i.ReasonCode, "comment": i.Comment, "at": i.At}})
	return err
}
func (s *Store) CreateIntervention(ctx context.Context, i core.Intervention) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateIntervention")
	i = normalizeIntervention(ctx, i)
	return s.taskTx(ctx, i.TaskID, func(tx *sql.Tx) error {
		if err := insertInterventionTx(ctx, tx, i); err != nil {
			return err
		}
		return taskEvent(ctx, tx, core.Event{TaskID: i.TaskID, JobID: i.JobID, Kind: "intervention." + string(i.Action), ActorID: i.ActorID, ActorRole: i.ActorRole, At: i.At, Payload: core.JSONPayload(map[string]any{"reason_code": i.ReasonCode, "comment": i.Comment})})
	})
}
func (s *Store) ListInterventions(ctx context.Context, id string) ([]core.Intervention, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListInterventions")
	rows, err := documentRows(ctx, s.db, `SELECT id,task_id,COALESCE(job_id,''),actor_id,actor_role,action,reason_code,comment,at FROM interventions WHERE workspace_id=? AND task_id=? ORDER BY at,id`, documentWorkspace(ctx), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Intervention{}
	for rows.Next() {
		var i core.Intervention
		if err = rows.Scan(&i.ID, &i.TaskID, &i.JobID, &i.ActorID, &i.ActorRole, &i.Action, &i.ReasonCode, &i.Comment, &i.At); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}
func (s *Store) CancelTaskCommand(ctx context.Context, lease taskops.TaskLease, i core.Intervention) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CancelTaskCommand")
	if !lease.ValidFor(i.TaskID) {
		return core.Task{}, fmt.Errorf("task cancellation requires a valid taskops lease")
	}
	if i.Action != core.InterventionCancel || strings.TrimSpace(i.ReasonCode) == "" {
		return core.Task{}, fmt.Errorf("cancel intervention requires a reason")
	}
	i = normalizeIntervention(ctx, i)
	err := s.taskTx(ctx, i.TaskID, func(tx *sql.Tx) error {
		if err := s.cancelTaskTx(ctx, tx, i, false); err != nil {
			return err
		}
		return settleTaskDecisionsTx(ctx, tx, i.TaskID, core.TaskClosed, false)
	})
	if err != nil {
		return core.Task{}, err
	}
	return s.GetTask(ctx, i.TaskID)
}

// MergeTaskAtGateCommand completes a confirmed forge merge at the
// merge_approval gate in one transaction under the task-operation lock
// (DEC-64(1,7); component-task-lifecycle): approve intervention, approval
// binding, merge.confirmed, then intervention.merge.
func (s *Store) MergeTaskAtGateCommand(ctx context.Context, lease taskops.TaskLease, i core.Intervention, approvedHead string, confirmed core.Event, final *core.TaskApproval) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MergeTaskAtGateCommand")
	if !lease.ValidFor(i.TaskID) {
		return core.Task{}, fmt.Errorf("gate merge requires a valid taskops lease")
	}
	if err := core.ValidateGateMerge(i, approvedHead, confirmed); err != nil {
		return core.Task{}, err
	}
	approvedHead = strings.TrimSpace(approvedHead)
	i = normalizeIntervention(ctx, i)
	err := s.taskTx(ctx, i.TaskID, func(tx *sql.Tx) error {
		// The terminal claim comes before the gate decision and every gate
		// effect, and the merge below reuses it.
		if err := claimTaskTerminal(ctx, tx, i.TaskID, core.TaskInterventionMerge); err != nil {
			return err
		}
		before, err := lockedTaskRow(ctx, tx, i.TaskID)
		if err != nil {
			return err
		}
		if _, err = core.TransitionGateMerge(before.State, before.GateKind); err != nil {
			return err
		}
		if err = insertInterventionTx(ctx, tx, i); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: i.TaskID, JobID: i.JobID, Kind: "intervention." + string(i.Action), ActorID: i.ActorID, ActorRole: i.ActorRole, At: i.At, Payload: core.JSONPayload(map[string]any{"reason_code": i.ReasonCode, "comment": i.Comment})}); err != nil {
			return err
		}
		if err = taskWrite(ctx, tx, i.TaskID, approvalValues(approvedHead)); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: i.TaskID, Kind: "approval.bound", Payload: core.JSONPayload(map[string]any{"workspace": before.Workspace, "task_id": i.TaskID, "approved_head": approvedHead})}); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, confirmed); err != nil {
			return err
		}
		_, err = s.applyTaskCommandClaimedTx(ctx, tx, i.TaskID, taskops.Command{Kind: core.TaskInterventionMerge, FinalApproval: final}, true)
		return err
	})
	if err != nil {
		return core.Task{}, err
	}
	return s.GetTask(ctx, i.TaskID)
}

// cancelTaskTx closes the task. Unless claimed reports that the caller holds
// the task's terminal claim with an empty holder and the task row lock, it
// takes the claim and refuses a task whose claim records a terminal state
// with store.ErrTaskTerminal. It publishes the closed state on the claim.
func (s *Store) cancelTaskTx(ctx context.Context, tx *sql.Tx, i core.Intervention, claimed bool) error {
	if !claimed {
		holder, err := taskTerminalHolder(ctx, tx, i.TaskID)
		if err != nil {
			return err
		}
		terminal, err := parseTaskTerminal(i.TaskID, holder)
		if err != nil {
			return err
		}
		if terminal != "" {
			return store.ErrTaskTerminal
		}
	}
	before, err := lockedTaskRow(ctx, tx, i.TaskID)
	if err != nil {
		return err
	}
	if core.TaskTerminal(before.State) {
		return store.ErrTaskTerminal
	}
	state, err := core.TransitionTask(before.State, core.TaskCancel)
	if err != nil {
		return err
	}
	if err = insertInterventionTx(ctx, tx, i); err != nil {
		return err
	}
	event := func(kind string, payload any, job string) error {
		return taskEvent(ctx, tx, core.Event{TaskID: i.TaskID, JobID: job, Kind: kind, ActorID: i.ActorID, ActorRole: i.ActorRole, Payload: core.JSONPayload(payload), At: i.At})
	}
	if err = event("intervention.cancel", map[string]any{"reason_code": i.ReasonCode, "comment": i.Comment}, i.JobID); err != nil {
		return err
	}
	cancelled, err := cancelTaskWorkOrdersTx(ctx, tx, i.TaskID, core.TaskCancel, i.ActorID, i.ActorRole, i.At)
	if err != nil {
		return err
	}
	if err = taskWrite(ctx, tx, i.TaskID, map[string]any{"state": state, "gate_kind": string(core.GateKindFor(core.TaskState(state), core.TaskCancel)), "next_stage": "", "recovery_stage": ""}); err != nil {
		return err
	}
	if err = publishTaskTerminal(ctx, tx, i.TaskID, state); err != nil {
		return err
	}
	if err = deleteProposedTaskContextTx(ctx, tx, i.TaskID); err != nil {
		return err
	}
	if err = event("task.state_changed", map[string]any{"from": before.State, "to": state, "command": core.TaskCancel}, ""); err != nil {
		return err
	}
	if err = event("task.cancelled", map[string]any{"actor": i.ActorID, "reason": i.ReasonCode, "comment": i.Comment, "from": before.State, "cancelled_work_orders": cancelled}, ""); err != nil {
		return err
	}
	return s.recordDependencyOutcomeTx(ctx, tx, i.TaskID, state, i.At)
}

// cancelTaskWorkOrdersTx is the terminal sweep: every order of the task that
// is not completed or cancelled moves to cancelled under order.cancel, loses its
// claim, has retry suppressed, fails its job, and records one
// work_order.cancelled event. Cancellation and every other edge into merged or
// closed share it (component-task-lifecycle "Terminal retirement of work
// orders"; req-task-lifecycle-and-queue AC-8.1).
func cancelTaskWorkOrdersTx(ctx context.Context, tx *sql.Tx, taskID string, taskCommand core.TaskCommand, actorID string, actorRole core.ActorRole, at time.Time) ([]string, error) {
	ids, _, err := cancelWorkOrdersTx(ctx, tx, taskID, 0, "", core.TaskTerminalSuppressionReason, func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage {
		return store.TerminalSweepPayload(id, attemptID, sessionID, from, taskCommand)
	}, actorID, actorRole, at)
	return ids, err
}

// cancelWorkOrdersTx retires the task's unfinished orders. reviewRound zero
// selects every order (the terminal sweep); a positive round selects that
// review round's unfinished seats except keepID (a fail-fast settlement). It
// returns the cancelled ids and their review seats.
func cancelWorkOrdersTx(ctx context.Context, tx *sql.Tx, taskID string, reviewRound int, keepID, reason string, payload func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage, actorID string, actorRole core.ActorRole, at time.Time) ([]string, []int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,job_id,state,attempt_id,session_id,review_seat FROM work_orders WHERE workspace_id=? AND task_id=? AND state NOT IN ('completed','cancelled')
		AND (?=0 OR (stage='review' AND review_round=? AND id<>?)) ORDER BY id FOR UPDATE`, documentWorkspace(ctx), taskID, reviewRound, reviewRound, keepID)
	if err != nil {
		return nil, nil, err
	}
	type cancelledOrder struct {
		id, job, attempt, session string
		state                     core.WorkOrderState
		seat                      int
	}
	var orders []cancelledOrder
	for rows.Next() {
		var o cancelledOrder
		if err = rows.Scan(&o.id, &o.job, &o.state, &o.attempt, &o.session, &o.seat); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if _, err = core.TransitionWorkOrder(o.state, core.WorkOrderCmdCancel); err != nil {
			rows.Close()
			return nil, nil, err
		}
		orders = append(orders, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	cancelled, seats := []string{}, []int{}
	for _, o := range orders {
		v := map[string]any{"state": core.WorkOrderCancelled, "attempt_id": "", "updated_at": at,
			"retry_suppressed": true, "retry_suppression_reason": reason, "next_retry_at": nil}
		if o.state == core.WorkOrderClaimed {
			v["last_attempt_outcome"] = core.WorkOrderOutcomeCancelled
		}
		if o.attempt != "" {
			v["last_attempt_id"] = o.attempt
			for _, key := range []string{"claimant_id", "session_id", "client_token_hash", "agent", "model", "worker_id", "model_enforcement"} {
				v[key] = ""
			}
			for _, key := range []string{"lease_expires_at", "execution_started_at", "execution_deadline"} {
				v[key] = nil
			}
		}
		result, writeErr := writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: v, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": o.id, "state": o.state}})
		if writeErr != nil {
			return nil, nil, writeErr
		}
		if affected, affectedErr := result.RowsAffected(); affectedErr != nil || affected != 1 {
			return nil, nil, fmt.Errorf("work order %s changed during retirement", o.id)
		}
		if _, err = activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE jobs SET state='failed',ended_at=?,updated_at=? WHERE workspace_id=? AND task_id=? AND id=? AND state<>'done'`, at, at, documentWorkspace(ctx), taskID, o.job); err != nil {
			return nil, nil, err
		}
		cancelled, seats = append(cancelled, o.id), append(seats, o.seat)
		if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: o.job, Kind: "work_order.cancelled", ActorID: actorID, ActorRole: actorRole, Payload: payload(o.id, o.attempt, o.session, o.state), At: at}); err != nil {
			return nil, nil, err
		}
	}
	return cancelled, seats, nil
}

func (s *Store) EnsureTaskEnqueued(ctx context.Context, id string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "EnsureTaskEnqueued")
	return s.taskTx(ctx, id, func(tx *sql.Tx) error {
		t, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.State != core.TaskQueued {
			return fmt.Errorf("task %s is not queued", id)
		}
		// A task held by a mint-blocking order waits for its claim or the order
		// clock; a task redispatch cannot move it, so the operator is pointed at
		// the order. Prefer the newest stored same-stage claim when several
		// historical claims exist (component-durable-queue; DEC-62). The held
		// order is never a risk order, which holds no stage (component-work-orders
		// invariants 2 and 62).
		var holding string
		err = tx.QueryRowContext(ctx, `SELECT wo.id FROM tasks t JOIN work_orders wo ON wo.workspace_id=t.workspace_id AND wo.task_id=t.id WHERE t.workspace_id=? AND t.id=? AND ((wo.stage=t.next_stage AND wo.stage<>'review' AND wo.state='claimed') OR (`+blockingOrderSQL("t")+` AND wo.stage<>'risk' AND wo.state IN ('queued','claimed','stale','timed_out'))) ORDER BY CASE WHEN wo.stage=t.next_stage AND wo.state='claimed' THEN 0 ELSE 1 END, wo.created_at DESC, wo.id DESC LIMIT 1`, t.Workspace, id).Scan(&holding)
		if err == nil {
			return fmt.Errorf("%w: task %s waits on work order %s", store.ErrTaskHeldByWorkOrder, id, holding)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		inserted, err := s.enqueueTaskTx(ctx, tx, id, t.Workspace)
		if err != nil || !inserted {
			return err
		}
		return taskEvent(ctx, tx, core.Event{TaskID: id, Kind: "dispatch.reconciled", Payload: core.JSONPayload(map[string]string{"reason": "missing durable queue job"})})
	})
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
	err := s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
		before, err := getTaskRow(ctx, tx, request.TaskID)
		if err != nil {
			return err
		}

		var latestPayload []byte
		events := []core.Event{}
		if err = tx.QueryRowContext(ctx, `SELECT payload_json FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind='task.state_changed' ORDER BY at DESC,id DESC LIMIT 1`, documentWorkspace(ctx), request.TaskID).Scan(&latestPayload); err != nil {
			return err
		}
		events = append(events, core.Event{Kind: "task.state_changed", Payload: latestPayload})
		if !store.AtMergeGate(before, events) {
			return store.NotAtMergeGateError(before)
		}
		if request.JobID != "" {
			job, jobErr := scanJob(documentRow(ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), request.JobID))
			if jobErr != nil || job.TaskID != request.TaskID || core.Stage(job.Stage) != core.StageReview {
				return fmt.Errorf("review job %s does not belong to task %s", request.JobID, request.TaskID)
			}
		}
		count, window, err := bounceCountsTx(ctx, tx, request.TaskID)
		if err != nil {
			return err
		}
		plan := store.PlanChangesRequested(store.ChangesRequestedInput{
			TaskID: request.TaskID, JobID: request.JobID, ActorID: actor.ID, ActorRole: actor.Role,
			ReasonCode: store.UserRequestChangesReason, Feedback: request.Feedback, Source: store.UserRequestChangesSource,
			Count: count + 1, Window: window + 1, MaxBounces: request.MaxBounces, ReviewPolicy: store.FrozenReviewPolicySummaryFor(before.SetupContract),
			Requeue: core.TaskInterventionRedirect, EnforceLimit: true,
		})
		result, err = s.applyChangesRequestedTx(ctx, tx, before, actor, plan)
		return err
	})
	return result, err
}

// applyChangesRequestedTx writes a person's request for changes: the
// intervention, its events, the transition that the plan chose, and the queue
// job, all in the caller's transaction.
func (s *Store) applyChangesRequestedTx(ctx context.Context, tx *sql.Tx, before core.Task, actor core.Actor, plan store.ChangesRequestedPlan) (core.Task, error) {
	state, err := core.TransitionTask(before.State, plan.Command)
	if err != nil {
		return core.Task{}, err
	}
	if err = insertInterventionTx(ctx, tx, plan.Intervention); err != nil {
		return core.Task{}, err
	}
	for _, event := range plan.Events {
		if err = taskEvent(ctx, tx, event); err != nil {
			return core.Task{}, err
		}
	}
	if err = taskWrite(ctx, tx, before.ID, map[string]any{"state": state, "gate_kind": string(core.GateKindFor(state, plan.Command)), "next_stage": plan.NextStage, "recovery_stage": plan.Recovery}); err != nil {
		return core.Task{}, err
	}
	result := before
	result.State, result.GateKind = state, core.GateKindFor(state, plan.Command)
	result.NextStage, result.RecoveryStage = plan.NextStage, plan.Recovery
	if err = taskEvent(ctx, tx, core.Event{TaskID: before.ID, Kind: "task.state_changed", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"from": before.State, "to": state, "command": plan.Command})}); err != nil {
		return core.Task{}, err
	}
	if err = taskEvent(ctx, tx, core.Event{TaskID: before.ID, Kind: "pipeline.transition_decided", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"from_stage": before.NextStage, "next_stage": plan.NextStage, "recovery_stage": plan.Recovery, "state": state})}); err != nil {
		return core.Task{}, err
	}
	if _, err = s.enqueueTaskTx(ctx, tx, before.ID, before.Workspace); err != nil {
		return core.Task{}, err
	}
	return result, nil
}

// ChangeTaskPolicyCommand commits the operator's frozen-policy exception in one
// task transaction, matching the memory and PostgreSQL backends (DEC-47,
// DEC-43; component-task-lifecycle, component-persistence).
func (s *Store) ChangeTaskPolicyCommand(ctx context.Context, lease taskops.TaskLease, raw store.SetupChangeRequest) (store.SetupChangeResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ChangeTaskPolicyCommand")
	var result store.SetupChangeResult
	r, validationErr := store.PrepareSetupChangeRequest(raw)
	r.PolicyActor = store.ActorFromContext(ctx)
	if !lease.ValidForCommand(r.TaskID, taskops.SetupChangeCommand) {
		return result, fmt.Errorf("taskops lease does not authorize policy change for task %s", r.TaskID)
	}
	if validationErr != nil {
		return result, validationErr
	}
	err := s.taskTx(ctx, r.TaskID, func(tx *sql.Tx) error {
		ws := documentWorkspace(ctx)
		if err := lockKey(ctx, tx, "task-setup-request:"+r.RequestID); err != nil {
			return err
		}
		identity := core.JSONPayload(store.SetupChangeIdentity(r))
		var sw string
		var priorRequest, priorResult []byte
		err := tx.QueryRowContext(ctx, `SELECT workspace_id,request_json,result_json FROM task_setup_changes WHERE request_id=?`, r.RequestID).Scan(&sw, &priorRequest, &priorResult)
		if err == nil {
			if sw != ws || !equalJSON(identity, priorRequest) {
				return fmt.Errorf("%w: request_id was already used for different inputs", store.ErrSetupChangeConflict)
			}
			return json.Unmarshal(priorResult, &result)
		}
		if err != sql.ErrNoRows {
			return err
		}
		var t core.Task
		if r.Policy.PlanState != nil {
			t, err = lockedTaskRow(ctx, tx, r.TaskID)
		} else {
			t, err = getTaskRow(ctx, tx, r.TaskID)
		}
		if err != nil {
			return err
		}
		if core.TaskTerminal(t.State) {
			return fmt.Errorf("%w: terminal task cannot change policy", store.ErrSetupChangeConflict)
		}
		if r.Policy.PlanState != nil {
			result, err = s.changeTaskPlanStateTx(ctx, tx, t, r, identity)
			return err
		}
		orders, err := s.listOrders(ctx, tx, []string{t.ID})
		if err != nil {
			return err
		}
		byID := map[string]core.WorkOrder{}
		// A change holding only later_round_review is not refused while an
		// order is claimed or a review verdict is submitted
		// (feature-delta-review-rounds DR-6).
		excludeExecuting := !r.Policy.OnlyLaterRoundReview()
		for _, o := range orders {
			byID[o.ID] = o
			if !excludeExecuting {
				continue
			}
			// A claimed risk order stands beside the stage and blocks nothing
			// (component-task-lifecycle invariant 45).
			if o.State == core.WorkOrderClaimed && o.Stage != core.StageRisk {
				return fmt.Errorf("%w: task has a claimed attempt", store.ErrSetupChangeConflict)
			}
			if o.Stage == core.StageReview && o.State == core.WorkOrderSubmitted {
				return fmt.Errorf("%w: task has an in-flight review verdict", store.ErrSetupChangeConflict)
			}
		}
		seatInputs, err := policyHandoffSeatInputsTx(ctx, tx, t)
		if err != nil {
			return err
		}
		r, err = store.PlanTaskPolicyChange(t, orders, r, seatInputs)
		if err != nil {
			return err
		}
		for _, d := range r.WorkOrderUpdates {
			o, ok := byID[d.ID]
			if !ok || o.State != core.WorkOrderQueued || o.SessionID != "" || o.WorkerID != "" {
				return fmt.Errorf("%w: work order %s is not an unclaimed queued order", store.ErrSetupChangeConflict, d.ID)
			}
		}
		for _, id := range r.SupersedeWorkOrderIDs {
			o, ok := byID[id]
			if !ok || !store.PolicyHandoffSupersessionAllowed(o, t.NextStage) {
				return fmt.Errorf("%w: superseded work order %s is invalid", store.ErrSetupChangeConflict, id)
			}
		}
		fromStage := t.NextStage
		prior := t.SetupContract
		// The frozen policy changes; the task's legacy setup_name is left as is.
		if err = taskWrite(ctx, tx, t.ID, map[string]any{"next_stage": r.NextStage, "setup_contract": core.JSONPayload(r.Setup)}); err != nil {
			return err
		}
		t.NextStage, t.SetupContract = r.NextStage, r.Setup
		result = store.SetupChangeResult{RequestID: r.RequestID, Task: t, ReviewTransition: r.ReviewTransition, UpdatedWorkOrders: []string{}, CreatedWorkOrders: []string{}, RetainedWorkOrders: []string{}, SupersededWorkOrders: append([]string{}, r.SupersedeWorkOrderIDs...)}
		now := time.Now().UTC()
		actor := store.ActorFromContext(ctx)
		if fromStage != t.NextStage {
			if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: "pipeline.transition_decided", ActorID: actor.ID, ActorRole: actor.Role, At: now, Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": t.NextStage, "recovery_stage": t.RecoveryStage, "state": t.State})}); err != nil {
				return err
			}
		}
		for _, d := range r.WorkOrderUpdates {
			o := byID[d.ID]
			o.RequiredModel = d.RequiredModel
			o.RequiredHarness = d.RequiredHarness
			o.RequiredEffort = d.RequiredEffort
			o.RequiredHarnessConfig = d.RequiredHarnessConfig
			o.ExecutionTimeoutText = d.ExecutionTimeoutText
			o.LastAttemptOutcome = ""
			o.LastFailureMessage = ""
			o.LastFailureDetail = ""
			o.LastFailureExitStatus = nil
			o.LastFailureAt = time.Time{}
			o.AutomaticRetryCount = 0
			o.NextRetryAt = time.Time{}
			o.RetrySuppressed = false
			o.RetrySuppressionReason = ""
			// A rerouted order keeps its stored queue entry and deadline (DEC-207).
			o.RedispatchCount++
			o.UpdatedAt = now
			if err = orderWrite(ctx, tx, o); err != nil {
				return err
			}
			result.UpdatedWorkOrders = append(result.UpdatedWorkOrders, d.ID)
			if d.Stage == core.StageReview {
				if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, JobID: d.JobID, Kind: "review.seat.setup_rebuilt", At: now, Payload: core.JSONPayload(map[string]any{"workspace_id": ws, "request_id": r.RequestID, "review_round": d.ReviewRound, "review_seat": d.ReviewSeat, "work_order_id": d.ID, "outcome": "rebuilt_future_work", "previous_setup": prior, "new_setup": r.Setup})}); err != nil {
					return err
				}
			}
		}
		for _, id := range r.SupersedeWorkOrderIDs {
			o, ok := byID[id]
			if !ok {
				return fmt.Errorf("work order %s: %w", id, store.ErrNotFound)
			}
			old := o.State
			values := map[string]any{"review_superseded": o.Stage == core.StageReview, "updated_at": now}
			if command, eventKind, ok := store.PolicyHandoffRetireCommand(o); ok {
				next, err := core.TransitionWorkOrder(old, command)
				if err != nil {
					return err
				}
				o.State = next
				values["state"] = next
				if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, JobID: o.JobID, Kind: eventKind, At: now, Payload: core.JSONPayload(map[string]any{"id": id, "state": next, "from": old, "command": command})}); err != nil {
					return err
				}
				if _, err = writeRow(ctx, tx, rowWrite{table: "jobs", operation: "UPDATE", values: map[string]any{"state": core.JobFailed, "ended_at": now, "updated_at": now}, where: map[string]any{"workspace_id": ws, "id": o.JobID}}); err != nil {
					return err
				}
			}
			if _, err = writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: values, where: map[string]any{"workspace_id": ws, "id": id}}); err != nil {
				return err
			}
			if o.Stage != core.StageReview {
				continue
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, JobID: o.JobID, Kind: "review.seat.setup_superseded", At: now, Payload: core.JSONPayload(map[string]any{"workspace_id": ws, "request_id": r.RequestID, "work_order_id": id, "prior_state": old, "resulting_state": o.State, "outcome": "historical_only", "previous_setup": prior, "new_setup": r.Setup})}); err != nil {
				return err
			}
		}
		for i, j := range r.NewJobs {
			o := orderDefaults(r.NewWorkOrders[i])
			o.State = core.WorkOrderQueued
			if j.TaskID != t.ID || o.TaskID != t.ID || o.JobID != j.ID || o.Stage != j.Stage {
				return fmt.Errorf("invalid policy-change handoff member %d", i)
			}
			if err = insertJobRow(ctx, tx, j); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, JobID: j.ID, Kind: "job.created", Payload: core.JSONPayload(j), At: now}); err != nil {
				return err
			}
			if err = s.insertOrderTx(ctx, tx, o, false); err != nil {
				return err
			}
			result.CreatedWorkOrders = append(result.CreatedWorkOrders, o.ID)
			if o.Stage != core.StageReview {
				continue
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, JobID: j.ID, Kind: "review.seat.setup_rebuilt", At: now, Payload: core.JSONPayload(map[string]any{"workspace_id": ws, "request_id": r.RequestID, "review_round": o.ReviewRound, "review_seat": o.ReviewSeat, "work_order_id": o.ID, "outcome": "created_under_new_setup", "previous_setup": prior, "new_setup": r.Setup})}); err != nil {
				return err
			}
		}
		if r.ReviewRoundSeats != nil {
			// The handoff round's record and its single round-created event commit
			// with its orders (feature-review-seat-minimum RS-2).
			if err = insertReviewRoundSeatsTx(ctx, tx, r.ReviewRoundSeats.Record(t.ID, r.ResultingReviewRound, now)); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: "review.round_created", At: now, Payload: core.JSONPayload(store.ReviewRoundCreatedPayload(r.ResultingReviewRound, *r.ReviewRoundSeats, r.NewWorkOrders))}); err != nil {
				return err
			}
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: t.ID, Kind: "task.setup.changed", At: now, Payload: core.JSONPayload(map[string]any{"workspace_id": ws, "task_id": t.ID, "actor": actor.ID, "request_id": r.RequestID, "reason": r.Reason, "previous_setup": prior, "new_setup": r.Setup, "lifecycle_boundary": "future_work", "stage": t.NextStage, "updated_work_order_ids": result.UpdatedWorkOrders, "review_transition": map[string]any{"kind": r.ReviewTransition, "prior_round": r.PriorReviewRound, "resulting_round": r.ResultingReviewRound, "retained_work_order_ids": result.RetainedWorkOrders, "superseded_work_order_ids": result.SupersededWorkOrders, "created_work_order_ids": result.CreatedWorkOrders}})}); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO task_setup_changes(workspace_id,request_id,task_id,request_json,result_json,actor_id,created_at) VALUES(?,?,?,?,?,?,?)`, ws, r.RequestID, t.ID, identity, core.JSONPayload(result), actor.ID, now)
		return err
	})
	return result, err
}

// ListCheckStatusEvents reads only the check-status event kinds of the
// requested tasks in one query (component-submission-merge, Check status).
func (s *Store) ListCheckStatusEvents(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCheckStatusEvents")
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	args := append([]any{ws}, taskMapArgs(taskIDs)...)
	args = append(args, taskMapArgs(store.CheckStatusEventKinds)...)
	rows, err := documentRows(ctx, s.db, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at FROM events_columnstore
WHERE workspace_id=? AND event_shard_key=task_id AND task_id IN (`+taskMapMarks(len(taskIDs))+`) AND kind IN (`+taskMapMarks(len(store.CheckStatusEventKinds))+`)
ORDER BY task_id,at,id`, args...)
	if err != nil {
		return nil, err
	}
	events, err := scanDocumentEvents(rows)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		out[event.TaskID] = append(out[event.TaskID], event)
	}
	return out, nil
}

// RecordCheckStatusDeadline records the deadline and its event in one
// transaction under the task operation lock unless the head already holds one
// (req-review-gates-evidence AC-1.5).
func (s *Store) RecordCheckStatusDeadline(ctx context.Context, id, head string, deadline time.Time, event core.Event) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordCheckStatusDeadline")
	head = strings.TrimSpace(head)
	if head == "" {
		return false, store.ErrCheckStatusHeadRequired
	}
	recorded := false
	err := s.taskTx(ctx, id, func(tx *sql.Tx) error {
		task, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if task.CheckStatusDeadline != nil && task.CheckStatusDeadlineHead == head {
			return nil
		}
		if err = taskWrite(ctx, tx, id, map[string]any{"check_status_deadline": deadline.UTC(), "check_status_deadline_head": head}); err != nil {
			return err
		}
		recorded = true
		event.TaskID = id
		return taskEvent(ctx, tx, event)
	})
	if err != nil {
		return false, err
	}
	return recorded, nil
}

// ClearCheckStatusDeadline clears the deadline and keeps its head.
func (s *Store) ClearCheckStatusDeadline(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClearCheckStatusDeadline")
	cleared := false
	err := s.taskTx(ctx, id, func(tx *sql.Tx) error {
		task, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if task.CheckStatusDeadline == nil {
			return nil
		}
		if err = taskWrite(ctx, tx, id, map[string]any{"check_status_deadline": nil}); err != nil {
			return err
		}
		cleared = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return cleared, nil
}

// EnqueueCheckStatusRetry enqueues the dispatch_task job of an approved task
// with the merge gate off (component-submission-merge invariant 60).
func (s *Store) EnqueueCheckStatusRetry(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "EnqueueCheckStatusRetry")
	inserted := false
	err := s.taskTx(ctx, id, func(tx *sql.Tx) error {
		task, err := getTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if task.State != core.TaskApproved || task.MergeApproval {
			return nil
		}
		inserted, err = s.enqueueTaskTx(ctx, tx, id, task.Workspace)
		return err
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}
