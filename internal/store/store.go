// Package store holds event-sourced control-plane state behind an interface.
// The memory implementation is for unit tests and explicit local development;
// Postgres is the durable implementation (component-persistence).
package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

var (
	ErrWorkspaceRequired = errors.New("workspace context is required")
	// ErrNotFound classifies a missing durable planning resource independently
	// of the backing store, so callers can distinguish model-supplied bad IDs
	// from unavailable infrastructure.
	ErrNotFound                      = errors.New("resource not found")
	ErrDispatchJobConflict           = errors.New("dispatch job already exists")
	ErrReferenceDocumentNameConflict = errors.New("reference document name already exists")
	// ErrReferenceDocumentVersionConflict reports that a new version named a
	// predecessor that is no longer the document's current version, so the
	// writer would otherwise replace text it never read.
	ErrReferenceDocumentVersionConflict = errors.New("reference document version conflict")
	ErrLastWorkspaceOperator            = errors.New("cannot revoke the sole workspace operator; grant another operator first")
	ErrWorkspaceConflict                = errors.New("workspace id or name already exists")
	ErrRequirementSlugConflict          = errors.New("requirement slug already exists")
	ErrSystemDesignIDConflict           = errors.New("system design id already exists")
	ErrSystemDesignSlugConflict         = errors.New("system design slug already exists")
	ErrDecisionIDConflict               = errors.New("decision id already exists")
	ErrDecisionSupersessionConflict     = errors.New("decision supersession conflicts with current state")
	ErrDecisionSweepTransition          = errors.New("invalid decision supersession sweep transition")
	ErrTaskContextProposalTransition    = errors.New("invalid task context proposal transition")
	// ErrRequirementServesTransition is the compatibility name retained for
	// callers migrated onto the unified task-context proposal lifecycle.
	ErrRequirementServesTransition = ErrTaskContextProposalTransition
	ErrWorkOrderStale              = errors.New("work order is stale and requires redispatch")
	ErrWorkOrderTimedOut           = errors.New("work order execution deadline exceeded")
	// ErrTaskHeldByWorkOrder: a queued task's current stage is held by a
	// queued, claimed, stale, or timed_out order (core.WorkOrderHoldsStage).
	// Task redispatch cannot help; the operator redispatches or recovers the
	// order itself (component-durable-queue; DEC-62).
	ErrTaskHeldByWorkOrder      = errors.New(core.TaskHeldByWorkOrderRefusal)
	ErrReviewRetryConflict      = errors.New("review round retry conflicts with current state")
	ErrWorkOrderCancelled       = errors.New("work order was cancelled")
	ErrWorkOrderPreempted       = errors.New("work order was preempted by an operator")
	ErrWorkOrderPreemptConflict = errors.New("work order preempt conflict")
	ErrTaskTerminal             = errors.New("task is already terminal")
	// ErrTaskAlreadyStartedOver reports that the retired task already has a
	// start-over successor (the tasks.supersedes unique index or task_start_overs
	// uniqueness).
	ErrTaskAlreadyStartedOver = errors.New("task already has a start-over successor")
	// ErrTaskBranchConflict reports that another open task in the same
	// workspace repository already holds the assigned branch
	// (req-task-branch-assignment AC-4.1).
	ErrTaskBranchConflict = errors.New("open task branch already assigned")
	// ErrInvalidBranch reports an empty or illegal git branch assignment
	// (req-task-branch-assignment REQ-2).
	ErrInvalidBranch = errors.New("invalid_branch")
	// ErrBranchNotAttachable reports a base branch or another task's
	// default conveyor/task-<id> assignment (AC-2.11, AC-2.12).
	ErrBranchNotAttachable = errors.New("branch_not_attachable")
	// ErrWorkOrderClaimed refuses remap while any work order is claimed (AC-2.8).
	ErrWorkOrderClaimed = errors.New("work_order_claimed")
	// ErrPullRequestRecorded refuses remap after pull_request.opened (AC-2.7).
	ErrPullRequestRecorded    = errors.New("pull_request_recorded")
	ErrTaskDependencyCycle    = errors.New("task dependency would create a cycle")
	ErrTaskDependencyConflict = errors.New("task dependency request conflicts with current state")
	// ErrTaskDependencyInvalid refuses a dependency edit missing a required
	// field. ErrDependencyEdgeNotFound refuses removing an edge that does not
	// exist. ErrAssigneeNotMember and ErrAssigneeLacksCapability refuse an
	// assignee the workspace cannot assign (component-task-lifecycle invariants
	// 26, 29; DEC-105(2)).
	ErrTaskDependencyInvalid   = errors.New("task_id, depends_on_task_id, and request_id are required")
	ErrDependencyEdgeNotFound  = errors.New("dependency edge not found")
	ErrAssigneeNotMember       = errors.New("assignee_not_member")
	ErrAssigneeLacksCapability = errors.New("assignee_lacks_capability")
	// ErrAssigneeAmbiguous refuses a request that names both a member and a
	// Companion connection. ErrAssigneeCompanionNotFound refuses a
	// connection that is missing or belongs to another workspace, and
	// ErrAssigneeCompanionRevoked a revoked one (component-task-lifecycle
	// invariant 26; component-companions invariant 10; DEC-173(4)).
	ErrAssigneeAmbiguous         = errors.New("assignee_ambiguous")
	ErrAssigneeCompanionNotFound = errors.New("assignee_companion_not_found")
	ErrAssigneeCompanionRevoked  = errors.New("assignee_companion_revoked")
	ErrLineageRebuildValidation  = errors.New("invalid lineage rebuild request")
	ErrLineageRebuildConflict    = errors.New("lineage rebuild request conflicts with a prior request")
	// ErrWorkOrderClaimLost reports that the caller's credential is valid but
	// the order is no longer claimed by it, typically because the claim lease expired and
	// ownership returned to the queue. Kept distinct so agents do
	// not misdiagnose a lapsed claim as a revoked credential.
	ErrWorkOrderClaimLost = errors.New("work order claim is no longer held by this worker (claim expired or order reassigned)")
	// ErrWorkOrderReleasedAtCheckpoint reports that renewal observed an exact
	// same-session claim which already released itself for operator direction.
	// The release remains authoritative; renewal does not resurrect the claim.
	ErrWorkOrderReleasedAtCheckpoint = errors.New("work_order_released_checkpoint: work order claim was released by this session at an operator checkpoint")
	// ErrWorkOrderClaimUnauthorized distinguishes a live claim owned by a
	// different authenticated claimant from an expired or reassigned lease.
	ErrWorkOrderClaimUnauthorized = errors.New("authenticated caller does not hold this live work order claim")
	// ErrPlanRevisionGateUnreadable marks an awaiting plan-revision gate whose
	// latest transition or request payload cannot be read. Listings treat it as
	// pending; writes stay refused.
	ErrPlanRevisionGateUnreadable = errors.New("plan-revision gate is unreadable")
)

// WorkspaceControlStore owns durable workspace resources independently of a
// workspace-scoped Store operation.
type WorkspaceControlStore interface {
	ListWorkspaces(context.Context) ([]core.Workspace, error)
	GetWorkspace(context.Context, string) (core.Workspace, error)
	CreateWorkspace(context.Context, string, string, *config.Config) (core.Workspace, error)
}

// Store composes the existing aggregate contracts without changing callers.
// DEC-38; component-persistence; component-verification-strategy.
type Store interface {
	TaskStore
	WorkOrderStore
	DocumentStore
	PlanningStore
	LineageStore
	ActivityStore
	StoreMetadata
	NextActionInputStore
	ReviewSummaryStore
	RequirementInsightStore
	ReconcileReadStore
	TaskDetailReadStore
	RequirementDetailReadStore
	DocumentVersionSummaryReadStore
	RequirementEventReadStore
	RequirementFollowUpReader
	ReviewPolicyReconciliationReader
	ArtifactOwnerReader
	ImplementerEvidenceStore
	// DeadlineReader serves the deadline alarm (component-persistence,
	// Deadlines).
	DeadlineReader
}

