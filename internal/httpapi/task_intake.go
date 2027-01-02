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
	// cause is set when a store failure, and not the request, stopped the
	// creation. The HTTP boundary logs it and answers the generic 500. The
	// message is the safe text that an agent's tool result shows.
	cause error
}

func (e *taskCreateError) Error() string { return e.Message }

// mcpLogCause gives the tool error log line the cause that the tool result
// leaves out.
func (e *taskCreateError) mcpLogCause() error { return e.cause }

// intakeStoreFailure is a creation that a failed read stopped.
func intakeStoreFailure(message string, cause error) *taskCreateError {
	return &taskCreateError{Status: http.StatusInternalServerError, Message: message, cause: cause}
}

func writeTaskCreateError(w http.ResponseWriter, r *http.Request, err error) {
	typed, ok := err.(*taskCreateError)
	if !ok {
		writeStoreFailure(w, r, err)
		return
	}
	if typed.cause != nil {
		writeStoreFailure(w, r, typed.cause)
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
	// Only issue intake records a GitHub issue source, and it does not use this
	// path. The refusal precedes the idempotency lookup, so a retry of a task
	// stored with such a source is refused too and the task stays as it is
	// (req-intake-and-triage REQ-4; component-task-lifecycle).
	if core.TaskSourceNamesIssue(req.Source) {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Code: "invalid_source", Message: "Only GitHub issue intake can set source to a GitHub issue."}
	}
	if core.TaskSourceNamesAutoFix(req.Source) {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Code: "invalid_source", Message: "Only Conveyor can set source to an automatic fix."}
	}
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
			return intakeStoreFailure("workspace configuration is unavailable", err)
		}
		current, currentLoaded = loaded, true
		return nil
	}
	if intakePlan != nil && intakePlan.Intent == core.IntakePlanIntentApprove {
		// A work-order session never approves a plan, whoever holds the
		// credential.
		if req.claimMarker != "" {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusForbidden, Code: planActPersonRequired,
				Message: "A work-order session cannot approve a plan. Nothing changed. File the plan without plan_approved, or ask a person who may decide gates."}
		}
		if err := s.authorizeIntakePlanApproval(ctx); err != nil {
			return taskCreateResult{}, err
		}
	}
	// The branch fields are checked here as far as the request alone decides,
	// so a malformed request has no side effect even when its key names a task.
	if err := validateIntakeBranch(&req); err != nil {
		return taskCreateResult{}, err
	}
	explicitTitle, titleErr := req.title.normalize()
	if titleErr != nil {
		return taskCreateResult{}, titleErr
	}
	req.title.Value = explicitTitle
	originalReq := req
	// The lookup runs before every read of a live crate or branch, so a retry
	// returns its original task whatever the crate holds now.
	if replayed, found, err := s.replayIntake(ctx, intakeKey, originalReq); err != nil || found {
		return replayed, err
	}
	// Hold is retired: a task carries no worker reservation (DEC-125(3)). The
	// refusal follows the idempotency lookup so a retry of a task stored with
	// hold before the retirement still returns that original task
	// (component-http-api, Task intake).
	if req.Hold {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Code: taskHoldRetired, Message: taskHoldRetiredIntakeMessage}
	}
	// A plan filed with no stated choice starts ready for a person who may
	// decide gates outside a work-order claim, in every decision mode, and
	// waits for anyone else. It resolves after the lookup, so a retry
	// compares the stated choice and never today's permission.
	if intakePlan != nil && intakePlan.Intent == core.IntakePlanIntentDefault && req.claimMarker == "" {
		allowed, err := s.mayDecideGates(ctx)
		if err != nil {
			return taskCreateResult{}, intakeStoreFailure("the filer's gate permission cannot be checked", err)
		}
		intakePlan.Approved = allowed
		planRequest.PlanApproved = allowed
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
	if err := checkIntakePlanReviewSeats(current, selectedSetup, intakePlan); err != nil {
		return taskCreateResult{}, err
	}
	// No mode axis, no reservation, and no intake-time health gating:
	// serviceability is advisory and orders queue openly (DEC-125(2), DEC-125(3);
	// component-task-lifecycle).
	defaults, err := s.intakeApprovalDefaults(ctx, req, planRequest, current)
	if err != nil {
		return taskCreateResult{}, err
	}
	planState, mergeApproval := resolvedIntakePolicy(req, planRequest, defaults)
	if repos != nil && !contains(repos, req.Repo) {
		return taskCreateResult{}, &taskCreateError{Status: http.StatusBadRequest, Message: "unknown repo " + req.Repo}
	}
	taskBranch := ""
	if req.branch.stated() {
		// A consolidation task takes its base from the repository, never from
		// the crate, so this runs before the ordinary base default.
		resolved, branchErr := s.resolveIntakeBranch(ctx, &req, current)
		if branchErr != nil {
			// The same request may have committed since the lookup above, for
			// example by linking this crate. It is then a retry.
			if replayed, found, err := s.replayIntake(ctx, intakeKey, originalReq); err != nil || found {
				return replayed, err
			}
			return taskCreateResult{}, branchErr
		}
		taskBranch = resolved
	}
	if req.BaseBranch == "" {
		if req.CrateID != "" {
			if crates, ok := s.Store.(store.CrateStore); ok {
				crate, crateErr := crates.GetCrate(ctx, req.CrateID)
				if crateErr != nil {
					var crateMissing *store.CrateNotFoundError
					if errors.As(crateErr, &crateMissing) {
						return taskCreateResult{}, &taskCreateError{Status: http.StatusNotFound, Code: "crate_not_found", Message: crateMissing.Error()}
					}
					return taskCreateResult{}, crateErr
				}
				if crate.State == store.CrateOpen && crate.Branch != nil {
					req.BaseBranch = *crate.Branch
				}
			}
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
	if taskBranch != "" && taskBranch == req.BaseBranch {
		return taskCreateResult{}, taskIntakeBranchCreateError(&store.TaskIntakeBranchError{Branch: taskBranch, Reason: "it is the base branch of the task"})
	}
	if err := s.Store.ValidateTaskDependencies(ctx, req.DependsOn); err != nil {
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrRefusal) {
			return taskCreateResult{}, intakeStoreFailure("task dependencies cannot be checked", err)
		}
		return taskCreateResult{}, &taskCreateError{
			Status: http.StatusBadRequest, Code: "invalid_dependencies",
			Message: fmt.Sprintf("invalid depends_on: %v", err),
		}
	}
	title, titleStats, err := s.intakeTaskTitle(ctx, req, selectedSetup)
	if err != nil {
		return taskCreateResult{}, err
	}

	id := core.NewTaskID()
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
		Branch:        gitx.BranchName(id),
		State:         initialState,
		NextStage:     core.StageTriage,
		CreatedAt:     time.Now().UTC(),
	}
	if taskBranch != "" {
		task.Branch = taskBranch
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
	if explicitTitle != nil {
		createCtx = store.WithExplicitTaskTitle(createCtx)
	}
	// The creating transaction checks the branch choice again under its crate
	// locks, links a consolidation task, and records the choice as the
	// request stated it (req-crates AC-7.8).
	createCtx = store.WithTaskIntakeBranch(createCtx, originalReq.branch.choice())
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
		if replayed, found, replayErr := s.replayIntake(ctx, intakeKey, originalReq); replayErr != nil || found {
			return replayed, replayErr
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
		// A task from a second repository cannot join a crate with a branch.
		// The store recorded no task.
		var crateRepository *store.CrateRepositoryConflictError
		if errors.As(err, &crateRepository) {
			return taskCreateResult{}, &taskCreateError{Status: http.StatusConflict, Code: crateRepositoryConflictCode, Message: crateRepository.Error()}
		}
		if branchErr := taskIntakeBranchCreateError(err); branchErr != nil {
			return taskCreateResult{}, branchErr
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
	if initialState == core.TaskQueued && s.OnCreate != nil {
		s.OnCreate(ctx, id)
	}
	// The creation committed. A task created in a crate starts the
	// background briefing when the crate has none. Only this path, never an
	// idempotent replay above, reaches it (component-crates invariant 36).
	if req.CrateID != "" {
		s.startCrateBriefingAfterJoin(ctx, req.CrateID)
	}
	// The task exists, so a failed read of its context fails no creation. The
	// answer then keeps the context that the request set.
	if recorded, err := store.TaskContextForTask(ctx, s.Store, task.ID); err != nil {
		log.Printf("httpapi: read context of created task: request_id=%q task=%q error=%q", loggedHTTPContextRequestID(ctx), task.ID, redactedErrorLogText(err))
	} else {
		task.Context = recorded
	}
	return taskCreateResult{Task: task, Created: true}, nil
}

// intakeTaskTitle returns the redacted title a creation stores. An explicit
// title is used as normalized and calls no title generator. An omitted title
// is generated, and a missing generator, a failed generation, or an invalid
// generated title refuses the creation (req-intake-and-triage AC-1.1, AC-1.3;
// DEC-176; component-task-lifecycle invariant 13).
func (s *Server) intakeTaskTitle(ctx context.Context, req createTaskReq, setup config.PolicyContract) (string, core.RedactionStats, error) {
	title := ""
	if req.title.Value != nil {
		title = *req.title.Value
	} else {
		if s.GenerateTaskTitle == nil {
			return "", core.RedactionStats{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: "task title generation is unavailable"}
		}
		generated, err := s.GenerateTaskTitle(ctx, core.Task{Source: req.Source, Body: req.Body, Repo: req.Repo, SetupContract: setup})
		if err != nil {
			return "", core.RedactionStats{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: fmt.Sprintf("generate task title: %v", err)}
		}
		title = strings.TrimSpace(generated)
		if title == "" || len(title) > core.MaxTaskTitleBytes {
			return "", core.RedactionStats{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: "generate task title: AI returned an invalid title"}
		}
	}
	// A title can hold a secret, also when a model echoed it from the body.
	// Only the body is exempt from redaction.
	return s.redactIntakeTitle(ctx, title)
}

// replayIntake returns the task an earlier request with the same key created.
// found is false when the key is empty or names no task. A key that holds
// another input is a conflict error.
func (s *Server) replayIntake(ctx context.Context, intakeKey string, original createTaskReq) (taskCreateResult, bool, error) {
	if intakeKey == "" {
		return taskCreateResult{}, false, nil
	}
	existing, found, err := s.Store.GetTaskByIntakeKey(ctx, intakeKey)
	if err != nil || !found {
		return taskCreateResult{}, false, err
	}
	active, intake, record, err := s.taskContextsForRetry(ctx, existing.ID, original.BaseBranch)
	if err != nil {
		return taskCreateResult{}, false, err
	}
	existing.Context = active
	if original.title.Value, err = s.retryTitle(ctx, existing.Title, original.title.Value); err != nil {
		return taskCreateResult{}, false, err
	}
	if !sameIntakeRequest(existing, original, intake, record) {
		return taskCreateResult{}, false, &taskCreateError{Status: http.StatusConflict, Message: "idempotency_key is already used by a different task", keyConflict: true}
	}
	return taskCreateResult{Task: existing}, true, nil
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

// intakeApprovalDefaults reads what the task takes for each approval that its
// request leaves out. The mode comes from the crate that the request names, or
// from the workspace, and never from the caller. A failed read refuses the
// creation, so a task never loses an approval because of it. A request that
// states both choices needs no read.
func (s *Server) intakeApprovalDefaults(ctx context.Context, req createTaskReq, plan store.PlanStateRequest, current *config.Config) (store.TaskApprovalDefaults, error) {
	planStated := plan.HasPlan || plan.PlanState != nil || plan.SpecApproval != nil
	if req.Level != "" || (planStated && req.MergeApproval != nil) {
		return store.TaskApprovalDefaults{}, nil
	}
	defaults, err := store.ResolveTaskApprovalDefaults(ctx, s.Store, req.CrateID, current)
	switch {
	case err == nil:
		return defaults, nil
	case req.CrateID != "" && errors.Is(err, store.ErrNotFound):
		return defaults, &taskCreateError{Status: http.StatusNotFound, Code: "crate_not_found", Message: (&store.CrateNotFoundError{ID: req.CrateID}).Error()}
	}
	return defaults, intakeStoreFailure("the decision mode cannot be read", err)
}

// resolvedIntakePolicy maps the request onto the plan state and the merge
// approval. For the plan state, a filed plan comes first, then the request's
// plan_state, its legacy spec_approval, its legacy level, and the default. For
// the merge approval, merge_approval comes first, then the legacy level, and
// the default.
func resolvedIntakePolicy(req createTaskReq, plan store.PlanStateRequest, defaults store.TaskApprovalDefaults) (core.PlanState, bool) {
	mergeApproval := defaults.MergeApproval
	if req.Level != "" {
		_, mergeApproval = core.LegacyPolicy(req.Level)
	}
	if req.MergeApproval != nil {
		mergeApproval = *req.MergeApproval
	}
	return store.ResolveIntakePlanState(plan, defaults.PlanState), mergeApproval
}

// taskIntakeRecord holds the original filing values, not later task edits.
type taskIntakeRecord struct {
	PlanState   core.PlanState
	PlanVersion *core.SpecVersion
	// PlanIntent is the approval choice the filer stated with the plan,
	// empty for a task filed before it was recorded.
	PlanIntent core.IntakePlanIntent
	// CrateID is the crate the creation request named, read from
	// task.created, never from the task's current membership, so a later
	// move does not change what a retry compares (component-crates
	// invariant 7).
	CrateID    string
	BaseBranch string
	// Branch is the branch choice the creation request stated, read from
	// task.created, never from the task's current branch or the crate's
	// current link (req-crates AC-7.8; req-task-branch-assignment AC-2.13).
	Branch store.TaskIntakeBranch
	// ExplicitTitle is whether the creation request supplied the title. A
	// task recorded before explicit titles reads as false (DEC-176).
	ExplicitTitle bool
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
	// A request that states a title and one that states none are different
	// input, whatever the stored title is (req-intake-and-triage AC-1.3,
	// AC-2.2).
	if record.ExplicitTitle != (req.title.Value != nil) || (record.ExplicitTitle && task.Title != *req.title.Value) {
		return false
	}
	if record.CrateID != req.CrateID || record.Branch != req.branch.choice() {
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
		record := taskIntakeRecord{PlanState: created.PlanState, PlanIntent: created.PlanIntent, CrateID: created.CrateID, BaseBranch: created.BaseBranch, ExplicitTitle: created.ExplicitTitle,
			Branch: store.TaskIntakeBranch{Branch: created.IntakeBranch, Consolidation: created.Consolidation}}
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
