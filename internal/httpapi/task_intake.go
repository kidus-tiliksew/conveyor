package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type taskCreateResult struct {
	Task    core.Task
	Created bool
}

type taskCreateError struct {
	Status  int
	Code    string
	Message string
	// keyConflict marks the 409 of an idempotency key that already holds
	// another input (component-task-lifecycle invariant 17). It changes no
	// answer: only the Forum graduation adapter reads it, to answer
	// idempotency_conflict (component-forum invariant 13).
	keyConflict bool
}

func (e *taskCreateError) Error() string { return e.Message }

func taskCreateStatus(err error) int {
	if typed, ok := err.(*taskCreateError); ok {
		return typed.Status
	}
	return http.StatusInternalServerError
}

func writeTaskCreateError(w http.ResponseWriter, r *http.Request, err error) {
	typed, ok := err.(*taskCreateError)
	if !ok {
		writeStoreFailure(w, r, err)
		return
	}
	if typed.Code == "" {
		http.Error(w, typed.Message, typed.Status)
		return
	}
	writeJSON(w, typed.Status, map[string]string{"error": typed.Code, "message": typed.Message})
}

// createTaskRecord is the single durable intake path for HTTP and MCP. MCP
// callers provide an idempotency key so transport retries return the original
// task without enqueueing Luna triage twice (component-http-api; DEC-8).
func (s *Server) createTaskRecord(ctx context.Context, req createTaskReq, intakeKey, defaultSource string) (taskCreateResult, error) {
	return s.createTaskRecordWithState(ctx, req, intakeKey, defaultSource, core.TaskQueued)
}

func (s *Server) createTaskRecordWithState(ctx context.Context, req createTaskReq, intakeKey, defaultSource string, initialState core.TaskState) (taskCreateResult, error) {
	return s.createTaskRecordWithOptions(ctx, req, intakeKey, defaultSource, initialState, intakeOptions{})
}

// intakeOptions are caller choices of the shared intake path that no request
// body sets.
type intakeOptions struct {
	// exactKey keeps the idempotency key byte for byte, as a Forum
	// graduation requires; every other caller trims it (component-forum
	// invariant 9).
	exactKey bool
}