// TaskStore owns the task, dependency, job and intervention contract.
type TaskStore interface {
	StartOverTaskCommand(context.Context, taskops.TaskLease, core.TaskStartOverRequest) (core.TaskStartOverResult, error)
	RecordDocumentationGateEvidence(context.Context, core.DocumentationGateEvidence) error
	GetDocumentationGateEvidence(context.Context, string, string) (core.DocumentationGateEvidence, error)
	RiskRatingStore
	RiskOrderStore
	HeadRiskOrderStore
	TaskApprovalStore
	ReviewPolicyStatusStore
	CreateTask(ctx context.Context, t core.Task) error
	CreateTaskWithDependencies(ctx context.Context, t core.Task, dependencyIDs []string) error
	CreateTaskWithDependenciesAndContext(ctx context.Context, t core.Task, dependencyIDs []string, attached TaskContextInput) error
	UpdateTaskContext(ctx context.Context, taskID string, change TaskContextChange) (core.TaskContext, error)
	// AttachSourcedTaskContext appends ordinary attachment events for documents a
	// system actor selected, skipping documents already attached
	// (req-intake-and-triage REQ-7, AC-7.1, AC-7.2; DEC-158).
	AttachSourcedTaskContext(ctx context.Context, taskID string, attachments []SourcedTaskContextAttachment) ([]SourcedTaskContextAttachment, error)
	ProposeTaskContext(ctx context.Context, input core.TaskContextProposalInput) (core.TaskContextProposal, bool, error)
	ConfirmTaskContextProposal(ctx context.Context, taskID string, kind core.TaskContextProposalTargetKind, targetID string) (core.TaskContextProposal, error)
	DismissTaskContextProposal(ctx context.Context, taskID string, kind core.TaskContextProposalTargetKind, targetID string) (core.TaskContextProposal, error)
	ListTaskContextProposals(ctx context.Context, taskID string, state core.TaskContextProposalState) ([]core.TaskContextProposal, error)
	// AttachSubmissionGovernance atomically resolves current confirmed scopes
	// and appends only missing design pins before review dispatch (AC-5.1–AC-5.4).
	AttachSubmissionGovernance(ctx context.Context, taskID, repository string, changedPaths []string, attribution SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, error)
	ListCheckpointContextCandidates(ctx context.Context, requirementID string) ([]CheckpointContextCandidate, error)
	GetTask(ctx context.Context, id string) (core.Task, error)
	// GetTaskRepository returns one task's repository name in the selected
	// workspace with GetTask's not-found answer. It reads no body and
	// hydrates no relation (component-work-orders invariant 24).
	GetTaskRepository(ctx context.Context, id string) (string, error)
	// GetDeliveryTask returns the ID, workspace, repository, parent, origin,
	// and dependency IDs of one task and leaves every other field unset, so a
	// refresh does not read the task body.
	GetDeliveryTask(ctx context.Context, id string) (core.Task, error)
	// ListTasksForRecovery reads the requested tasks of the workspace in one
	// statement, keyed by ID. Each task carries only what the recovery refusal
	// and the plan-revision gate read: ID, State, NextStage, RecoveryStage,
	// SetupContract, ApprovalStale, ReviewedHeadSHA, and RefreshHeadSHA. It
	// hydrates no relation. A requested task the read does not return fails the
	// whole read with the error GetTask returns for the first such ID in request
	// order, so a missing task never reads as having no refusal. Duplicate IDs
	// collapse, and an empty request reads nothing (component-work-orders,
	// Reads and waits).
	ListTasksForRecovery(ctx context.Context, taskIDs []string) (map[string]core.Task, error)
	GetTaskByIntakeKey(ctx context.Context, key string) (core.Task, bool, error)
	// FirstCrateRetargetBase recovers the original base for creation events
	// that predate base_branch. An empty result means no adoption.
	FirstCrateRetargetBase(ctx context.Context, taskID string) (string, error)
	ListRepositoryInstallTasks(context.Context, string) ([]core.RepositoryInstallTask, error)
	ListTasks(ctx context.Context) ([]core.Task, error)
	// ListBlueprintPage returns one page of the workspace tasks that have at
	// least one child, newest first and then by ID, with the count of all of
	// them. Each task is the whole row ListTasks returns, with every child
	// (DEC-197 rule 5; component-http-api).
	ListBlueprintPage(ctx context.Context, page PageQuery) ([]core.Task, int, error)
	// ListBlueprintLinks returns ListRequirementServes for the named tasks
	// only, in every state. The links of one task are in requirement ID order.
	// No ID reads nothing.
	ListBlueprintLinks(ctx context.Context, taskIDs []string) ([]core.RequirementServesLink, error)
	// ListBlueprintRequirements returns the named requirements of the workspace
	// that are not archived, in ID order. No ID reads nothing.
	ListBlueprintRequirements(ctx context.Context, requirementIDs []string) ([]core.Requirement, error)
	// ListBlueprintSessions returns ListPlanningSessions for the sessions that
	// produced one of the named tasks. The sessions of one task are in
	// ListPlanningSessions order. No ID reads nothing.
	ListBlueprintSessions(ctx context.Context, taskIDs []string) ([]core.PlanningSession, error)
	// ListTasksFiltered is ListTasks narrowed by the shared surface predicate,
	// so the stage-grouped board filters through the same store code as the
	// Tasks list instead of a second implementation (AC-2.4). An inactive
	// filter is exactly ListTasks.
	ListTasksFiltered(ctx context.Context, filter TaskFilter) ([]core.Task, error)
	// ListTasksFilteredWithoutBody returns the tasks ListTasksFiltered returns
	// for the same filter, in the same order and with the same relations, with
	// an empty Body. A durable backend leaves the body column in the database,
	// so a count over open tasks never transfers their bodies
	// (req-operator-next-action AC-2.7; component-next-action, One attention
	// definition).
	ListTasksFilteredWithoutBody(ctx context.Context, filter TaskFilter) ([]core.Task, error)
	ListTaskPage(ctx context.Context, query TaskOperationsQuery) (TaskPage, error)
	// ListCallerAttentionTaskPage returns only the authenticated caller's
	// assigned, nonterminal tasks that currently satisfy TaskNeedsAttention.
	// Implementations must apply caller and attention predicates before paging.
	ListCallerAttentionTaskPage(ctx context.Context, query CallerAttentionQuery) (TaskPage, error)
	ListTaskOperations(ctx context.Context, query TaskOperationsQuery) (TaskOperationsPage, error)
	// ListTaskMap reads the workspace task map in a fixed number of
	// set-based queries: the selected task nodes without their bodies, their
	// dependency edges and served requirements, every open workspace task,
	// and the workspace's served-requirement aggregates (req-board-map
	// AC-3.1; component-persistence).
	ListTaskMap(ctx context.Context, query TaskMapQuery) (TaskMap, error)
	ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error)
	// GetDispatchFailure returns the first dispatch.failed event the task's
	// whole history holds for jobID, the queue job's stream and generation. An
	// event that names no job never matches (component-durable-queue rule 9).
	GetDispatchFailure(ctx context.Context, taskID, jobID string) (DispatchFailure, bool, error)
	// RecordDispatchFailure appends dispatch.failed for failure.JobID, or
	// appends nothing when the history already holds one, and returns the
	// recorded failure. The check and the append run under the task-operation
	// lock, so competing calls for one job leave one event.
	RecordDispatchFailure(ctx context.Context, taskID string, failure DispatchFailure) (DispatchFailure, error)
	// AttachTaskBranch remaps Task.Branch under WithTaskSideEffectLock.
	// Same-name is a no-op. A collision names the other open task id.
	AttachTaskBranch(ctx context.Context, taskID, branch string) (core.Task, error)
	// TaskEditStore edits an open task's title, body, repository, base
	// branch, and links before any implement, verify, or review work order
	// has been claimed.
	TaskEditStore
	SetTaskAssigneeCommand(ctx context.Context, lease taskops.TaskLease, id, assigneeUserID, assigneeCompanionID string) (core.Task, error)
	RequestChangesCommand(ctx context.Context, lease taskops.TaskLease, request taskops.RequestChanges) (core.Task, error)
	RejectKitChangeCommand(ctx context.Context, lease taskops.TaskLease, request taskops.KitChangeRejection) (core.Task, error)
	// ChangeTaskPolicyCommand commits only the operator's frozen-policy
	// exception (plan_state, verify_stage, stage_timeouts.verify, and
	// review_distinct_models). The backend derives the new frozen policy and
	// every order change inside its task transaction; it never selects or
	// reassigns an execution setup
	// (DEC-47, DEC-43, DEC-56; component-task-lifecycle).
	ChangeTaskPolicyCommand(ctx context.Context, lease taskops.TaskLease, request SetupChangeRequest) (SetupChangeResult, error)
	// AttachTaskPlanCommand records an operator-attached plan as the task's
	// next plan version, cancels the orders the act retires, and moves the
	// plan state to awaiting_approval in one task transaction, replaying a
	// reused request ID through task_setup_changes (component-plan-state
	// invariant 5; req-task-plan-state AC-3.2).
	AttachTaskPlanCommand(ctx context.Context, lease taskops.TaskLease, request AttachPlanRequest) (AttachPlanResult, error)
	BindTaskApproval(ctx context.Context, id, headSHA string) error
	// RecordCheckStatusDeadline records a check-status deadline for head and
	// appends event in one transaction, unless the task already holds a
	// deadline for that head, which it leaves in place and appends nothing. It
	// reports whether it recorded one (req-review-gates-evidence AC-1.5).
	RecordCheckStatusDeadline(ctx context.Context, id, head string, deadline time.Time, event core.Event) (bool, error)
	// ClearCheckStatusDeadline clears a recorded deadline, keeps its head, and
	// reports whether one was set.
	ClearCheckStatusDeadline(ctx context.Context, id string) (bool, error)
	// EnqueueCheckStatusRetry enqueues the task's dispatch_task job so it reads
	// a check status that went unanswered. It enqueues only for an approved task
	// with the merge gate off, and reports whether it inserted a job: an active
	// job already holds the stream (component-durable-queue invariant 13).
	EnqueueCheckStatusRetry(ctx context.Context, id string) (bool, error)
	MarkTaskApprovalStale(ctx context.Context, id, approvedHeadSHA, newHeadSHA, scope, reason string) (bool, error)
	// AdvanceTaskRefreshHead moves a stale approval's refresh target to the
	// head most recently submitted for review, so the next refresh round
	// contracts the pushed fix rather than the head recorded when the
	// approval went stale. The same write clears a clean-rebase exemption,
	// which belongs to the recorded head alone (ClearedRefreshExemption;
	// req-review-gates-evidence AC-4.4). Re-advancing to the current refresh
	// head with no exemption is an idempotent no-op.
	AdvanceTaskRefreshHead(ctx context.Context, id, newHeadSHA string) error
	SkipTaskRefresh(ctx context.Context, id, newHeadSHA, reason string) error
	UpdateTaskClassification(ctx context.Context, id, class string) error
	EnsureTaskEnqueued(ctx context.Context, id string) error
	CreateJob(ctx context.Context, j core.Job) error
	UpdateJob(ctx context.Context, j core.Job) error
	ListJobs(ctx context.Context, taskID string) ([]core.Job, error)
	// ListJobPage returns one page of ListJobs and the task's job count. A
	// task outside the request's workspace reads as a task without jobs.
	ListJobPage(ctx context.Context, taskID string, page PageQuery) (JobPage, error)
	GetLatestJob(ctx context.Context, taskID string) (core.Job, bool, error)
	// WithTaskSideEffectLock serializes one workspace-scoped external side effect across
	// concurrent control-plane instances while its callback rechecks durable
	// state. Implementations must release the lock when the callback returns.
	WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error
	CreateIntervention(ctx context.Context, intervention core.Intervention) error
	// CancelTask atomically records the human intervention, closes the task,
	// and cancels every non-terminal work order.
	CancelTaskCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention) (core.Task, error)
	// MergeTaskAtGateCommand atomically completes a confirmed forge merge at
	// the merge_approval gate (DEC-64(1,7); component-task-lifecycle): it
	// records the approve intervention, binds approvedHead, appends the
	// merge.confirmed event, and applies intervention.merge. It refuses with
	// the typed transition error unless the task waits at merge_approval.
	MergeTaskAtGateCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention, approvedHead string, confirmed core.Event, final *core.TaskApproval) (core.Task, error)
	ListInterventions(ctx context.Context, taskID string) ([]core.Intervention, error)
	UpsertTranscript(ctx context.Context, transcript core.Transcript) error
	GetTranscript(ctx context.Context, jobID string) (core.Transcript, error)
	CreateSpecVersion(ctx context.Context, spec core.SpecVersion) (core.SpecVersion, error)
	GetSpecVersion(ctx context.Context, taskID string, version int) (core.SpecVersion, bool, error)
	GetLatestSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error)
	GetApprovedSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error)
	ApproveSpecVersion(ctx context.Context, taskID string, version int) error
	// AutoApproveSpecVersionIfUnapproved atomically approves the latest spec
	// version when the task is still waiting at plan_approval, version is still
	// latest, spec is unapproved, and no open plan risk order blocks approval.
	// It returns committed=false with nil error if any precondition no longer holds.
	AutoApproveSpecVersionIfUnapproved(ctx context.Context, taskID string, version int, payload map[string]any) (bool, error)
	// ApproveCratePlanCommand approves the plan of one task as a member of a
	// crate, in one transaction under the task's operation lock. It reads
	// membership, the plan state, the gate, and the latest plan version again
	// there, and writes nothing for a task that no longer qualifies
	// (req-task-plan-state AC-3.6). Under enforce it refuses with
	// *PlanRiskRatingOpenError while the version's risk order is open
	// (req-risk-based-review AC-4.8).
	ApproveCratePlanCommand(ctx context.Context, lease taskops.TaskLease, request CratePlanApprovalRequest) (CratePlanApprovalResult, error)
	ApproveSpecVersionAndMaterialize(ctx context.Context, taskID string, version int) ([]core.Task, error)
	// MaterializeApprovedSpecVersionAtGate materializes legacy blueprint
	// children under the task-operation lock only when the task still awaits
	// plan_approval, version is still the latest spec, and that version is
	// approved. It returns (nil, false, nil) as a no-op when any condition fails.
	MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error)
	ValidateTaskDependencies(ctx context.Context, dependencyIDs []string) error
	ListBlockingTaskIDs(ctx context.Context, taskID string) ([]string, error)
	ListDependentTaskIDs(ctx context.Context, taskID string) ([]string, error)
	ListDependencyBlockers(ctx context.Context, taskIDs []string) (map[string]DependencyBlockers, error)
	AddTaskDependency(ctx context.Context, request DependencyAdditionRequest) (DependencyAdditionResult, error)
	RemoveTaskDependency(ctx context.Context, request DependencyRemovalRequest) (DependencyRemovalResult, error)
	QueuePullRequestClose(context.Context, core.PullRequestClose) error
	GetPullRequestClose(context.Context, string) (core.PullRequestClose, bool, error)
	UpdatePullRequestClose(context.Context, core.PullRequestClose) error
	QueueGitHubLifecycle(ctx context.Context, lifecycle core.GitHubLifecycle) error
	GetGitHubLifecycle(ctx context.Context, taskID string) (core.GitHubLifecycle, bool, error)
	UpdateGitHubLifecycle(ctx context.Context, lifecycle core.GitHubLifecycle) error
	ReconcileGitHubLifecycles(ctx context.Context) (int, error)
	// CreateConflictFixCommand atomically admits one reason-coded conflict-fix
	// attempt and persists its redirect, task transition, job, work order, and
	// dispatch audit. A returned existing order is an idempotent success.
	CreateConflictFixCommand(ctx context.Context, lease taskops.TaskLease, request ConflictFixRequest) (ConflictFixResult, error)
	// ClaimBaseConflictCheck stamps base_conflict_checked_at on one submitted
	// work order in the selected workspace only while it is unset. True means
	// this caller owns the single pre-dispatch mergeability read for that head
	// (feature-bounded-automatic-recovery AR-4); updated_at is left alone.
	ClaimBaseConflictCheck(ctx context.Context, workOrderID string, at time.Time) (bool, error)
	RequestPlanRevisionCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, rationale string) (PlanRevisionRequestResult, error)
}

// WorkOrderStore owns the work-order and review-round contract.
type WorkOrderStore interface {
	CreateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder) error
	// CreateStageWorkOrder atomically creates one non-review stage job and work
	// order. It returns false when the same order already exists, making queue
	// redelivery and concurrent dispatch idempotent without a session lock.
	CreateStageWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, job core.Job, order core.WorkOrder) (bool, error)
	// CreateReviewRoundCommand and RetryReviewRoundCommand revalidate the
	// round's resolved seats in their task transaction and write its
	// review_round_seats record with its orders (feature-review-seat-minimum RS-2).
	CreateReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, taskID string, seats ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) error
	RetryReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, request ReviewRoundRetryRequest, seats ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) (ReviewRoundRetryResult, error)
	// AddReviewSeatsCommand adds operator seats to the latest open review
	// round with its record, ledger row, and review.seats_added event in one
	// task-serialized transaction (feature-review-seat-minimum RS-5).
	AddReviewSeatsCommand(ctx context.Context, lease taskops.TaskLease, request ReviewSeatAdditionRequest) (ReviewSeatAdditionResult, error)
	// ListReviewRoundSeats returns the selected workspace's round seat records
	// for a task, ordered by round; a task without records returns none.
	ListReviewRoundSeats(ctx context.Context, taskID string) ([]ReviewRoundSeats, error)
	RecoverInterruptedReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, request InterruptedReviewRecoveryRequest, queueTimeout time.Duration) (InterruptedReviewRecoveryResult, error)
	GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error)
	// GetWorkOrderWithoutSnapshots is GetWorkOrder without the
	// served-requirement and governance snapshots and without assignee
	// hydration: one order of the selected workspace, projected at read time,
	// with the same not-found answer (component-work-orders invariant 23).
	GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error)
	// GetWorkOrderGovernancePin returns one order's persisted governance pin
	// as core.GovernanceReferencePin projects it, or nil when the order holds
	// no pin, with GetWorkOrder's not-found answer. A durable backend resolves
	// the stored digest within the selected workspace and projects the
	// reference fields in its own read, so neither snapshot column and no
	// design body leaves the database. Element order is not part of the
	// contract, because core.ProjectGovernanceReferences orders the delivered
	// list. The stored pin is never changed (component-work-orders invariants
	// 20, 23, and 24).
	GetWorkOrderGovernancePin(ctx context.Context, id string) (*core.GovernanceSnapshot, error)
	// GetClaimDelivery returns what the claim that started attemptID saved for
	// its session, and false when that claim saved nothing. The record holds
	// IDs and sizes and no document text.
	GetClaimDelivery(ctx context.Context, workOrderID, attemptID string) (core.ClaimDelivery, bool, error)
	// GetDeliveryAuthority returns the identities of the requirement and
	// design versions that an order pinned, with GetWorkOrder's not-found
	// answer. A durable backend extracts them in its own read, so no snapshot
	// leaves the database.
	GetDeliveryAuthority(ctx context.Context, workOrderID string) (DeliveryAuthority, error)
	// GetLiveDeliveryMetadata returns the designs that GovernanceForTask
	// resolves for a repository and a task's active attachments, without
	// their content, and the count of the workspace's decisions. attached maps
	// each attached design to its attached version. A design that no longer
	// exists is left out, and a missing version is not found, as in
	// GovernanceForTask.
	GetLiveDeliveryMetadata(ctx context.Context, repository string, attached map[string]int) (DeliveryDesigns, error)
	// OtherWorkOrderHoldsSession reports whether an order other than
	// workOrderID, in the selected workspace, holds the non-empty sessionID
	// after read-time clock projection. An empty sessionID answers false
	// without a read. Every backend evaluates the predicate in its own read
	// and returns no order body (component-work-orders invariant 23).
	OtherWorkOrderHoldsSession(ctx context.Context, workOrderID, sessionID string) (bool, error)
	ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error)
	// ListLiveWorkOrders returns the workspace's orders whose stored state is
	// queued, claimed, stale, or timed out, projected at read time and ordered
	// as ListWorkOrders orders them. Every backend applies the state predicate
	// in its own read and returns no authority snapshot (component-work-orders,
	// Listing).
	ListLiveWorkOrders(ctx context.Context) ([]core.WorkOrder, error)
	ListLiveWorkOrderPage(ctx context.Context, query LiveWorkOrderQuery) ([]core.WorkOrder, int, error)
	// ListWorkOrdersForTasks returns the requested tasks' orders of the
	// selected workspace, projected at read time, without the served-requirement
	// and governance snapshots (component-work-orders invariant 23).
	ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error)
	// ListTaskWorkOrders projects the named task's lifecycle at read time and
	// omits authority snapshot bodies, as ListWorkOrdersForTasks does.
	ListTaskWorkOrders(ctx context.Context, taskID string) ([]core.WorkOrder, error)
	// ListTaskWorkOrdersStored returns persisted work-order states without
	// read-time clock projection. Dispatch stage holds use it so a dead claim
	// remains a hold until the order clock persists its expiry
	// (component-work-orders "Stages and order minting"; DEC-62). It returns no
	// authority snapshot (component-work-orders invariant 23).
	ListTaskWorkOrdersStored(ctx context.Context, taskID string) ([]core.WorkOrder, error)
	// ListTaskWorkOrdersSnapshot includes served-requirement and governance
	// snapshots for responses that expose those pinned bodies. Elapsed clocks
	// are projected without persisting lifecycle transitions.
	ListTaskWorkOrdersSnapshot(ctx context.Context, taskID string) ([]core.WorkOrder, error)
	// ListTaskWorkOrderAuditPins reports, by order ID, which pin bodies the
	// named task's orders hold, without reading either body. An order that
	// holds neither pin is absent. The task detail marks such an order
	// audit_available and serves no pin body (component-web-task-surfaces
	// invariant 22; component-work-orders invariant 23).
	ListTaskWorkOrderAuditPins(ctx context.Context, taskID string) (map[string]WorkOrderAuditPins, error)
	ListElapsedWorkOrderTaskIDs(ctx context.Context, now time.Time) ([]string, error)
	ApplyWorkOrderClock(ctx context.Context, lease taskops.TaskLease, taskID string, now time.Time) (int, error)
	ClaimWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error)
	// RecordWorkOrderClaimFailure adds one consecutive backend-failed claim
	// to the order's bounded record outside the failed claim transaction,
	// and ListWorkOrderClaimFailures reads the records of the given orders.
	// Each backend's claim transaction deletes the claimed order's record
	// (component-work-orders, Claim admission; component-persistence).
	RecordWorkOrderClaimFailure(ctx context.Context, workOrderID, errorClass string, at time.Time) (core.WorkOrderClaimFailure, error)
	ListWorkOrderClaimFailures(ctx context.Context, workOrderIDs []string) ([]core.WorkOrderClaimFailure, error)
	RedispatchWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, queueTimeout time.Duration) (core.WorkOrder, error)
	PreemptWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, request WorkOrderPreemptRequest) (WorkOrderPreemptResult, error)
	RecoverWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id, requestID, direction string, queueTimeout time.Duration, refreeze ...*RecoveryRefreeze) (core.WorkOrder, error)
	UpdateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, command ...core.WorkOrderCommand) error
	// ReportWorkOrderCommand applies a progress or usage report to the order
	// and its job as they are under the lock, and records the report's event
	// in the same write. It returns the updated order (component-work-orders
	// invariant 15).
	ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report WorkOrderReport) (core.WorkOrder, error)
	// SubmitImplementationCommand records an implementation submission and
	// completes the order's own job in one atomic write (component-work-orders).
	SubmitImplementationCommand(ctx context.Context, lease taskops.TaskLease, request ImplementationSubmission) (core.Job, error)
	// CompleteAdvisoryPolishSubmissionCommand atomically completes an in-scope
	// advisory-polish submission: either fast-closing to approved/merge_approval
	// (with transaction-time RiskAcceptanceHold) when verifyStage is false, or
	// arming polish_fast_close_active and advancing to StageVerify when true.
	CompleteAdvisoryPolishSubmissionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA string, verifyStage bool) (core.Task, error)
	// ClearAdvisoryPolishExemptionCommand atomically clears polish fast-close
	// state, sets durable polish_fallback_delta, emits
	// review.advisory_polish_exemption_cleared when reason is non-empty, and
	// optionally advances to nextStage.
	ClearAdvisoryPolishExemptionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA, reason string, nextStage core.Stage) (core.Task, error)
	QueueReviewPublication(ctx context.Context, publication core.ReviewPublication) error
	GetReviewPublication(ctx context.Context, reviewWorkOrderID string) (core.ReviewPublication, error)
	UpdateReviewPublication(ctx context.Context, publication core.ReviewPublication) error
	ReconcileReviewPublications(ctx context.Context) (int, error)
	// ListAutomaticPublicationRetries lists failed GitHub-issue and review
	// publications due for their once-per-window automatic re-enqueue (AR-5).
	ListAutomaticPublicationRetries(ctx context.Context, now time.Time) ([]AutomaticPublicationRetry, error)
	// AutomaticPublicationRetryCommand re-checks one retry in its transaction,
	// moves it failed->retrying, stamps it, records the automatic event, and
	// enqueues its job. It reports false when the row is no longer due.
	AutomaticPublicationRetryCommand(ctx context.Context, lease taskops.TaskLease, retry AutomaticPublicationRetry, now time.Time) (bool, error)
	AcceptReviewDecisionCommand(ctx context.Context, lease taskops.TaskLease, decision core.ReviewDecision) error
	ListSeatApprovalCoverage(ctx context.Context, taskID string) ([]core.SeatApprovalCoverage, error)
	ListTaskFindings(ctx context.Context, taskID string) ([]core.FindingLedgerEntry, error)
	RecordFindingDispositionsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, dispositions []core.FindingDisposition) error
	AdjudicateFindingsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, adjudications []core.FindingAdjudication, approveIfCleared bool) (core.Task, error)
	RenewWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, lease time.Duration) (core.WorkOrder, error)
	ReleaseWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, release core.WorkOrderRelease) (core.WorkOrder, error)
	// CancelPlanRevisionWorkOrderCommand retires the exact released
	// implementation order when the operator approves plan re-entry.
	CancelPlanRevisionWorkOrderCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID, attemptID string) (core.WorkOrder, error)
}