func (s *Server) createTaskRecordWithOptions(ctx context.Context, req createTaskReq, intakeKey, defaultSource string, initialState core.TaskState, options intakeOptions) (taskCreateResult, error) {
	req.Repo = strings.TrimSpace(req.Repo)
	req.BaseBranch = strings.TrimSpace(req.BaseBranch)
	req.Source = strings.TrimSpace(req.Source)
	req.CrateID = strings.TrimSpace(req.CrateID)
	for index := range req.DependsOn {
		req.DependsOn[index] = strings.TrimSpace(req.DependsOn[index])
	}
	attached, err := store.NormalizeTaskContextInput(store.TaskContextInput{RequirementIDs: req.RequirementIDs, DesignIDs: req.SystemDesignIDs})
	if err != nil {
		return taskCreateResult{}, taskContextCreateError(err)
	}
	req.RequirementIDs, req.SystemDesignIDs = attached.RequirementIDs, attached.DesignIDs
	if !options.exactKey {
		intakeKey = strings.TrimSpace(intakeKey)
	}
	if strings.TrimSpace(req.Body) == "" {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "body is required"}
	}
	if req.Repo == "" {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "repo is required"}
	}
	if req.Source == "" {
		req.Source = defaultSource
	}
	if req.Level != "" && req.Level != core.L0 && req.Level != core.L1 && req.Level != core.L2 && req.Level != core.L3 {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "level must be L0, L1, L2, or L3"}
	}
	if len(intakeKey) > 200 {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "idempotency_key must be at most 200 characters"}
	}
	// The plan refusals and the filer-approval capability check precede the
	// idempotency lookup, so a refused request has no side effect even when
	// its key names a task (component-plan-state invariant 2;
	// component-task-lifecycle invariant 16).
	planRequest, intakePlan, planErr := validateIntakePlan(req)
	if planErr != nil {
		return taskCreateResult{}, planErr
	}
	// A plan filed at intake is checked against the risk policy that will
	// freeze into the task, so the configuration is read once, here, before
	// the idempotency lookup, and the same snapshot is frozen below
	// (req-risk-based-review AC-4.2; component-plan-state invariant 9).
	var current *config.Config
	currentLoaded := false
	loadCurrent := func() *taskCreateError {
		if currentLoaded || s.ConfigProvider == nil {
			return nil
		}
		loaded, err := s.ConfigProvider(ctx)
		if err != nil {
			log.Printf("httpapi: task intake configuration unavailable: request_id=%q error=%q", middleware.GetReqID(ctx), redactedErrorLogText(err))
			return &taskCreateError{Status: http.StatusServiceUnavailable, Message: "workspace configuration is unavailable"}
		}
		current, currentLoaded = loaded, true
		return nil
	}
	if intakePlan != nil && intakePlan.Approved {
		if err := s.authorizeIntakePlanApproval(ctx); err != nil {
			return taskCreateResult{}, err
		}
	}
	originalReq := req
	if intakeKey != "" {
		if existing, found, err := s.Store.GetTaskByIntakeKey(ctx, intakeKey); err != nil {
			return taskCreateResult{}, err
		} else if found {
			active, intake, record, contextErr := s.taskContextsForRetry(ctx, existing.ID, originalReq.BaseBranch)
			if contextErr != nil {
				return taskCreateResult{}, contextErr
			}
			existing.Context = active
			if !sameIntakeRequest(existing, originalReq, intake, record) {
				return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Message: "idempotency_key is already used by a different task", keyConflict: true}
			}
			return taskCreateResult{Task: existing}, nil
		}
	}
	// Hold is retired: a task carries no worker reservation (DEC-125(3)). The
	// refusal follows the idempotency lookup so a retry of a task stored with
	// hold before the retirement still returns that original task
	// (component-http-api, Task intake).
	if req.Hold {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Code: taskHoldRetired, Message: taskHoldRetiredIntakeMessage}
	}
	repos := s.Repos
	workspace, _ := store.WorkspaceFromContext(ctx)
	if err := loadCurrent(); err != nil {
		return taskCreateResult{}, err
	}
	if current != nil {
		repos = current.RepoNames()
		workspace = current.Workspace
	}
	var selectedSetup config.PolicyContract
	if current != nil {
		selectedSetup = current.FreezePolicy()
	}
	// No mode axis, no reservation, and no intake-time health gating:
	// serviceability is advisory and orders queue openly (DEC-125(2), DEC-125(3);
	// component-task-lifecycle).
	planState, mergeApproval := resolvedIntakePolicy(req, planRequest, current)
	if repos != nil && !contains(repos, req.Repo) {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "unknown repo " + req.Repo}
	}
	consolidation := req.plan.Consolidation != nil && *req.plan.Consolidation
	requestedBranch := ""
	if req.plan.Branch != nil {
		requestedBranch = strings.TrimSpace(*req.plan.Branch)
	}
	if consolidation && req.CrateID == "" {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "consolidation requires crate_id"}
	}
	var loadedCrate *store.CrateRecord
	if req.CrateID != "" && (req.BaseBranch == "" || consolidation) {
		if crates, ok := s.Store.(store.CrateStore); ok {
			crate, crateErr := crates.GetCrate(ctx, req.CrateID)
			if crateErr != nil {
				var crateMissing *store.CrateNotFoundError
				if errors.As(crateErr, &crateMissing) {
					return taskCreateResult{}, &taskCreateError{Status: http.StatusNotFound, Code: "crate_not_found", Message: crateMissing.Error()}
				}
				return taskCreateResult{}, crateErr
			}
			if consolidation && crate.State != store.CrateOpen {
				return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: "crate_closed", Message: (&store.CrateClosedError{ID: req.CrateID}).Error()}
			}
			loadedCrate = &crate
		}
	}
	if consolidation && requestedBranch == "" && loadedCrate != nil && loadedCrate.Branch != nil {
		requestedBranch = *loadedCrate.Branch
	}
	if req.BaseBranch == "" {
		if !consolidation && loadedCrate != nil && loadedCrate.State == store.CrateOpen && loadedCrate.Branch != nil {
			req.BaseBranch = *loadedCrate.Branch
		}
		if req.BaseBranch == "" {
			req.BaseBranch = "main"
			if current != nil {
				if repo, ok := current.Repo(req.Repo); ok {
					req.BaseBranch = repo.Base
				}
			}
		}
	}
	if requestedBranch != "" {
		if !gitx.LegalBranchName(requestedBranch) {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Code: "invalid_branch", Message: store.ErrInvalidBranch.Error()}
		}
		if requestedBranch == strings.TrimSpace(req.BaseBranch) {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: "branch_not_attachable", Message: fmt.Sprintf("%s: branch %s must not equal base_branch %s", store.ErrBranchNotAttachable, requestedBranch, req.BaseBranch)}
		}
		if _, isDefault := gitx.DefaultAssignmentTaskID(requestedBranch); isDefault {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: "branch_not_attachable", Message: store.ErrBranchNotAttachable.Error()}
		}
		existingTasks, listErr := s.Store.ListTasks(ctx)
		if listErr != nil {
			return taskCreateResult{}, listErr
		}
		for _, existing := range existingTasks {
			if existing.Repo == req.Repo && existing.Branch == requestedBranch && !core.TaskTerminal(existing.State) {
				return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: "task_branch_conflict", Message: store.TaskBranchInUseError(requestedBranch, existing.ID).Error()}
			}
		}
	}
	if err := s.Store.ValidateTaskDependencies(ctx, req.DependsOn); err != nil {
		return taskCreateResult{}, &taskCreateError{
			Status: http.StatusBadRequest, Code: "invalid_dependencies",
			Message: fmt.Sprintf("invalid depends_on: %v", err),
		}
	}
	var title string
	if req.plan.Title != nil && strings.TrimSpace(*req.plan.Title) != "" {
		title = strings.TrimSpace(*req.plan.Title)
		if len(title) > 200 {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "title must be at most 200 bytes"}
		}
	} else {
		if s.GenerateTaskTitle == nil {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: "task title generation is unavailable"}
		}
		generated, err := s.GenerateTaskTitle(ctx, core.Task{Source: req.Source, Body: req.Body, Repo: req.Repo, SetupContract: selectedSetup})
		if err != nil {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: fmt.Sprintf("generate task title: %v", err)}
		}
		title = strings.TrimSpace(generated)
		if title == "" || len(title) > 200 {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: "generate task title: AI returned an invalid title"}
		}
	}
	// A model can echo a secret from the body. Only the body is exempt from
	// redaction, and a failed secret read refuses creation as a failed
	// generation does. Placeholders can lengthen a title, so the bound applies
	// again, after the whole title is redacted (req-security-boundaries REQ-3;
	// DEC-8; component-task-lifecycle invariant 13).
	title, titleStats, err := redact.Text(ctx, s.redactionSecrets(), title)
	if err != nil {
		logged, _ := redact.New(nil).Redact(err.Error())
		log.Printf("task title redaction unavailable: %s", logged)
		return taskCreateResult{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: "task title redaction is unavailable"}
	}
	title = core.TruncateUTF8Bytes(title, 200)

	id := core.NewTaskID()
	branch := gitx.BranchName(id)
	if requestedBranch != "" {
		branch = requestedBranch
	}
	task := core.Task{
		RepositoryInstallAttempt: req.repositoryInstallAttempt,

		ID:            id,
		Workspace:     workspace,
		Source:        req.Source,
		IntakeKey:     intakeKey,
		Title:         title,
		Body:          req.Body,
		Level:         req.Level,
		PlanState:     planState,
		SpecApproval:  store.SpecApprovalBridge(planState),
		IntakePlan:    intakePlan,
		MergeApproval: mergeApproval,
		PolicyVersion: 1,
		SetupContract: selectedSetup,
		Repo:          req.Repo,
		BaseBranch:    req.BaseBranch,
		Branch:        branch,
		State:         initialState,
		NextStage:     core.StageTriage,
		CreatedAt:     time.Now().UTC(),
	}
	if req.CrateID != "" {
		task.Crate = &core.TaskCrate{ID: req.CrateID}
	}
	// The create event is immutable retry authority. Keep the intake-time IDs
	// on its task payload so later context edits do not change the meaning of
	// an otherwise byte-identical idempotent retry.
	task.Context = intakeTaskContext(attached)
	var createErr error
	createCtx := store.WithTaskTitleRedactions(ctx, titleStats)
	// A task created at its plan gate, with an inline plan, opens
	// plan_approval. The watch reads nothing before the write, because the
	// task does not exist yet, and notifies only after a fresh create: an
	// intake replay returns the stored task without one
	// (component-operator-notifications invariant 13).
	createCtx, created := s.Notifier.WatchNewTasks(createCtx, task.ID)
	if req.multipartIntake {
		createErr = s.Store.CreateTaskWithAttachments(createCtx, task, req.DependsOn, attached, req.attachments)
	} else {
		createErr = s.Store.CreateTaskWithDependenciesAndContext(createCtx, task, req.DependsOn, attached)
	}
	if createErr == nil {
		// A fresh create subscribes the person who created the task before
		// the watch routes the occurrence the create opened. An intake
		// replay and a lost intake-key race committed no task and subscribe
		// nobody; a system intake subscribes nobody (req-operator-
		// notifications AC-5.2, AC-5.3; component-operator-notifications
		// invariant 17).
		s.subscribeCreated(ctx, workspace, task)
	}
	created(createErr)
	if err := createErr; err != nil {
		// A concurrent retry may win the unique intake-key race between the
		// lookup and insert. Resolve that race as the same idempotent result.
		if intakeKey != "" {
			if existing, found, getErr := s.Store.GetTaskByIntakeKey(ctx, intakeKey); getErr != nil {
				return taskCreateResult{}, getErr
			} else if found {
				active, intake, record, contextErr := s.taskContextsForRetry(ctx, existing.ID, originalReq.BaseBranch)
				if contextErr != nil {
					return taskCreateResult{}, contextErr
				}
				existing.Context = active
				if sameIntakeRequest(existing, originalReq, intake, record) {
					return taskCreateResult{Task: existing}, nil
				}
				return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Message: "idempotency_key is already used by a different task", keyConflict: true}
			}
		}
		// A missing, foreign, or closed crate refuses the creation and names
		// the crate. The store recorded no task (req-crates AC-2.1).
		var crateMissing *store.CrateNotFoundError
		if errors.As(err, &crateMissing) {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusNotFound, Code: "crate_not_found", Message: crateMissing.Error()}
		}
		var crateClosed *store.CrateClosedError
		if errors.As(err, &crateClosed) {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: "crate_closed", Message: crateClosed.Error()}
		}
		if code := contextArchiveCode(err); code != "" {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: code, Message: err.Error()}
		}
		var referenceErr *store.TaskContextReferenceError
		if errors.As(err, &referenceErr) {
			return taskCreateResult{}, taskContextCreateError(referenceErr)
		}
		if !isOperationRefusal(err) {
			return taskCreateResult{}, err
		}
		return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Message: fmt.Sprintf("create task: %v", err)}
	}
	if consolidation && req.CrateID != "" {
		if crates, ok := s.Store.(store.CrateStore); ok {
			consolidationID := task.ID
			updateCtx := ctx
			if store.ActorFromContext(updateCtx).ID == "" {
				updateCtx = store.WithActor(updateCtx, store.Actor{ID: "system", Role: core.ActorSystem})
			}
			if _, err := crates.UpdateCrate(updateCtx, req.CrateID, store.CratePatch{
				ConsolidationTaskIDSet: true,
				ConsolidationTaskID:    &consolidationID,
			}); err != nil {
				return taskCreateResult{}, err
			}
		}
	}
	if initialState == core.TaskQueued && s.OnCreate != nil {
		s.OnCreate(ctx, id)
	}
	// The creation committed. A task created in a crate starts the
	// background briefing when the crate has none. Only this path, never an
	// idempotent replay above, reaches it (component-crates invariant 36).
	if req.CrateID != "" {
		s.startCrateBriefingAfterJoin(ctx, req.CrateID)
	}
	task.Context, _ = store.TaskContextForTask(ctx, s.Store, task.ID)
	return taskCreateResult{Task: task, Created: true}, nil
}