// DocumentStore owns the document and decision contract.
type DocumentStore interface {
	// ListRequirementDeliveryEventsForTasks batches only the ordered task
	// context, aggregate review-round, and merge events used by
	// requirement-delivery classification. Each payload holds only the keys
	// that ProjectRequirementDeliveryPayload keeps; a durable backend may
	// return a key that the stored payload lacks as JSON null. A requested
	// task that is unknown, outside the workspace, or without such events is
	// absent from the map (component-lineage; component-task-lifecycle).
	ListRequirementDeliveryEventsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.Event, error)
	// ListMonitorPullRequestEventsForTasks returns only pull_request.opened events
	// in the current workspace, ordered by time and ID per task. Empty IDs
	// return an empty map without a database read.
	ListMonitorPullRequestEventsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.Event, error)
	ListLatestPullRequestEventsForTasks(ctx context.Context, taskIDs []string) (map[string]core.Event, error)
	// MonitorOriginsForTasks returns, for each requested task whose source is
	// monitor:<kind>, the earliest observation linked to it whose kind equals
	// that source kind, by created_at and then identity, in the current
	// workspace. A task without one has no entry; empty IDs return an empty
	// map without a database read (component-monitor-drift).
	MonitorOriginsForTasks(ctx context.Context, taskIDs []string) (map[string]monitor.ObservationRecord, error)
	ListDocumentEventPage(ctx context.Context, kind core.LineageNodeType, id string, query DocumentEventQuery) (DocumentEventPage, error)
	ListRequirementEvents(ctx context.Context, requirementID string) ([]core.Event, error)
	AcknowledgeRequirementStaleness(ctx context.Context, acknowledgment core.RequirementStalenessAcknowledgment) (core.RequirementStalenessAcknowledgment, error)
	// Requirements are living intent documents: versioned and confirmed, never
	// gated. CreateRequirement commits the document and its
	// first proposed version together; nothing becomes current intent until
	// ConfirmRequirementVersion records an operator's confirmation.
	CreateRequirement(ctx context.Context, requirement core.Requirement, first core.RequirementVersion) (core.Requirement, core.RequirementVersion, error)
	GetRequirement(ctx context.Context, id string) (core.Requirement, error)
	ListRequirements(ctx context.Context, includeArchived bool) ([]core.Requirement, error)
	// The document window reads below each serve one page of the unpaged read
	// of the same rows, in that read's order, with the count of every row the
	// read selects. A separate statement counts, so a write between the two
	// can make the page newer than its count. On an error they return no row
	// and no count (DEC-197 rule 5; component-http-api).
	ListRequirementPage(ctx context.Context, includeArchived bool, page PageQuery) ([]core.Requirement, int, error)
	ArchiveRequirement(ctx context.Context, id, actor string, supersededBy []string) error
	RestoreRequirement(ctx context.Context, id, actor string) error
	ProposeRequirementVersion(ctx context.Context, version core.RequirementVersion) (core.RequirementVersion, error)
	ConfirmRequirementVersion(ctx context.Context, requirementID string, version int, expectedCurrentVersion ...int) (core.Requirement, core.RequirementVersion, error)
	DismissRequirementVersion(ctx context.Context, requirementID string, version int) (core.Requirement, core.RequirementVersion, error)
	GetRequirementVersion(ctx context.Context, requirementID string, version int) (core.RequirementVersion, error)
	ListRequirementVersions(ctx context.Context, requirementID string) ([]core.RequirementVersion, error)
	ListRequirementVersionPage(ctx context.Context, requirementID string, page PageQuery) ([]core.RequirementVersion, int, error)
	ProposeRequirementServes(ctx context.Context, blueprintTaskID, requirementID string, source core.RequirementServesSource, confirm bool) (core.RequirementServesLink, error)
	ConfirmRequirementServes(ctx context.Context, blueprintTaskID, requirementID string) (core.RequirementServesLink, error)
	DismissRequirementServes(ctx context.Context, blueprintTaskID, requirementID string) (core.RequirementServesLink, error)
	ListRequirementServes(ctx context.Context) ([]core.RequirementServesLink, error)
	CreateReferenceDocument(ctx context.Context, document core.ReferenceDocument, version core.ReferenceDocumentVersion) (core.ReferenceDocument, core.ReferenceDocumentVersion, error)
	SupersedeReferenceDocument(ctx context.Context, documentID string, version core.ReferenceDocumentVersion) (core.ReferenceDocumentVersion, error)
	GetReferenceDocument(ctx context.Context, documentID string) (core.ReferenceDocument, error)
	ListReferenceDocuments(ctx context.Context, includeDeleted bool) ([]core.ReferenceDocument, error)
	ListReferenceDocumentPage(ctx context.Context, includeDeleted bool, page PageQuery) ([]core.ReferenceDocument, int, error)
	ListReferenceDocumentVersions(ctx context.Context, documentID string) ([]core.ReferenceDocumentVersion, error)
	// ListReferenceDocumentVersionPage returns ErrNotFound when the document
	// has no version, as ListReferenceDocumentVersions does. A page past the
	// end of a document that has versions is empty and no error.
	ListReferenceDocumentVersionPage(ctx context.Context, documentID string, page PageQuery) ([]core.ReferenceDocumentVersion, int, error)
	GetReferenceDocumentVersion(ctx context.Context, documentID string, version int) (core.ReferenceDocumentVersion, error)
	ListReferenceDocumentEvents(ctx context.Context, documentID string) ([]core.Event, error)
	DeleteReferenceDocument(ctx context.Context, documentID string) error
	RecordReferenceDocumentConsulted(ctx context.Context, documentID string, version int, sessionID string) error
	CreateSystemDesign(ctx context.Context, document core.SystemDesign, first core.SystemDesignVersion) (core.SystemDesign, core.SystemDesignVersion, error)
	GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error)
	ListSystemDesigns(ctx context.Context, includeArchived bool) ([]core.SystemDesign, error)
	ListSystemDesignPage(ctx context.Context, includeArchived bool, page PageQuery) ([]core.SystemDesign, int, error)
	ArchiveSystemDesign(ctx context.Context, id, actor string, supersededBy []string) error
	RestoreSystemDesign(ctx context.Context, id, actor string) error
	CloseArchivedSystemDesignDrift(ctx context.Context) error

	ProposeSystemDesignVersion(ctx context.Context, version core.SystemDesignVersion) (core.SystemDesignVersion, error)
	ConfirmSystemDesignVersion(ctx context.Context, documentID string, version int, expectedCurrentVersion ...int) (core.SystemDesign, core.SystemDesignVersion, error)
	DismissSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error)
	GetSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesignVersion, error)
	ListSystemDesignVersions(ctx context.Context, documentID string) ([]core.SystemDesignVersion, error)
	ListSystemDesignVersionPage(ctx context.Context, documentID string, page PageQuery) ([]core.SystemDesignVersion, int, error)
	ListSystemDesignEvents(ctx context.Context, documentID string) ([]core.Event, error)
	ListGovernanceDesigns(ctx context.Context, repository string) ([]core.GovernanceDesignContext, error)
	// ListActiveSystemDesignDriftCounts is the metadata-only projection of the
	// whole workspace; it must not materialize monitor history.
	ListActiveSystemDesignDriftCounts(ctx context.Context) (map[string]int, error)
	// ListPageDesignDriftCounts is ListActiveSystemDesignDriftCounts for the
	// named designs only, which the System Design collection reads for one
	// page. No ID selects no design.
	ListPageDesignDriftCounts(ctx context.Context, designIDs []string) (map[string]int, error)
	RecordSystemDesignConsulted(ctx context.Context, documentID string, version int, sessionID, workOrderID string) error
	ProposeDecision(ctx context.Context, decision core.Decision) (core.Decision, error)
	ConfirmDecision(ctx context.Context, id string) (core.Decision, error)
	DismissDecision(ctx context.Context, id string) (core.Decision, error)
	// AdoptDecision records the calling person as the owner of a factory
	// decision. It keeps the author and never changes the decision's effect.
	AdoptDecision(ctx context.Context, id string) (core.Decision, error)
	// SetDecisionScope replaces the requirements and code paths of a decision
	// in effect for the calling person and records the old and new links. It
	// changes no other field and opens no supersession record. A repeat with
	// the same links returns the decision unchanged and records nothing.
	SetDecisionScope(ctx context.Context, id string, links core.DecisionLinks) (core.Decision, error)
	// RecordTaskDecision stores a pending factory decision under the live plan
	// or implementation claim that the request names. It takes effect only when
	// the task merges.
	RecordTaskDecision(ctx context.Context, request TaskDecisionRequest) (core.Decision, error)
	// ListTaskPendingDecisions returns the factory decisions that wait for the
	// task to merge or close, in numeric order and without their supersession
	// records. A merge reads it, so it selects no other decision.
	ListTaskPendingDecisions(ctx context.Context, taskID string) ([]core.Decision, error)
	// GetTaskDecisionState reads what a merge needs to judge the task's pending
	// decisions: the modes, the decisions that need a person's confirmation,
	// the ones that a passed review judged, and the pending ones themselves.
	GetTaskDecisionState(ctx context.Context, taskID string) (TaskDecisionState, error)
	// WithDecisionReplaceLocks runs fn while it holds the workspace's decision
	// policy lock and then the replacement lock of each decision, taken in the
	// given order. The caller holds taskID's
	// side-effect lock. The number of decisions never changes how many
	// connections the call holds.
	WithDecisionReplaceLocks(ctx context.Context, taskID string, decisionIDs []string, fn func(context.Context) error) error
	// ActivateInitialDecision stores a factory choice and puts it into effect.
	// It is for the server's Build start alone and no route reaches it.
	ActivateInitialDecision(ctx context.Context, decision core.Decision) (core.Decision, error)
	GetDecision(ctx context.Context, id string) (core.Decision, error)
	ListDecisions(ctx context.Context) ([]core.Decision, error)
	// ListDecisionPage also loads the supersession records of the page's
	// decisions, on every backend. The filter narrows both the page and its
	// total; the zero filter selects every decision of the workspace.
	ListDecisionPage(ctx context.Context, page PageQuery, filter DecisionPageFilter) ([]core.Decision, int, error)
	// ListDecisionCitations derives every pair of a workspace decision and a
	// live requirement or System Design document whose current confirmed
	// version names it as a whole token, in bounded batches and ordered as
	// core.SortDecisionCitations orders them. A backend evaluates membership
	// in the database and returns only the pair's metadata, never a document
	// body (component-document-corpus, Decision citations;
	// req-document-operating-surfaces AC-8.5).
	ListDecisionCitations(ctx context.Context) ([]core.DecisionCitation, error)
	// ListDecisionCitationPage reads one page of the citations that
	// core.DeriveDecisionCitations states for the workspace, in the order of
	// core.SortDecisionCitations, and counts all of them. A backend evaluates
	// membership, order, and the page in the database, in one statement for
	// the rows and then one for the count, so the count can include a write
	// that the rows precede. A failure returns no row and no count (DEC-197
	// rule 5; component-document-corpus).
	ListDecisionCitationPage(ctx context.Context, page PageQuery) ([]core.DecisionCitation, int, error)
	DismissDecisionSupersessionSweep(ctx context.Context, decisionID, documentTier, documentID string) (core.DecisionSupersessionSweepEntry, error)
	// ListPendingProposals normalizes unresolved proposals across the
	// requirement, System Design, and decision tiers (REQ-1, AC-1.2).
	ListPendingProposals(ctx context.Context) ([]core.PendingProposal, error)
	// ListPendingProposalsForDocuments returns pending requirement and
	// System Design revisions of the named documents from any origin, for
	// authority-conflict citations. Empty IDs never select the global queue.
	ListPendingProposalsForDocuments(ctx context.Context, documentIDs []string) ([]core.PendingProposal, error)
	// PendingProposalsProjection returns the workspace proposal queue together
	// with the exact task-attention count without materializing the general task,
	// activity, or work-order list projections (REQ-1, REQ-3).
	PendingProposalsProjection(ctx context.Context) (PendingProposalsProjection, error)
	// PendingProposalsProjectionPage serves one page of the pending document
	// proposals in ListPendingProposals order, with the count of every one of
	// them. A task_context proposal is in neither: it is work on its task, so
	// its task states it. It fails as the document window reads above do
	// (DEC-197 rule 5; component-http-api).
	PendingProposalsProjectionPage(ctx context.Context, page PageQuery) ([]core.PendingProposal, int, error)
	// CountOperatorAttention counts the tasks in the inbox's decisions band,
	// not every task satisfying TaskNeedsAttention (req-operator-next-action
	// AC-2.7).
	CountOperatorAttention(ctx context.Context) (int, error)
}

// PlanningStore owns the planning-session, bundle and artifact contract.
type PlanningStore interface {
	CreatePlanningBundle(ctx context.Context, bundle core.PlanningBundle) (core.PlanningBundle, error)
	GetPlanningBundle(ctx context.Context, id string) (core.PlanningBundle, error)
	ListPlanningBundles(ctx context.Context) ([]core.PlanningBundle, error)
	// The planning window reads each serve one page of the unpaged read of the
	// same rows, in that read's order, with the count of every row the read
	// selects. A separate statement counts, so a write between the two can
	// make the page newer than its count. On an error they return no row and
	// no count (DEC-197 rule 5; component-http-api).
	ListPlanningBundlePage(ctx context.Context, page PageQuery) ([]core.PlanningBundle, int, error)
	ApprovePlanningBundle(ctx context.Context, id string) (core.PlanningBundle, error)
	RejectPlanningBundle(ctx context.Context, id string) (core.PlanningBundle, error)
	// Planning sessions are durable chats that produce at most one artifact and
	// grant no approval authority over it.
	CreatePlanningSession(ctx context.Context, session core.PlanningSession) (core.PlanningSession, error)
	GetPlanningSession(ctx context.Context, id string) (core.PlanningSession, error)
	ListPlanningSessions(ctx context.Context) ([]core.PlanningSession, error)
	ListPlanningSessionPage(ctx context.Context, page PageQuery) ([]core.PlanningSession, int, error)
	PinPlanningSessionRepo(ctx context.Context, sessionID, repo, revision string) (core.PlanningSession, error)
	RecordPlanningExplorationTokens(ctx context.Context, sessionID string, tokens int) (core.PlanningSession, error)
	AppendPlanningMessage(ctx context.Context, message core.PlanningMessage) (core.PlanningMessage, error)
	ListPlanningMessages(ctx context.Context, sessionID string) ([]core.PlanningMessage, error)
	// ListPlanningMessagePage reads a session that does not exist as one
	// without messages, as ListPlanningMessages does.
	ListPlanningMessagePage(ctx context.Context, sessionID string, page PageQuery) ([]core.PlanningMessage, int, error)
	// WithPlanningSessionRun claims a dedicated per-session run lock without
	// waiting. A competing live run returns ErrPlanningSessionRunConflict before
	// either run can append a user message. Finalize and abandon retain their
	// separate terminal-outcome lock so abandonment can stop model work between
	// planning steps.
	WithPlanningSessionRun(ctx context.Context, sessionID string, fn func(context.Context) error) error
	// WithPlanningSessionFinalization serializes the complete produced-artifact
	// write path against abandonment and invokes fn only while the session is
	// active. Implementations must release the lock when fn returns.
	WithPlanningSessionFinalization(ctx context.Context, sessionID string, fn func(context.Context) error) error
	FinalizePlanningSession(ctx context.Context, request PlanningFinalizeRequest) (core.PlanningSession, error)
	// AbandonPlanningSession closes a session that produced nothing. A
	// finalized session cannot be abandoned; that would strand its lineage.
	AbandonPlanningSession(ctx context.Context, sessionID string, reason ...string) (core.PlanningSession, error)
	CreateArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error)
	CreateTaskWithAttachments(context.Context, core.Task, []string, TaskContextInput, []ArtifactUpload) error
	RepairArtifactMetadata(context.Context, ArtifactRepairRequest) (ArtifactRepairResult, error)
	GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error)
	GetArtifactForPlanningSession(ctx context.Context, id, sessionID string) (core.Artifact, []byte, error)
	ListArtifacts(ctx context.Context) ([]core.Artifact, error)
	// ListArtifactPage returns one page of the ListArtifacts rows with the
	// count of all of them. A row is one link, or the artifact alone when it
	// has none, so an artifact with two owners is two rows. Equal creation
	// time, ID, and role fall back to the task, requirement, and planning
	// session, so a page boundary never moves (DEC-197 rule 5;
	// component-http-api).
	ListArtifactPage(ctx context.Context, page PageQuery) ([]core.Artifact, int, error)
	ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error)
}

// LineageStore owns the lineage graph contract.
type LineageStore interface {
	ListLineageLinks(ctx context.Context) ([]core.LineageLink, error)
	LineageNodeExists(ctx context.Context, node core.LineageNode) (bool, error)
	// ListLineageNeighborhood returns the bounded, workspace-scoped links the
	// shared walk from all roots examines under budget, so a traversal of them
	// equals a traversal of every workspace link (component-lineage).
	ListLineageNeighborhood(ctx context.Context, roots []core.LineageNode, budget core.LineageTraversalBudget) ([]core.LineageLink, error)
	// ListRequirementDeliveryLineage returns a bounded, workspace-scoped,
	// directed delivery closure. Only requirement -> task|blueprint `serves`,
	// blueprint -> blueprint_version `versions`, and blueprint_version -> task
	// `materializes` edges are eligible.
	ListRequirementDeliveryLineage(ctx context.Context, requirementID string, budget core.LineageTraversalBudget) ([]core.LineageLink, error)
	ListRequirementDeliveryLineageByRequirement(ctx context.Context, requirementIDs []string, budget core.LineageTraversalBudget) (map[string][]core.LineageLink, error)
	// ListLineageNodeRecords resolves label data only for the supplied bounded
	// graph nodes. Implementations must not replace this with workspace-wide
	// entity scans.
	ListLineageNodeRecords(ctx context.Context, nodes []core.LineageNode) (map[core.LineageNode]LineageNodeRecord, error)
	// ListLineageNodeStatuses resolves status only for the supplied bounded
	// graph nodes, with a fixed set of batched reads (component-lineage). A
	// document node reads only its document row; a version node reads only
	// its own version row. Nodes without a record are absent from the result.
	ListLineageNodeStatuses(ctx context.Context, nodes []core.LineageNode) (map[core.LineageNode]core.LineageNodeStatus, error)
	// ListLineageKindLinks returns at most query.Limit valid workspace links
	// of query.Kind at the query's nodes, leaving them or with Inbound
	// entering them, whose far endpoint has query.FarType, ordered by
	// core.SortLineageKindLinks. It reads only the named nodes' links.
	ListLineageKindLinks(ctx context.Context, query core.LineageKindLinkQuery) ([]core.LineageLink, error)
	// ListLineageContextRecords resolves the bounded task outcomes and current
	// confirmed requirement documents used by agent context assembly. It must
	// read only the supplied graph nodes and avoid per-node queries.
	ListLineageContextRecords(ctx context.Context, nodes []core.LineageNode) (LineageContextRecords, error)
	RebuildLineage(ctx context.Context, request core.LineageRebuildRequest) (core.LineageRebuildResult, error)
}

// ActivityStore owns the event and activity projection contract.
type ActivityStore interface {
	AppendEvent(ctx context.Context, event core.Event) error
	// ListEvents returns the per-task ledger ordered by event time, then ID.
	ListEvents(ctx context.Context, taskID string) ([]core.Event, error)
	ListClaimEventsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.Event, error)
	// ListEventPage returns one page of ListEvents and the task's event count.
	// A task outside the request's workspace reads as a task without events.
	ListEventPage(ctx context.Context, taskID string, page PageQuery) (EventPage, error)
	// ListCompactEvents returns the ListEvents rows and order with the
	// governance and served-requirement snapshot bodies left out of every
	// work_order.* object payload before the rows leave the database. It is
	// the ledger read for consumers that decode no snapshot body
	// (component-task-lifecycle invariants 51 and 53).
	ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error)
	// ListTaskContextEvents returns the task context fold's event kinds — the
	// four attachment kinds — in ListEvents order with the compact payload
	// projection, so a single-task context read never transfers the task's
	// unrelated history (component-task-lifecycle invariant 53).
	ListTaskContextEvents(ctx context.Context, taskID string) ([]core.Event, error)
	// ListTaskDesignContextEvents returns only the design attachment,
	// removal, and skip kinds, TaskDesignContextEventKinds, in ListEvents
	// order with the compact payload, so a delivery that folds
	// TaskDesignProvenance never transfers the task's whole timeline
	// (component-work-orders invariant 24).
	ListTaskDesignContextEvents(ctx context.Context, taskID string) ([]core.Event, error)
	// ListFactoryActs returns the workspace factory log, newest first, after the
	// Go filter. The query may only narrow candidates.
	ListFactoryActs(ctx context.Context, since time.Time, limit int) ([]nextaction.Act, error)
	// ListRecoveryActPage returns one page of the workspace's system recovery
	// acts, newest first by (at, id), and the count the query selects.
	ListRecoveryActPage(ctx context.Context, query RecoveryActQuery) (RecoveryActPage, error)
	// ListEventsAfter treats a nonzero afterID as an anchor event owned by the
	// requested task and workspace and returns the events strictly after its
	// (at, id) tuple in ascending (at, id) order. Zero starts at the beginning.
	// A missing or foreign anchor returns ErrEventAnchorNotFound; readers never
	// compare numeric IDs alone (component-persistence; DEC-39).
	ListEventsAfter(ctx context.Context, taskID string, afterID int64) ([]core.Event, error)
	// ReadTaskEventStream returns one bounded (at, id)-ordered page whose
	// events are recorded at or after Since and sort strictly after After.
	// Live streams use overlapping pages to reconcile delayed visibility.
	ReadTaskEventStream(ctx context.Context, query TaskEventStreamQuery) (TaskEventStreamPage, error)
	// ReadTaskEventWindow returns one bounded window of a task-event traversal
	// from a single consistent read view (component-mcp-investigation-reads).
	ReadTaskEventWindow(ctx context.Context, query TaskEventWindowQuery) (TaskEventWindow, error)
	CountEvents(ctx context.Context, taskID, kind string) (int, error)
	// CountEventsSinceHumanIntervention counts task events of the given kind
	// recorded after the latest human intervention on the task — the check-in
	// window since the last human intervention. With no human intervention it counts all events
	// of that kind.
	CountEventsSinceHumanIntervention(ctx context.Context, taskID, kind string) (int, error)
	ListActivityMarkers(ctx context.Context) ([]ActivityMarker, error)
	ListActivityMarkersForTasks(ctx context.Context, taskIDs []string) ([]ActivityMarker, error)
	ActivityValidationReader
	ActivityInputReader
}