// redactionSecrets is the stored-secret source for an intake write: the daemon's
// wired source, else the store itself, so a server without a work-order service
// still covers stored keys.
func (s *Server) redactionSecrets() redact.SecretSource {
	if s.WorkOrders != nil && s.WorkOrders.RedactionSecrets != nil {
		return s.WorkOrders.RedactionSecrets
	}
	source, _ := s.Store.(redact.SecretSource)
	return source
}

const (
	// taskHoldRetired refuses a new hold: true intake and answers the retired
	// PUT /v1/tasks/{id}/hold route (DEC-125(3); component-http-api).
	taskHoldRetired              = "task_hold_retired"
	taskHoldRetiredIntakeMessage = "hold is retired (DEC-125); a task carries no worker reservation, so omit hold or send false"
	taskHoldRetiredRouteMessage  = "task hold is retired (DEC-125); a task carries no worker reservation"
	// invalidGateOverride refuses a gate or level input that is not a value
	// the caller's request can apply. The wire name is kept as
	// component-task-lifecycle invariant 16 states it.
	invalidGateOverride = "invalid_agent_gate_override"
)

// resolvedIntakePolicy maps the request onto the two intake policy decisions:
// the plan state and the merge gate (DEC-125(1); component-task-lifecycle).
// The plan state follows component-plan-state invariant 1: a filed plan, then
// the request's plan_state, then the legacy spec_approval, then the legacy
// level, then execution.default_plan_state, which is needed when unset. The
// merge gate follows component-task-lifecycle invariant 18: a legacy level
// first, else the workspace default, and an explicit merge_approval last.
func resolvedIntakePolicy(req createTaskReq, plan store.PlanStateRequest, current *config.Config) (core.PlanState, bool) {
	var mergeApproval bool
	var workspaceDefault core.PlanState
	if req.Level != "" {
		_, mergeApproval = core.LegacyPolicy(req.Level)
	} else if current != nil {
		mergeApproval = current.Execution.MergeApproval
	} else {
		mergeApproval = true
	}
	if current != nil {
		workspaceDefault = core.PlanState(current.Execution.DefaultPlanState)
	}
	if req.MergeApproval != nil {
		mergeApproval = *req.MergeApproval
	}
	return store.ResolveIntakePlanState(plan, workspaceDefault), mergeApproval
}