// StoreMetadata owns the store metadata contract.
type StoreMetadata interface {
	IsDurable() bool
}

// UnscopedActivityStore is an explicit compatibility capability for the
// in-memory store. Production stores must use the workspace-scoped page path.
type UnscopedActivityStore interface {
	SupportsUnscopedActivity() bool
}

// ActivityMarker contains only the changing fields needed by the activity
// index plus narrow review lifecycle diagnostics. Full job and event histories
// are still loaded only for one selected task.
type ActivityMarker struct {
	TaskID                    string
	LatestStage               core.Stage
	LastEventAt               time.Time
	LastEventID               int64
	ForgeFailure              *ForgeFailure
	ReviewDiagnostics         []ReviewVerdictDiagnostic
	ReviewRecovery            *ReviewRecoveryState
	InterruptedReviewRecovery *InterruptedReviewRecoveryState
	Stalled                   *StalledState
	UserChangesRequested      bool
}

func NewMemory() Store {
	return NewMemoryWithConfig(nil)
}

// NewMemoryWithConfig gives the volatile store the same repository contract as
// the durable store. Blueprint materialization must validate and resolve each
// SUB repository from workspace configuration.
func NewMemoryWithConfig(cfg *config.Config) Store {
	repositories := map[string]map[string]string{}
	if cfg != nil {
		repositories[cfg.Workspace] = map[string]string{}
		for _, repo := range cfg.Repos {
			repositories[cfg.Workspace][repo.Name] = repo.Base
		}
	}
	return &memory{
		changes:                     changes.NewHub(),
		tasks:                       map[string]core.Task{},
		repositories:                repositories,
		dependencies:                map[string]map[string]struct{}{},
		jobs:                        map[string][]core.Job{},
		events:                      map[string][]core.Event{},
		lineage:                     newMemoryLineage(),
		interventions:               map[string][]core.Intervention{},
		transcripts:                 map[string]core.Transcript{},
		specs:                       map[string][]core.SpecVersion{},
		workOrders:                  map[string]core.WorkOrder{},
		governanceSnapshots:         map[string][]byte{},
		publications:                map[string]core.ReviewPublication{},
		github:                      map[string]core.GitHubLifecycle{},
		requirements:                map[memoryScopedKey]core.Requirement{},
		requirementVersions:         map[memoryScopedKey][]core.RequirementVersion{},
		taskContextProposals:        map[string]core.TaskContextProposal{},
		referenceDocuments:          map[memoryScopedKey]core.ReferenceDocument{},
		referenceDocumentVersions:   map[memoryScopedKey][]core.ReferenceDocumentVersion{},
		systemDesigns:               map[memoryScopedKey]core.SystemDesign{},
		systemDesignVersions:        map[memoryScopedKey][]core.SystemDesignVersion{},
		decisions:                   map[memoryScopedKey]core.Decision{},
		decisionSupersessionSweeps:  map[memoryDecisionSweepKey]core.DecisionSupersessionSweepEntry{},
		planningSessions:            map[memoryScopedKey]core.PlanningSession{},
		planningBundles:             map[memoryScopedKey]core.PlanningBundle{},
		planningMessages:            map[memoryScopedKey][]core.PlanningMessage{},
		artifacts:                   map[memoryArtifactKey]memoryArtifact{},
		workspaceMembers:            map[memoryScopedKey]bool{},
		workspaceMemberRoles:        map[memoryScopedKey]core.WorkspaceRole{},
		recoveries:                  map[string]struct{}{},
		reviewRetries:               map[string]memoryReviewRoundRetry{},
		reviewRoundSeats:            map[string]memoryReviewRoundSeats{},
		reviewSeatAdditions:         map[string]memoryReviewSeatAddition{},
		interruptedReviewRecoveries: map[string]memoryInterruptedReviewRecovery{},
		setupChanges:                map[string]memorySetupChange{},
		preemptions:                 map[string]memoryWorkOrderPreemption{},
		claimFailures:               map[string]core.WorkOrderClaimFailure{},
		claimDeliveries:             map[memoryClaimDeliveryKey]core.ClaimDelivery{},
		dependencyAdditions:         map[string]memoryDependencyAddition{},
		dependencyRemovals:          map[string]memoryDependencyRemoval{},
		monitorObservations:         map[string]monitor.ObservationRecord{},
		monitorDrift:                map[string]monitor.Drift{},
		monitorActivity:             map[string][]monitor.Activity{},
		monitorRepositories:         map[string]monitor.RepositoryStatus{},
		monitorTips:                 map[string]string{},
		requirementInsightHeadlines: map[memoryScopedKey]RequirementInsightHeadline{},
		taskActivity:                map[string]memoryTaskActivity{},
	}
}

// memoryScopedKey keys workspace-scoped corpora so the in-memory store honours
// the same isolation the Postgres store enforces with a composite primary key.
type memoryScopedKey struct {
	workspace string
	id        string
}

type memoryDecisionSweepKey struct {
	workspace    string
	decisionID   string
	documentTier string
	documentID   string
}

type memory struct {
	// changes publishes this store's committed change notices; staged, when
	// set, holds the notices of a staged copy until it is installed
	// (component-persistence, Change notices).
	changes                *changes.Hub
	staged                 *[]changes.Notice
	documentationEvidence  map[memoryScopedKey]map[string]core.DocumentationGateEvidence
	riskRatings            map[memoryScopedKey][]core.RiskRating
	riskOrders             map[string]memoryRiskOrder
	claimIdentities        map[memoryScopedKey][]ClaimIdentity
	taskApprovals          map[memoryScopedKey][]core.TaskApproval
	reviewPolicyStatuses   map[memoryScopedKey]map[string]core.ReviewPolicyStatus
	verificationDeliveries map[string]core.VerificationDelivery
	verificationRows       map[string]VerificationRow
	implementerUploads     map[memoryUploadKey]memoryImplementerUpload
	repositoryInstalls     map[memoryScopedKey][]core.RepositoryInstallTask
	readClockPolicy        func(workspace string) (config.RecoveryPolicy, time.Duration, error)
	// readTrustedAuthors and operateGatesLocked answer the review acceptance
	// edge's live trust reads under m.mu (component-risk-review invariant
	// 19). The volatile backend sets them over its stored workspace
	// configuration and membership bindings. A raw memory store has no
	// membership boundary and leaves them nil, so it trusts no named author,
	// as EvaluateTaskApprovals does for a store without that boundary.
	readTrustedAuthors func(workspace, repo string) ([]string, error)
	operateGatesLocked func(workspace, userID string) bool
	// companionAssigneeLocked reads the live state of an assigned Companion
	// connection under m.mu. The volatile backend sets it over its
	// Companion tables. A raw memory store keeps no connections and leaves
	// it nil, so it refuses every connection as an assignee and reads an
	// assigned connection as unavailable (component-companions invariants 2
	// and 10).
	companionAssigneeLocked func(workspace, companionID string) CompanionClaimState
	// workOrderTokenAuthorityLocked reads a work-order token's live authority
	// under m.mu. The volatile backend sets it over its accounts and role
	// bindings. A raw memory store keeps no accounts and leaves it nil, so a
	// bound request finds no token there.
	workOrderTokenAuthorityLocked func(binding WorkOrderTokenBinding) (WorkOrderTokenAuthority, bool)
	mu                            sync.RWMutex
	tasks                         map[string]core.Task
	// crates holds crate records by workspace and crate ID
	// (component-crates). Membership lives on each task's Crate.
	crates map[memoryScopedKey]Crate
	// crateBriefings holds one stored briefing per workspace and crate
	// (component-crates invariant 29).
	crateBriefings map[memoryScopedKey]CrateBriefing
	repositories   map[string]map[string]string
	dependencies   map[string]map[string]struct{}
	jobs           map[string][]core.Job
	events         map[string][]core.Event
	// replyLinks holds every reply link, revoked ones included, by
	// workspace and link ID (component-reply-links).
	replyLinks map[memoryScopedKey]ReplyLinkRecord
	// timelineReads counts ListEvents copies of a whole task timeline, which
	// the compact and context reads also make, so a test can prove that a
	// narrow read never copies one (component-work-orders invariant 24).
	timelineReads atomic.Int64
	lineage       *memoryLineage
	interventions map[string][]core.Intervention
	transcripts   map[string]core.Transcript
	specs         map[string][]core.SpecVersion
	workOrders    map[string]core.WorkOrder
	// workOrderTokens holds work-order tokens by the hex of their digest, and
	// workOrderTokensByOrder lists each order's digests, so a claim or a
	// revocation reads only its own order's tokens.
	workOrderTokens             map[string]WorkOrderToken
	workOrderTokensByOrder      map[memoryScopedKey][]string
	taskFindings                map[string]map[string]core.FindingLedgerEntry
	seatCoverage                map[memoryScopedKey]map[int]core.SeatApprovalCoverage
	governanceSnapshots         map[string][]byte
	publications                map[string]core.ReviewPublication
	pullRequestCloses           map[string]core.PullRequestClose
	github                      map[string]core.GitHubLifecycle
	requirements                map[memoryScopedKey]core.Requirement
	requirementVersions         map[memoryScopedKey][]core.RequirementVersion
	taskContextProposals        map[string]core.TaskContextProposal
	referenceDocuments          map[memoryScopedKey]core.ReferenceDocument
	referenceDocumentVersions   map[memoryScopedKey][]core.ReferenceDocumentVersion
	systemDesigns               map[memoryScopedKey]core.SystemDesign
	systemDesignVersions        map[memoryScopedKey][]core.SystemDesignVersion
	decisions                   map[memoryScopedKey]core.Decision
	decisionModes               map[memoryDecisionModeKey]core.DecisionMode
	decisionConfirmations       map[memoryScopedKey]bool
	decisionReviews             map[memoryScopedKey][]DecisionReview
	decisionSupersessionSweeps  map[memoryDecisionSweepKey]core.DecisionSupersessionSweepEntry
	planningSessions            map[memoryScopedKey]core.PlanningSession
	planningBundles             map[memoryScopedKey]core.PlanningBundle
	planningMessages            map[memoryScopedKey][]core.PlanningMessage
	artifacts                   map[memoryArtifactKey]memoryArtifact
	artifactRepairs             map[memoryScopedKey]ArtifactRepairReceipt
	workspaceMembers            map[memoryScopedKey]bool
	workspaceMemberRoles        map[memoryScopedKey]core.WorkspaceRole
	recoveries                  map[string]struct{}
	reviewRetries               map[string]memoryReviewRoundRetry
	reviewRoundSeats            map[string]memoryReviewRoundSeats
	reviewSeatAdditions         map[string]memoryReviewSeatAddition
	interruptedReviewRecoveries map[string]memoryInterruptedReviewRecovery
	setupChanges                map[string]memorySetupChange
	preemptions                 map[string]memoryWorkOrderPreemption
	claimFailures               map[string]core.WorkOrderClaimFailure
	claimDeliveries             map[memoryClaimDeliveryKey]core.ClaimDelivery
	dependencyAdditions         map[string]memoryDependencyAddition
	dependencyRemovals          map[string]memoryDependencyRemoval
	monitorObservations         map[string]monitor.ObservationRecord
	monitorDrift                map[string]monitor.Drift
	monitorRepositories         map[string]monitor.RepositoryStatus
	monitorTips                 map[string]string
	monitorActivity             map[string][]monitor.Activity
	requirementInsightHeadlines map[memoryScopedKey]RequirementInsightHeadline
	nextMonitorActivityID       int64
	nextEventID                 int64
	lifecycleAudits             map[string]*memoryLifecycleAudit
	lifecycleAuditSeeds         int64
	nextReviewID                int64
	taskActivity                map[string]memoryTaskActivity
	taskLocks                   sync.Map
}

func (m *memory) SupportsUnscopedActivity() bool { return true }

func (m *memory) IsDurable() bool { return false }

func workspaceOrDefault(ctx context.Context, fallback string) string {
	if workspace, ok := WorkspaceFromContext(ctx); ok && workspace != "" {
		return workspace
	}
	return fallback
}

func (m *memory) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	workspace, _ := WorkspaceFromContext(ctx)
	return m.withTaskSideEffectLock(ctx, workspace, taskID, fn)
}

// memoryTaskLockOwner marks, in a callback context, that this store holds
// the side-effect lock of one workspace and task.
type memoryTaskLockOwner struct {
	store     *memory
	workspace string
	task      string
}

type memoryTaskLockOwnerKey struct{}

// withTaskSideEffectLock takes the workspace and task side-effect lock and
// marks the callback context as its owner, so a synchronous nested call with
// that context reuses the lock and only the outer owner unlocks, as the SQL
// stores' task-operation locks do. Ownership names this store, workspace,
// and task only and never leaves the callback. A caller never waits for
// this lock while it holds m.mu.
func (m *memory) withTaskSideEffectLock(ctx context.Context, workspace, taskID string, fn func(context.Context) error) error {
	owner := memoryTaskLockOwner{store: m, workspace: workspace, task: taskID}
	for held, _ := ctx.Value(memoryTaskLockOwnerKey{}).([]memoryTaskLockOwner); len(held) > 0; held = held[1:] {
		if held[0] == owner {
			return fn(ctx)
		}
	}
	value, _ := m.taskLocks.LoadOrStore("task/"+workspace+"/"+taskID, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	held, _ := ctx.Value(memoryTaskLockOwnerKey{}).([]memoryTaskLockOwner)
	owned := append(append([]memoryTaskLockOwner{}, held...), owner)
	return fn(context.WithValue(ctx, memoryTaskLockOwnerKey{}, owned))
}

// claimBindingRefusalLocked applies a present claim binding to a memory
// write that targets taskID and, when it names one, jobID, under m.mu.
func (m *memory) claimBindingRefusalLocked(ctx context.Context, taskID, jobID string) error {
	binding, bound := ClaimBindingFromContext(ctx)
	if !bound {
		return nil
	}
	current, ok := m.workOrders[binding.WorkOrderID]
	if !ok {
		return fmt.Errorf("work order %s: %w", binding.WorkOrderID, ErrNotFound)
	}
	return ClaimBindingTargetRefusal(ctx, binding, current, taskID, jobID)
}

func (m *memory) AppendEvent(ctx context.Context, event core.Event) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[event.TaskID]; !ok {
		return fmt.Errorf("task %s not found", event.TaskID)
	}
	if err := m.claimBindingRefusalLocked(ctx, event.TaskID, event.JobID); err != nil {
		return err
	}
	if event.JobID != "" {
		job, _, ok := m.findJobLocked(event.JobID)
		if !ok || job.TaskID != event.TaskID {
			return fmt.Errorf("job %s does not belong to task %s", event.JobID, event.TaskID)
		}
	}
	m.appendEventLocked(ctx, event)
	return nil
}

func (m *memory) ListEvents(_ context.Context, taskID string) ([]core.Event, error) {
	m.timelineReads.Add(1)
	m.mu.RLock()
	defer m.mu.RUnlock()
	events := append([]core.Event(nil), m.events[taskID]...)
	sort.Slice(events, func(i, j int) bool {
		if events[i].At.Equal(events[j].At) {
			return events[i].ID < events[j].ID
		}
		return events[i].At.Before(events[j].At)
	})
	return events, nil
}

func (m *memory) ListFactoryActs(ctx context.Context, since time.Time, limit int) ([]nextaction.Act, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	var events []core.Event
	for id, task := range m.tasks {
		if task.Workspace != workspace {
			continue
		}
		events = append(events, m.events[id]...)
	}
	return SelectFactoryActs(events, since, limit), nil
}

func (m *memory) CountEvents(_ context.Context, taskID, kind string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, event := range m.events[taskID] {
		if event.Kind == kind {
			count++
		}
	}
	return count, nil
}

func (m *memory) CountEventsSinceHumanIntervention(_ context.Context, taskID, kind string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.countEventsSinceHumanInterventionLocked(taskID, kind), nil
}

func (m *memory) countEventsSinceHumanInterventionLocked(taskID, kind string) int {
	var since time.Time
	for _, intervention := range m.interventions[taskID] {
		if intervention.ActorRole == core.ActorHuman && intervention.At.After(since) {
			since = intervention.At
		}
	}
	count := 0
	for _, event := range m.events[taskID] {
		if event.Kind == kind && event.At.After(since) {
			count++
		}
	}
	return count
}

func (m *memory) ListActivityMarkers(ctx context.Context) ([]ActivityMarker, error) {
	markers, _, err := m.activityMarkersAt(ctx, time.Now().UTC())
	return markers, err
}

// activityMarkersAt folds every task's marker from one order projection at
// now and returns that projection, so the Board's input read and the marker
// read share one order selection and one instant (component-web-task-surfaces
// invariant 19).
func (m *memory) activityMarkersAt(ctx context.Context, now time.Time) ([]ActivityMarker, []core.WorkOrder, error) {
	orders := m.workOrdersAt(now)
	var implementTaskIDs []string
	seenImplementTask := map[string]bool{}
	for _, order := range orders {
		if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && !seenImplementTask[order.TaskID] {
			implementTaskIDs = append(implementTaskIDs, order.TaskID)
			seenImplementTask[order.TaskID] = true
		}
	}
	blockersByTask, err := m.ListDependencyBlockers(ctx, implementTaskIDs)
	if err != nil {
		return nil, nil, err
	}
	ordersByTask := make(map[string][]core.WorkOrder)
	for _, order := range orders {
		ordersByTask[order.TaskID] = append(ordersByTask[order.TaskID], withDependencyBlockers(order, blockersByTask[order.TaskID]))
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	markers := make([]ActivityMarker, 0, len(m.tasks))
	for id, task := range m.tasks {
		summary := m.taskActivity[id]
		marker := ActivityMarker{TaskID: id, LastEventAt: summary.lastEventAt, LastEventID: summary.lastEventID}
		if summary.lastEventAt.IsZero() {
			marker.LastEventAt = task.CreatedAt
		}
		if summary.latestClaimStage != "" {
			marker.LatestStage = core.Stage(summary.latestClaimStage)
		} else if summary.latestJobStage != "" {
			marker.LatestStage = core.Stage(summary.latestJobStage)
		}
		marker.ForgeFailure = LatestForgeFailure(m.events[id])
		marker.ReviewDiagnostics = ReviewVerdictDiagnostics(ordersByTask[id], m.events[id], now)
		marker.ReviewRecovery = ReviewRecoveryNeeded(ordersByTask[id], m.events[id])
		marker.InterruptedReviewRecovery = InterruptedReviewRecoveryNeeded(task, CurrentReviewOrders(ordersByTask[id], m.events[id]), m.events[id])
		marker.Stalled = StalledTask(ordersByTask[id])
		marker.UserChangesRequested = UserRequestChangesPending(m.events[id])
		markers = append(markers, marker)
	}
	sort.Slice(markers, func(i, j int) bool { return markers[i].TaskID < markers[j].TaskID })
	return markers, orders, nil
}

func (m *memory) ListActivityMarkersForTasks(ctx context.Context, taskIDs []string) ([]ActivityMarker, error) {
	markers, err := m.ListActivityMarkers(ctx)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(taskIDs))
	for _, taskID := range taskIDs {
		wanted[taskID] = true
	}
	result := make([]ActivityMarker, 0, len(taskIDs))
	for _, marker := range markers {
		if wanted[marker.TaskID] {
			result = append(result, marker)
		}
	}
	return result, nil
}

// ClaimBinding names the claim a claim tool acts under: the order, its
// session, and its run:<owner> claimant. The work-order service binds it to
// the context of each claim act after it judged the caller
// (claimBoundOrder), and every backend checks a present binding on the
// order it reads under the same mutex, row lock, or task lock as the write
// or replay read it guards (component-mcp-protocol v48 invariant 8). The
// caller's connection comes from the context actor, never from the binding.
// A read or write with no binding follows its old path exactly.
type ClaimBinding struct {
	WorkOrderID string
	SessionID   string
	ClaimantID  string
}

type claimBindingKey struct{}

// WithClaimBinding binds the claim acts made with the returned context to
// binding.
func WithClaimBinding(ctx context.Context, binding ClaimBinding) context.Context {
	return context.WithValue(ctx, claimBindingKey{}, binding)
}

// ClaimBindingFromContext returns the binding WithClaimBinding set.
func ClaimBindingFromContext(ctx context.Context) (ClaimBinding, bool) {
	binding, ok := ctx.Value(claimBindingKey{}).(ClaimBinding)
	return binding, ok
}

type claimCommandBindingKey struct{}