// taskIntakeRecord holds the original filing values, not later task edits.
type taskIntakeRecord struct {
	PlanState   core.PlanState
	PlanVersion *core.SpecVersion
	// CrateID is the crate the creation request named, read from
	// task.created, never from the task's current membership, so a later
	// move does not change what a retry compares (component-crates
	// invariant 7).
	CrateID    string
	BaseBranch string
}

// sameIntakeRequest decides whether a keyed retry repeats the original
// request. It never compares hold: a retry of a task stored with hold before
// the retirement returns that original task (DEC-125(3); component-http-api).
func sameIntakeRequest(task core.Task, req createTaskReq, intake store.TaskContextInput, record taskIntakeRecord) bool {
	base := record.BaseBranch
	if base == "" {
		base = task.BaseBranch
	}
	if task.Body != req.Body || task.Repo != req.Repo || task.Source != req.Source || (req.BaseBranch != "" && base != req.BaseBranch) {
		return false
	}
	actual := make([]string, 0, len(task.Dependencies))
	for _, dependency := range task.Dependencies {
		actual = append(actual, dependency.ID)
	}
	expected := make([]string, len(req.DependsOn))
	copy(expected, req.DependsOn)
	sort.Strings(actual)
	sort.Strings(expected)
	if !reflect.DeepEqual(actual, expected) {
		return false
	}
	if !reflect.DeepEqual(intake.RequirementIDs, req.RequirementIDs) || !reflect.DeepEqual(intake.DesignIDs, req.SystemDesignIDs) {
		return false
	}
	if !sameIntakePlan(req, record) {
		return false
	}
	if record.CrateID != req.CrateID {
		return false
	}
	if req.MergeApproval != nil && task.MergeApproval != *req.MergeApproval {
		return false
	}
	if req.Level != "" {
		_, mergeApproval := core.LegacyPolicy(req.Level)
		if req.MergeApproval == nil && task.MergeApproval != mergeApproval {
			return false
		}
	}
	return true
}