// WithClaimCommandBinding binds only the claim commands made with the
// returned context, never its data writes: a claim command on the bound
// order (ClaimCommandRefusal) judges the caller with the binding, while an
// AppendEvent, UpdateJob, CreateArtifact, UpsertTranscript, or order update
// made with the same context follows its unbound path. The review verdict
// uses it, because the decision reaches the store through dispatch together
// with independent factory actions (enqueue, policy status, automatic
// merge) that take no caller binding (component-mcp-protocol v48
// invariant 8).
func WithClaimCommandBinding(ctx context.Context, binding ClaimBinding) context.Context {
	return context.WithValue(ctx, claimCommandBindingKey{}, binding)
}

// ClaimCommandRefusal is the one check every claim command (renewal and its
// acknowledgement, release, plan revision, submission, verdict, and risk
// rating) runs on the order it locked, before any of its branches,
// replays and acknowledgements included (component-mcp-protocol v48
// invariant 8). With a claim binding (WithClaimBinding, or
// WithClaimCommandBinding for that order) it is ClaimBindingRefusal, which
// compares the bound session, the bound credential-derived run:<owner>
// claimant, and the calling connection with the locked row. A command with
// no binding keeps its old check, ClaimCallerRefusal, exactly.
func ClaimCommandRefusal(ctx context.Context, current core.WorkOrder) error {
	if binding, bound := ClaimBindingFromContext(ctx); bound {
		return ClaimBindingRefusal(ctx, binding, current)
	}
	if binding, bound := ctx.Value(claimCommandBindingKey{}).(ClaimBinding); bound && binding.WorkOrderID == current.ID {
		return ClaimBindingRefusal(ctx, binding, current)
	}
	return ClaimCallerRefusal(ctx, current)
}

// ClaimBindingRefusal is the shared store check of a bound claim act: the
// order read under the backend's lock must be the bound order with the
// bound session and claimant, and the caller in ctx must satisfy its claim
// attribution (ClaimCallerRefusal).
func ClaimBindingRefusal(ctx context.Context, binding ClaimBinding, current core.WorkOrder) error {
	if binding.SessionID == "" || current.ID != binding.WorkOrderID || current.SessionID != binding.SessionID || current.ClaimantID != binding.ClaimantID {
		return ErrWorkOrderClaimUnauthorized
	}
	return ClaimCallerRefusal(ctx, current)
}

// ClaimBindingTargetRefusal is ClaimBindingRefusal for a write that names a
// task and, optionally, a job: the write must target the bound order's task
// and, when it names a job, the order's job.
func ClaimBindingTargetRefusal(ctx context.Context, binding ClaimBinding, current core.WorkOrder, taskID, jobID string) error {
	if err := ClaimBindingRefusal(ctx, binding, current); err != nil {
		return err
	}
	if taskID != current.TaskID || (jobID != "" && jobID != current.JobID) {
		return ErrWorkOrderClaimUnauthorized
	}
	return nil
}

// TranscriptClaimRefusal judges a claim-bound transcript write for job jobID
// against current, the order the backend read under its lock or transaction.
// Beyond the shared binding check, the order must own the job and be claimed
// with a live lease or submitted.
func TranscriptClaimRefusal(ctx context.Context, claim ClaimBinding, jobID string, current core.WorkOrder, now time.Time) error {
	switch current.State {
	case core.WorkOrderTimedOut:
		return ErrWorkOrderTimedOut
	case core.WorkOrderStale:
		return ErrWorkOrderStale
	case core.WorkOrderCancelled:
		return ErrWorkOrderCancelled
	case core.WorkOrderClaimed:
		if !current.LeaseExpiresAt.After(now) {
			return Refusef("work order lease expired")
		}
	case core.WorkOrderSubmitted:
	default:
		return Refusef("work order %s is not claimed", claim.WorkOrderID)
	}
	if current.JobID != jobID {
		return ErrWorkOrderClaimUnauthorized
	}
	return ClaimBindingRefusal(ctx, claim, current)
}

func (m *memory) UpsertTranscript(ctx context.Context, transcript core.Transcript) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return err
	}
	job, _, ok := m.findJobLocked(transcript.JobID)
	if !ok {
		return fmt.Errorf("job %s not found", transcript.JobID)
	}
	if claim, bound := ClaimBindingFromContext(ctx); bound {
		current, found := m.workOrders[claim.WorkOrderID]
		if !found {
			return fmt.Errorf("work order %s: %w", claim.WorkOrderID, ErrNotFound)
		}
		if err := TranscriptClaimRefusal(ctx, claim, job.ID, current, time.Now().UTC()); err != nil {
			return err
		}
	}
	if transcript.CreatedAt.IsZero() {
		transcript.CreatedAt = time.Now().UTC()
	}
	if artifactID := strings.TrimPrefix(transcript.URI, "artifact://"); artifactID != transcript.URI {
		task := m.tasks[job.TaskID]
		key := memoryArtifactKey{workspace: task.Workspace, id: artifactID}
		if artifact, exists := m.artifacts[key]; exists {
			hasExplicitAudit := false
			for _, link := range artifact.links {
				hasExplicitAudit = hasExplicitAudit || link.TaskID == job.TaskID && link.Role == core.ArtifactRoleGeneratedAudit
			}
			for i := range artifact.links {
				if !hasExplicitAudit && artifact.links[i].TaskID == job.TaskID && artifact.links[i].Role.ModelInputEligible() {
					artifact.links[i].Role = core.ArtifactRoleGeneratedAudit
				}
			}
			m.artifacts[key] = artifact
		}
	}
	m.transcripts[transcript.JobID] = transcript
	m.appendEventLocked(ctx, core.Event{
		TaskID: job.TaskID, JobID: job.ID, Kind: "transcript.persisted",
		Payload: core.JSONPayload(map[string]any{"uri": transcript.URI, "redaction_stats": transcript.RedactionStats}),
	})
	return nil
}

func (m *memory) GetTranscript(_ context.Context, jobID string) (core.Transcript, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	transcript, ok := m.transcripts[jobID]
	if !ok {
		return core.Transcript{}, fmt.Errorf("transcript for job %s not found", jobID)
	}
	return transcript, nil
}

type memoryAuditTimeKey struct{}

// WithMemoryAuditTimeForTest gives the memory store one fixed time for the
// automatic event and work-order times that it writes under ctx. JSON drops the
// trailing zeros of a time, so two fixtures that read the real clock can differ
// in size. Reads always use the real clock.
func WithMemoryAuditTimeForTest(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, memoryAuditTimeKey{}, at)
}

// memoryAuditTime returns the fixture time that a test bound to ctx, or the
// real time for every other caller.
func memoryAuditTime(ctx context.Context) time.Time {
	if at, ok := ctx.Value(memoryAuditTimeKey{}).(time.Time); ok {
		return at.UTC()
	}
	return time.Now().UTC()
}

// appendEventLocked records one event under the held mutex. Every mutating
// entry point checks RequireActor before it changes any state, so a missing
// actor here is a programming error, never a silent default
// (component-persistence, Actor context).
func (m *memory) appendEventLocked(ctx context.Context, event core.Event) {
	actor, err := RequireActor(ctx)
	if err != nil {
		panic(fmt.Errorf("volatile event %q reached the ledger without an actor check: %w", event.Kind, err))
	}
	if event.ActorID == "" {
		event.ActorID = actor.ID
	}
	if event.ActorRole == "" {
		event.ActorRole = actor.Role
	}
	if event.At.IsZero() {
		event.At = memoryAuditTime(ctx)
	}
	if event.Payload == nil {
		event.Payload = core.JSONPayload(struct{}{})
	}
	m.nextEventID++
	event.ID = m.nextEventID
	m.events[event.TaskID] = append(m.events[event.TaskID], event)
	NoteCommittedTaskEvent(ctx, event)
	workspace := workspaceOrDefault(ctx, "")
	if event.TaskID != "" {
		if task, ok := m.tasks[event.TaskID]; ok {
			workspace = task.Workspace
		}
	}
	if event.TaskID != "" {
		// Published while the mutation holds the mutex, so a subscriber's
		// read waits for the mutation to finish.
		m.raiseLocked(changes.Notice{Workspace: workspace, Kind: changes.Task, TaskID: event.TaskID})
	} else if WorkspaceEventRaisesNotice(event.Kind) {
		// A document proposal or membership event raises its workspace
		// notice under the same mutex (DEC-140(3)).
		m.raiseLocked(changes.Notice{Workspace: workspace, Kind: changes.Workspace})
	}
	m.raiseEventDeadlineLocked(workspace, event)
	projection := projectLineageEvent(workspace, event)
	for _, link := range projection.Suppresses {
		m.lineage.remove(lineageLinkKey(link))
	}
	for _, link := range projection.Links {
		if _, exists := m.lineage.get(lineageLinkKey(link)); !exists {
			m.lineage.put(link)
		}
	}
	if event.Kind != TaskHistoryCorrected {
		m.refreshMemoryTaskActivityLocked(event.TaskID)
	}
}

type memoryTaskActivity struct {
	lastEventAt      time.Time
	lastEventID      int64
	latestJobStage   string
	latestClaimStage string
}

func (m *memory) refreshMemoryTaskActivityLocked(taskID string) {
	if strings.TrimSpace(taskID) == "" {
		return
	}
	if m.taskActivity == nil {
		m.taskActivity = map[string]memoryTaskActivity{}
	}
	task, ok := m.tasks[taskID]
	if !ok {
		delete(m.taskActivity, taskID)
		return
	}
	summary := memoryTaskActivity{lastEventAt: task.CreatedAt}
	if latest, ok := latestTaskActivity(m.events[taskID]); ok {
		summary.lastEventAt, summary.lastEventID = latest.At, latest.ID
	}
	var newestJob *core.Job
	for i := range m.jobs[taskID] {
		job := m.jobs[taskID][i]
		if newestJob == nil || jobActivityNewer(job, *newestJob) {
			job := job
			newestJob = &job
		}
	}
	if newestJob != nil {
		summary.latestJobStage = string(newestJob.Stage)
	}
	var newestClaim *core.WorkOrder
	for _, order := range m.workOrders {
		if order.TaskID != taskID || order.State != core.WorkOrderClaimed {
			continue
		}
		if newestClaim == nil || claimActivityNewer(order, *newestClaim) {
			order := order
			newestClaim = &order
		}
	}
	if newestClaim != nil {
		summary.latestClaimStage = string(newestClaim.Stage)
	}
	m.taskActivity[taskID] = summary
}

func jobActivityNewer(a, b core.Job) bool {
	aZero, bZero := a.StartedAt.IsZero(), b.StartedAt.IsZero()
	if aZero != bZero {
		return aZero
	}
	if !aZero && !a.StartedAt.Equal(b.StartedAt) {
		return a.StartedAt.After(b.StartedAt)
	}
	return a.ID > b.ID
}

func claimActivityNewer(a, b core.WorkOrder) bool {
	aZero, bZero := a.ExecutionStartedAt.IsZero(), b.ExecutionStartedAt.IsZero()
	if aZero != bZero {
		return !aZero
	}
	if !aZero && !a.ExecutionStartedAt.Equal(b.ExecutionStartedAt) {
		return a.ExecutionStartedAt.After(b.ExecutionStartedAt)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}