func intakeTaskContext(input store.TaskContextInput) core.TaskContext {
	result := core.TaskContext{
		Requirements: make([]core.TaskRequirementContext, 0, len(input.RequirementIDs)),
		Designs:      make([]core.TaskDesignContext, 0, len(input.DesignIDs)),
	}
	for _, id := range input.RequirementIDs {
		result.Requirements = append(result.Requirements, core.TaskRequirementContext{ID: id})
	}
	for _, id := range input.DesignIDs {
		result.Designs = append(result.Designs, core.TaskDesignContext{ID: id})
	}
	return result
}

func (s *Server) taskContextsForRetry(ctx context.Context, taskID, requestedBase string) (core.TaskContext, store.TaskContextInput, taskIntakeRecord, error) {
	events, err := s.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return core.TaskContext{}, store.TaskContextInput{}, taskIntakeRecord{}, err
	}
	active, err := store.TaskContextFromEvents(ctx, s.Store, events)
	if err != nil {
		return core.TaskContext{}, store.TaskContextInput{}, taskIntakeRecord{}, err
	}
	for _, event := range events {
		if event.Kind != "task.created" {
			continue
		}
		var created store.TaskCreatedEvent
		if err := json.Unmarshal(event.Payload, &created); err != nil {
			return core.TaskContext{}, store.TaskContextInput{}, taskIntakeRecord{}, fmt.Errorf("decode task.created context: %w", err)
		}
		// An older payload carries no plan state; its spec_approval is the
		// intake decision the plan state replaces (component-task-lifecycle
		// invariant 22).
		record := taskIntakeRecord{PlanState: created.PlanState, CrateID: created.CrateID, BaseBranch: created.BaseBranch}
		if requestedBase != "" && record.BaseBranch == "" {
			// Before task.created included the base, only a crate adoption
			// could change it. Its first before-value is the filing base.
			record.BaseBranch, err = s.Store.FirstCrateRetargetBase(ctx, taskID)
			if err != nil {
				return core.TaskContext{}, store.TaskContextInput{}, taskIntakeRecord{}, err
			}
		}
		if record.PlanState == "" {
			record.PlanState = store.PlanStateFromSpecApproval(created.SpecApproval)
		}
		if created.PlanVersion > 0 {
			version, found, versionErr := s.Store.GetSpecVersion(ctx, taskID, created.PlanVersion)
			if versionErr != nil {
				return core.TaskContext{}, store.TaskContextInput{}, taskIntakeRecord{}, versionErr
			}
			if found {
				record.PlanVersion = &version
			}
		}
		intake := store.TaskContextInput{}
		for _, requirement := range created.Context.Requirements {
			intake.RequirementIDs = append(intake.RequirementIDs, requirement.ID)
		}
		for _, design := range created.Context.Designs {
			intake.DesignIDs = append(intake.DesignIDs, design.ID)
		}
		intake, err = store.NormalizeTaskContextInput(intake)
		return active, intake, record, err
	}
	return core.TaskContext{}, store.TaskContextInput{}, taskIntakeRecord{}, fmt.Errorf("task %s has no task.created event", taskID)
}

func taskContextCreateError(err error) *taskCreateError {
	return &taskCreateError{Status: http.StatusBadRequest, Code: "invalid_context_reference", Message: err.Error()}
}
