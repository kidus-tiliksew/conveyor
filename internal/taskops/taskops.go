// Package taskops is Conveyor's serialized lifecycle command plane. Callers
// issue a closed canonical command; only the plane can mint the capability
// required by lifecycle store mutators (component-task-lifecycle).
package taskops

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TaskLease proves that a lifecycle write was admitted through Plane.Perform.
// Its fields and constructor are intentionally private so code outside this
// package cannot forge permission to mutate a task projection (component-task-lifecycle).
type TaskLease struct {
	taskID  string
	command string
	seal    *leaseSeal
}

type leaseSeal struct{}

// ValidFor lets store implementations reject a zero, copied-for-another-task,
// or otherwise invalid capability without exposing a constructor.
func (l TaskLease) ValidFor(taskID string) bool {
	return l.seal != nil && l.taskID == taskID
}

// ValidForCommand additionally binds a capability to one canonical lifecycle
// command, preventing a callback admitted for one operation from invoking a
// different guarded writer.
func (l TaskLease) ValidForCommand(taskID, command string) bool {
	return l.ValidFor(taskID) && l.command == command
}

// ExecuteWorkOrder is the typed admission boundary for store-specific
// work-order payloads. The command-bound lease exists only for the duration of
// apply and cannot be forged by callers outside this package.
func ExecuteWorkOrder[T any](ctx context.Context, backend Backend, taskID string, command core.WorkOrderCommand, apply func(TaskLease) (T, error)) (T, error) {
	var zero T
	if backend == nil {
		return zero, fmt.Errorf("taskops plane requires a backend")
	}
	if taskID == "" || command == "" {
		return zero, fmt.Errorf("taskops work-order task id and command are required")
	}
	if apply == nil {
		return zero, fmt.Errorf("taskops work-order command handler is required")
	}
	return apply(TaskLease{taskID: taskID, command: string(command), seal: &leaseSeal{}})
}

// DecisionBatch holds the pending decisions that one submission records and the
// claim that permits them. Its server caller fills it from the live claim.
type DecisionBatch struct {
	WorkOrderID, SessionID, ClaimantID string
	Decisions                          []core.Decision
}

// Command is the typed task-lifecycle command envelope. Kind is restricted by
// the canonical machine; stage fields are projections carried by the commands
// that advance, bounce, redirect, or recover the pipeline.
type Command struct {
	Kind          core.TaskCommand
	NextStage     core.Stage
	RecoveryStage core.Stage
	ProjectStages bool
	// Failure fields let a recovery command persist existing dispatch.failed
	// evidence in the same transaction as its lifecycle transition.
	// dispatch.fail_final records it before its task.state_changed event.
	FailureMessage string
	Attempt        int
	MaxAttempts    int
	// FailureJobID names the queue job whose last attempt failed. With it,
	// dispatch.fail_final records the failure only when the task's history
	// holds none for that job (component-durable-queue rule 9).
	FailureJobID string
	// PlanState, when set, moves the task's plan state in the same
	// transaction as the lifecycle transition and appends
	// task.plan_state_changed with its cause (component-plan-state
	// invariant 3; req-task-plan-state REQ-3).
	PlanState *PlanStateMove
	// PlanVersion, when set with a PlanState move into plan awaiting
	// approval, records this plan version as the task's next version in the
	// same transaction, before the move. The backend numbers it, records its
	// spec.version_created event, and creates its risk order when the need
	// decision calls for one, so a submitted plan, its plan-state move, and
	// its risk order commit together (req-task-plan-state AC-1.2;
	// req-risk-based-review AC-4.7; component-plan-state invariant 9).
	PlanVersion *core.SpecVersion
	// Decisions, when set beside PlanVersion, records the pending decisions of
	// the session that submits the plan. They commit with the version or not
	// at all.
	Decisions *DecisionBatch
	// TriageProceed makes the backend choose Kind, NextStage, and
	// RecoveryStage from core.TriageProceedStep of the plan state it reads
	// under the task-operation lock, replacing the caller's values. A plan
	// act committed while triage ran therefore decides the proceed step
	// (component-plan-state invariant 5; req-task-plan-state AC-1.1, AC-3.2).
	TriageProceed bool
	// FinalApproval, when set on a command that completes a merge
	// (intervention.merge, merge.confirm, merge.recover), records that
	// person's approval of the merged head in the same transaction, so the
	// approval that completes an enforcing task's count is written exactly
	// when the confirmed merge completes and never on a failed one
	// (req-risk-based-review AC-8.7; req-review-gates-evidence AC-1.3).
	FinalApproval *core.TaskApproval
	// Bypass, when set on merge.confirm or merge.recover, appends
	// merge.bypass_recorded in the transaction that completes an enforcing
	// task's observed merge whose risk requirements were unmet at the merged
	// head. The task completes once, so the record is appended once per task
	// and head. A command carrying it credits no approval
	// (req-risk-based-review AC-10.3; component-submission-merge invariant
	// 66).
	Bypass *core.MergeBypass
	// ApprovedPlanVersion, when > 0, makes a plan-approval completion command
	// conditional under the task-operation lock: before transitioning, the store
	// requires that (a) the task still awaits plan_approval, (b) the latest spec
	// version equals ApprovedPlanVersion, and (c) that version is approved. When
	// any condition fails, the command is a no-op returning the current task.
	ApprovedPlanVersion int
	// GateRefresh, set only on refresh.review from awaiting_human at the
	// merge_approval gate, marks the reviewed head stale in the same
	// transaction as the transition: the stale pair, the refresh scope, the
	// new reviewed head, and one approval.stale event commit with the state
	// change, the gate clearing, the stage, and the queue write. It binds no
	// approved head. The backend rechecks the gate and the reviewed head
	// under the task-operation lock, and a task that moved on is a no-op
	// (req-review-gates-evidence AC-4.7; DEC-185(3)).
	GateRefresh *GateRefresh
}

// GateRefresh is the stale mark a refresh started at the merge_approval gate
// commits with its transition. Baseline is the reviewed head the gate
// offered; Head is the pull request head that replaced it.
type GateRefresh struct {
	Baseline string
	Head     string
	Scope    string
	Reason   string
}

// PlanStateMove is the plan-state move a lifecycle command commits with its
// transition. A task already at To records no move.
type PlanStateMove struct {
	To    core.PlanState
	Cause core.PlanStateCause
	// Recorded is true when the same act records a new plan version, so the
	// plan risk effects treat it as a replacement even when the state stays.
	Recorded bool
}

// WorkOrderMetadataCommand admits updates to progress/cost fields that do not
// move the canonical lifecycle state.
const WorkOrderMetadataCommand core.WorkOrderCommand = "order.metadata"

// SetupChangeCommand identifies the atomic frozen-policy exception write span
// (DEC-47, DEC-43; component-task-lifecycle). The span may contain canonical
// order.create and order.cancel transitions, but it is admitted as one
// transaction so the frozen policy, verify/review handoff orders, projections,
// and events cannot commit independently. Execution-setup reassignment through
// this span is retired (DEC-56).
const SetupChangeCommand = "task.setup.change"

// PlanApprovalCommand identifies the guarded approval of one crate member's
// plan. Its span records the version approval, the intervention, the
// plan-state move, and, at the plan_approval gate, the
// intervention.approve_spec transition in one transaction
// (req-task-plan-state AC-3.6; component-plan-state invariant 3).
const PlanApprovalCommand = "task.plan.approve"

// ExecutePlanApproval admits one store-specific plan approval to the command
// plane with a command-bound lease. It runs the same post-commit hooks as
// Perform, because the write can leave the plan_approval gate.
func ExecutePlanApproval[T any](ctx context.Context, backend Backend, taskID string, apply func(context.Context, TaskLease) (T, error)) (T, error) {
	var zero T
	if backend == nil {
		return zero, fmt.Errorf("taskops plane requires a backend")
	}
	if taskID == "" {
		return zero, fmt.Errorf("taskops plan-approval task id is required")
	}
	if apply == nil {
		return zero, fmt.Errorf("taskops plan-approval command handler is required")
	}
	ctx, companionDone := companionWatch(ctx, CompanionPointGate, taskID)
	ctx, done := watch(ctx, taskID)
	result, err := apply(ctx, TaskLease{taskID: taskID, command: PlanApprovalCommand, seal: &leaseSeal{}})
	done(err)
	companionDone(err)
	return result, err
}

// SetAssigneeCommand is the serialized, capability-protected task assignment
// write. Assignment affects claim eligibility only and never task state.
const SetAssigneeCommand = "task.assignee.set"

// RequestChangesCommand is the serialized user-sourced changes-requested
// bounce. It deliberately reuses the persisted redirect action and canonical
// awaiting -> queued lifecycle edge, and re-queues the implement order like
// any other order: it writes no hold (DEC-125(3); component-task-lifecycle).
const RequestChangesCommand = "task.request_changes"

type RequestChanges struct {
	TaskID     string
	JobID      string
	Feedback   string
	MaxBounces int
}

func (p *Plane) RequestChanges(ctx context.Context, request RequestChanges) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	if request.TaskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	backend, ok := p.backend.(interface {
		RequestChangesCommand(context.Context, TaskLease, RequestChanges) (core.Task, error)
	})
	if !ok {
		return core.Task{}, fmt.Errorf("taskops backend does not support request changes")
	}
	// The request closes the gate below the bounce limit. At the limit the gate
	// stays open, and the hook reads that from the committed transition.
	ctx, companionDone := companionWatch(ctx, CompanionPointGate, request.TaskID)
	ctx, done := watch(ctx, request.TaskID)
	task, err := backend.RequestChangesCommand(ctx, TaskLease{taskID: request.TaskID, command: RequestChangesCommand, seal: &leaseSeal{}}, request)
	done(err)
	companionDone(err)
	return task, err
}

// RejectKitChangeCommand is the serialized rejection of a change to approved
// verification kits. It has its own command because the ordinary request for
// changes stays at the merge gate, and this one leaves the approved state.
const RejectKitChangeCommand = "task.reject_kit_change"

// KitChangeRejection names exactly the change that the person read.
type KitChangeRejection struct {
	TaskID       string
	JobID        string
	PullRequest  int
	BaseSHA      string
	HeadSHA      string
	ChangeDigest string
	Reason       string
	MaxBounces   int
}

// RejectKitChange sends the task back with the person's reason, or to the
// limit gate when its repeat corrections are used up.
func (p *Plane) RejectKitChange(ctx context.Context, request KitChangeRejection) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	if request.TaskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	backend, ok := p.backend.(interface {
		RejectKitChangeCommand(context.Context, TaskLease, KitChangeRejection) (core.Task, error)
	})
	if !ok {
		return core.Task{}, fmt.Errorf("taskops backend does not support kit change rejection")
	}
	ctx, companionDone := companionWatch(ctx, CompanionPointGate, request.TaskID)
	ctx, done := watch(ctx, request.TaskID)
	task, err := backend.RejectKitChangeCommand(ctx, TaskLease{taskID: request.TaskID, command: RejectKitChangeCommand, seal: &leaseSeal{}}, request)
	done(err)
	companionDone(err)
	return task, err
}

// SetAssignee sets, changes, or clears the task's one assignee: a member
// in assigneeUserID, or a Companion connection in the optional trailing
// assigneeCompanionID (component-task-lifecycle invariant 26). Both empty
// clears. The backend refuses both nonempty; more than one trailing value is
// refused here.
func (p *Plane) SetAssignee(ctx context.Context, taskID, assigneeUserID string, assigneeCompanionID ...string) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	if taskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	if len(assigneeCompanionID) > 1 {
		return core.Task{}, fmt.Errorf("taskops assignment takes at most one companion connection ID")
	}
	companionID := ""
	if len(assigneeCompanionID) == 1 {
		companionID = assigneeCompanionID[0]
	}
	backend, ok := p.backend.(interface {
		SetTaskAssigneeCommand(context.Context, TaskLease, string, string, string) (core.Task, error)
	})
	if !ok {
		return core.Task{}, fmt.Errorf("taskops backend does not support assignment")
	}
	ctx, done := watch(ctx, taskID)
	ctx, companionDone := companionWatch(ctx, CompanionPointAssignment, taskID)
	note := &committedAssignmentNote{}
	ctx = context.WithValue(ctx, committedAssignmentKey{}, note)
	task, err := backend.SetTaskAssigneeCommand(ctx, TaskLease{taskID: taskID, command: SetAssigneeCommand, seal: &leaseSeal{}}, taskID, assigneeUserID, companionID)
	// The assignment is committed when the write succeeded, and when only
	// the backend's read after the commit failed (CommittedAssignmentError).
	// Its hook runs before the watch ends, so the assignee's subscription is
	// recorded before notification routing evaluates this write
	// (component-operator-notifications invariant 17; req-operator-
	// notifications AC-5.3). A refusal or rollback runs no hook.
	var committed *CommittedAssignmentError
	switch {
	case err == nil:
		// A backend that reads the task after its commit notes the
		// committed assignment first (NoteCommittedAssignment): the hook
		// uses that identity, so a concurrent clear or reassignment that
		// lands before the read cannot hide the committed assignee. The
		// caller still receives the task the backend returned.
		hookTask := task
		if committedTask, noted := note.get(); noted {
			hookTask = committedTask
		}
		// An assignment that changed nothing committed no write, so it
		// subscribes no one and keeps an earlier opt-out
		// (component-operator-notifications invariant 17).
		if !note.isUnchanged() {
			runAssignmentHook(ctx, hookTask)
		}
		done(nil)
		companionDone(nil)
	case errors.As(err, &committed):
		runAssignmentHook(ctx, committed.Task)
		// The write is committed; only the read after it failed. The watch
		// evaluates the committed write, after the subscription attempt, as
		// for a success, and the caller still receives the read error
		// (component-operator-notifications invariants 13 and 17). The
		// Companion wakeup follows the committed write the same way.
		done(nil)
		companionDone(nil)
	default:
		// A refusal or rollback: the watch evaluates nothing.
		done(err)
		companionDone(err)
	}
	return task, err
}

type committedAssignmentKey struct{}

// committedAssignmentNote holds the assignment that one SetAssignee call's
// write committed, as its backend notes it.
type committedAssignmentNote struct {
	mu        sync.Mutex
	task      core.Task
	noted     bool
	unchanged bool
}

func (n *committedAssignmentNote) get() (core.Task, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.task, n.noted
}

func (n *committedAssignmentNote) isUnchanged() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.unchanged && !n.noted
}

// NoteUnchangedAssignment records, for the SetAssignee call whose context
// ctx is, that its backend found the requested assignee already in place
// and wrote nothing. The plane then runs no assignment hook for the call.
// A backend calls it on every store when the requested identity equals the
// stored one. Outside a SetAssignee call it does nothing.
func NoteUnchangedAssignment(ctx context.Context) {
	note, ok := ctx.Value(committedAssignmentKey{}).(*committedAssignmentNote)
	if !ok {
		return
	}
	note.mu.Lock()
	defer note.mu.Unlock()
	note.unchanged = true
}

// NoteCommittedAssignment records, for the SetAssignee call whose context
// ctx is, the task identity and assignee its write committed. A backend
// that reads the task after its transaction calls it right after the commit
// of a changed assignment, so the assignment hook receives the committed
// assignee rather than the later read (component-operator-notifications
// invariant 17; req-operator-notifications AC-5.3). Outside a SetAssignee
// call it does nothing.
func NoteCommittedAssignment(ctx context.Context, task core.Task) {
	note, ok := ctx.Value(committedAssignmentKey{}).(*committedAssignmentNote)
	if !ok {
		return
	}
	note.mu.Lock()
	defer note.mu.Unlock()
	note.task, note.noted = task, true
}

// CommittedAssignmentError reports an assignment that committed, followed by
// a failed read of the task after the commit. Task names the committed task,
// its workspace, and its committed assignee. The error text and every
// errors.Is or errors.As match are those of Err, so a caller answers it as
// before.
type CommittedAssignmentError struct {
	Task core.Task
	Err  error
}

func (e *CommittedAssignmentError) Error() string { return e.Err.Error() }
func (e *CommittedAssignmentError) Unwrap() error { return e.Err }

// AssignmentHook runs after an assignment commits, with the committed task,
// and before the command's notification watch ends. It is advisory: it
// returns nothing, and nothing it does reaches the assignment or its result.
type AssignmentHook func(ctx context.Context, task core.Task)

type assignmentHookKey struct{}

// WithAssignmentHook returns ctx with hook as the assignment hook of every
// SetAssignee call made with it. A nil hook leaves ctx unchanged.
func WithAssignmentHook(ctx context.Context, hook AssignmentHook) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, assignmentHookKey{}, hook)
}

// HasAssignmentHook reports whether ctx holds an assignment hook.
func HasAssignmentHook(ctx context.Context) bool {
	_, ok := ctx.Value(assignmentHookKey{}).(AssignmentHook)
	return ok
}

func runAssignmentHook(ctx context.Context, task core.Task) {
	hook, ok := ctx.Value(assignmentHookKey{}).(AssignmentHook)
	if !ok {
		return
	}
	defer func() {
		// A hook fault must never reach the committed assignment.
		_ = recover()
	}()
	hook(ctx, task)
}

// ExecuteSetupChange admits one store-specific frozen-policy change to the
// command plane. The command-bound lease is unforgeable outside this package;
// durable and memory backends retain their existing atomic write spans.
func ExecuteSetupChange[T any](ctx context.Context, backend Backend, taskID string, apply func(TaskLease) (T, error)) (T, error) {
	var zero T
	if backend == nil {
		return zero, fmt.Errorf("taskops plane requires a backend")
	}
	if taskID == "" {
		return zero, fmt.Errorf("taskops setup-change task id is required")
	}
	if apply == nil {
		return zero, fmt.Errorf("taskops setup-change command handler is required")
	}
	return apply(TaskLease{taskID: taskID, command: SetupChangeCommand, seal: &leaseSeal{}})
}

// Outcome is the durable projection after a command commits.
type Outcome struct {
	Task     core.Task
	Command  core.TaskCommand
	Enqueued bool
	NoOp     bool
}

type noOpCommandKey struct{}

type noOpCommandNote struct {
	mu   sync.Mutex
	noOp bool
}

func (n *noOpCommandNote) set() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.noOp = true
}

func (n *noOpCommandNote) isNoOp() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.noOp
}

// NoteNoOpCommand records that the current ApplyTaskCommand call was a
// conditional no-op so Perform returns Outcome{NoOp: true} without enqueuing.
func NoteNoOpCommand(ctx context.Context) {
	note, ok := ctx.Value(noOpCommandKey{}).(*noOpCommandNote)
	if !ok {
		return
	}
	note.set()
}

// Backend is the narrow capability-protected mutation surface implemented by
// both durable Postgres and the in-memory test double.
type Backend interface {
	ApplyTaskCommand(context.Context, TaskLease, string, Command) (core.Task, error)
	CancelTaskCommand(context.Context, TaskLease, core.Intervention) (core.Task, error)
	MergeTaskAtGateCommand(context.Context, TaskLease, core.Intervention, string, core.Event, *core.TaskApproval) (core.Task, error)
	AcceptReviewDecisionCommand(context.Context, TaskLease, core.ReviewDecision) error
	ClaimWorkOrderCommand(context.Context, TaskLease, string, core.WorkOrderClaim) (core.WorkOrder, error)
	ListElapsedWorkOrderTaskIDs(context.Context, time.Time) ([]string, error)
	ApplyWorkOrderClock(context.Context, TaskLease, string, time.Time) (int, error)
}

func (p *Plane) ClaimWorkOrder(ctx context.Context, taskID, orderID string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	if p == nil || p.backend == nil {
		return core.WorkOrder{}, fmt.Errorf("taskops plane requires a backend")
	}
	if taskID == "" || orderID == "" {
		return core.WorkOrder{}, fmt.Errorf("task and work-order ids are required")
	}
	ctx, done := watch(ctx, taskID)
	order, err := p.backend.ClaimWorkOrderCommand(ctx, TaskLease{taskID: taskID, command: string(core.WorkOrderCmdClaim), seal: &leaseSeal{}}, orderID, claim)
	done(err)
	return order, err
}

type durableBackend interface{ IsDurable() bool }

func (p *Plane) Cancel(ctx context.Context, intervention core.Intervention) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	if intervention.TaskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	ctx, companionDone := companionWatch(ctx, CompanionPointGate, intervention.TaskID)
	ctx, done := watch(ctx, intervention.TaskID)
	task, err := p.backend.CancelTaskCommand(ctx, TaskLease{taskID: intervention.TaskID, seal: &leaseSeal{}}, intervention)
	done(err)
	companionDone(err)
	return task, err
}

// MergeAtGate completes a confirmed forge merge at the merge_approval gate in
// one store transaction (DEC-64(1,7); component-task-lifecycle).
func (p *Plane) MergeAtGate(ctx context.Context, intervention core.Intervention, approvedHead string, confirmed core.Event) (core.Task, error) {
	return p.MergeAtGateWithApproval(ctx, intervention, approvedHead, confirmed, nil)
}

// MergeAtGateWithApproval is MergeAtGate that also records final, the
// approval that completes an enforcing task's count, in the same transaction
// (req-risk-based-review AC-8.7). A nil final records none.
func (p *Plane) MergeAtGateWithApproval(ctx context.Context, intervention core.Intervention, approvedHead string, confirmed core.Event, final *core.TaskApproval) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	if intervention.TaskID == "" || confirmed.TaskID != intervention.TaskID {
		return core.Task{}, fmt.Errorf("taskops gate merge requires one task id")
	}
	ctx, companionDone := companionWatch(ctx, CompanionPointGate, intervention.TaskID)
	ctx, done := watch(ctx, intervention.TaskID)
	task, err := p.backend.MergeTaskAtGateCommand(ctx, TaskLease{taskID: intervention.TaskID, command: string(core.TaskInterventionMerge), seal: &leaseSeal{}}, intervention, approvedHead, confirmed, final)
	done(err)
	companionDone(err)
	return task, err
}

func (p *Plane) AcceptReviewDecision(ctx context.Context, decision core.ReviewDecision) error {
	if p == nil || p.backend == nil {
		return fmt.Errorf("taskops plane requires a backend")
	}
	if decision.TaskID == "" {
		return fmt.Errorf("taskops task id is required")
	}
	ctx, done := watch(ctx, decision.TaskID)
	err := p.backend.AcceptReviewDecisionCommand(ctx, TaskLease{taskID: decision.TaskID, seal: &leaseSeal{}}, decision)
	done(err)
	return err
}

// FindingLedgerBackend is implemented by stores supporting durable finding
// dispositions and operator adjudications.
type FindingLedgerBackend interface {
	RecordFindingDispositionsCommand(context.Context, TaskLease, string, []core.FindingDisposition) error
	AdjudicateFindingsCommand(context.Context, TaskLease, string, []core.FindingAdjudication, bool) (core.Task, error)
}

func (p *Plane) RecordFindingDispositions(ctx context.Context, taskID string, dispositions []core.FindingDisposition) error {
	if p == nil || p.backend == nil {
		return fmt.Errorf("taskops plane requires a backend")
	}
	b, ok := p.backend.(FindingLedgerBackend)
	if !ok {
		return fmt.Errorf("backend does not support finding dispositions")
	}
	if taskID == "" {
		return fmt.Errorf("taskops task id is required")
	}
	return b.RecordFindingDispositionsCommand(ctx, TaskLease{taskID: taskID, seal: &leaseSeal{}}, taskID, dispositions)
}

// AdvisoryPolishBackend is implemented by stores supporting atomic
// advisory-polish fast-close and exemption fallback transitions.
type AdvisoryPolishBackend interface {
	CompleteAdvisoryPolishSubmissionCommand(context.Context, TaskLease, string, string, string, bool) (core.Task, error)
	ClearAdvisoryPolishExemptionCommand(context.Context, TaskLease, string, string, string, string, core.Stage) (core.Task, error)
}

func (p *Plane) CompleteAdvisoryPolishSubmission(ctx context.Context, taskID, jobID, headSHA string, verifyStage bool) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	b, ok := p.backend.(AdvisoryPolishBackend)
	if !ok {
		return core.Task{}, fmt.Errorf("backend does not support advisory polish submission")
	}
	if taskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	ctx, done := watch(ctx, taskID)
	task, err := b.CompleteAdvisoryPolishSubmissionCommand(ctx, TaskLease{taskID: taskID, seal: &leaseSeal{}}, taskID, jobID, headSHA, verifyStage)
	done(err)
	return task, err
}

func (p *Plane) ClearAdvisoryPolishExemption(ctx context.Context, taskID, jobID, headSHA, reason string, nextStage core.Stage) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	b, ok := p.backend.(AdvisoryPolishBackend)
	if !ok {
		return core.Task{}, fmt.Errorf("backend does not support advisory polish exemption clear")
	}
	if taskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	ctx, done := watch(ctx, taskID)
	task, err := b.ClearAdvisoryPolishExemptionCommand(ctx, TaskLease{taskID: taskID, seal: &leaseSeal{}}, taskID, jobID, headSHA, reason, nextStage)
	done(err)
	return task, err
}

func (p *Plane) AdjudicateFindings(ctx context.Context, taskID string, adjudications []core.FindingAdjudication, approveIfCleared bool) (core.Task, error) {
	if p == nil || p.backend == nil {
		return core.Task{}, fmt.Errorf("taskops plane requires a backend")
	}
	b, ok := p.backend.(FindingLedgerBackend)
	if !ok {
		return core.Task{}, fmt.Errorf("backend does not support finding adjudication")
	}
	if taskID == "" {
		return core.Task{}, fmt.Errorf("taskops task id is required")
	}
	ctx, done := watch(ctx, taskID)
	task, err := b.AdjudicateFindingsCommand(ctx, TaskLease{taskID: taskID, seal: &leaseSeal{}}, taskID, adjudications, approveIfCleared)
	done(err)
	return task, err
}

// TickOrderClock sends deadline commands for every task with elapsed work-order
// clocks. Candidate discovery is a pure read; each task's transitions execute
// under the same unforgeable, workspace-qualified command-plane lease.
//
// One task's failure does not stop the pass: the clock applies every later
// task's deadlines, joins each failure with its task ID, and returns the joined
// error so the deadline alarm retries the failed tasks. Joining keeps
// errors.Is matches such as store.ErrRetryable. The pass stops only when ctx
// is cancelled (req-quiet-idle-runtime AC-2.4; component-durable-queue).
func (p *Plane) TickOrderClock(ctx context.Context, now time.Time) (int, error) {
	if p == nil || p.backend == nil {
		return 0, fmt.Errorf("taskops plane requires a backend")
	}
	taskIDs, err := p.backend.ListElapsedWorkOrderTaskIDs(ctx, now)
	if err != nil {
		return 0, err
	}
	total := 0
	var errs []error
	for _, taskID := range taskIDs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		watched, companionDone := companionWatch(ctx, CompanionPointClock, taskID)
		watched, done := watch(watched, taskID)
		count, applyErr := p.backend.ApplyWorkOrderClock(watched, TaskLease{taskID: taskID, seal: &leaseSeal{}}, taskID, now)
		done(applyErr)
		companionDone(applyErr)
		if applyErr != nil {
			errs = append(errs, fmt.Errorf("task %s: %w", taskID, applyErr))
			continue
		}
		total += count
	}
	return total, errors.Join(errs...)
}

// Watch is the post-commit notification hook seam of the command plane
// (component-operator-notifications invariants 13 and 14;
// feature-email-and-operator-notifications, Change, hook row). Before a
// command's write it receives the task IDs the command writes and returns
// the context for that write and a function the plane calls with the write's
// result after the write returns, outside the backend's transaction. The
// hook decides from the state before and after the write whether the write
// opened a new occurrence; it never changes the write or its result.
type Watch func(ctx context.Context, taskIDs ...string) (context.Context, func(error))

var installedWatch atomic.Pointer[Watch]

// InstallWatch installs the plane's hook. The daemon installs it once before
// its queue workers start. Nil removes it, and with none installed every
// command runs exactly as before.
func InstallWatch(watch Watch) {
	if watch == nil {
		installedWatch.Store(nil)
		return
	}
	installedWatch.Store(&watch)
}

func noWatch(error) {}

// CompanionWatch is the post-commit Companion wakeup seam of the command
// plane. The plane calls it only at its listed commit points: point "gate" for
// the commands that can close a person's gate (Perform, Cancel,
// MergeAtGateWithApproval, RequestChanges, and ExecutePlanApproval), point
// "clock" for each task TickOrderClock writes, and point "assignment" for
// SetAssignee. It returns the context for the write and a function the plane
// calls with the write's result after the write returns, outside the backend's
// transaction. It never changes the write or its result.
type CompanionWatch func(ctx context.Context, point, taskID string) (context.Context, func(error))

// Companion watch points.
const (
	CompanionPointGate       = "gate"
	CompanionPointClock      = "clock"
	CompanionPointAssignment = "assignment"
)

var installedCompanionWatch atomic.Pointer[CompanionWatch]

// InstallCompanionWatch installs the plane's Companion hook beside the
// notification Watch. Nil removes it.
func InstallCompanionWatch(watch CompanionWatch) {
	if watch == nil {
		installedCompanionWatch.Store(nil)
		return
	}
	installedCompanionWatch.Store(&watch)
}

// companionWatch starts the installed Companion hook for one write.
func companionWatch(ctx context.Context, point, taskID string) (context.Context, func(error)) {
	installed := installedCompanionWatch.Load()
	if installed == nil {
		return ctx, noWatch
	}
	watched, done := (*installed)(ctx, point, taskID)
	if watched == nil || done == nil {
		return ctx, noWatch
	}
	return watched, done
}

// watch starts the installed hook for one write.
func watch(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	installed := installedWatch.Load()
	if installed == nil {
		return ctx, noWatch
	}
	watched, done := (*installed)(ctx, taskIDs...)
	if watched == nil || done == nil {
		return ctx, noWatch
	}
	return watched, done
}

type Plane struct{ backend Backend }

func New(backend Backend) *Plane { return &Plane{backend: backend} }

// Perform executes one canonical command against one task. Serialization,
// machine validation, projection/event atomicity, and durable enqueue are
// completed by the backend in the same protected write span.
func (p *Plane) Perform(ctx context.Context, taskID string, cmd Command) (Outcome, error) {
	if p == nil || p.backend == nil {
		return Outcome{}, fmt.Errorf("taskops plane requires a backend")
	}
	if taskID == "" {
		return Outcome{}, fmt.Errorf("taskops task id is required")
	}
	if cmd.Kind == "" {
		return Outcome{}, fmt.Errorf("taskops command is required")
	}
	if cmd.Kind == core.TaskStartOver {
		return Outcome{}, fmt.Errorf("task start over requires Plane.StartOver and its operator input")
	}
	if cmd.Kind == core.TaskInterventionRejectKitChange {
		return Outcome{}, fmt.Errorf("kit change rejection requires Plane.RejectKitChange and the person's decision")
	}

	noOpNote := &noOpCommandNote{}
	ctx = context.WithValue(ctx, noOpCommandKey{}, noOpNote)
	ctx, companionDone := companionWatch(ctx, CompanionPointGate, taskID)
	ctx, done := watch(ctx, taskID)
	task, err := p.backend.ApplyTaskCommand(ctx, TaskLease{taskID: taskID, seal: &leaseSeal{}}, taskID, cmd)
	done(err)
	companionDone(err)
	if err != nil {
		return Outcome{}, err
	}
	if noOpNote.isNoOp() {
		return Outcome{Task: task, Command: cmd.Kind, NoOp: true}, nil
	}
	durable, _ := p.backend.(durableBackend)
	command := cmd.Kind
	if cmd.TriageProceed {
		// The backend chose the proceed step from the plan state it read; the
		// resulting state names it (core.TriageProceedStep).
		command = core.TaskStageAdvance
		if task.State == core.TaskAwaiting {
			command = core.TaskGateSpec
		}
	}
	return Outcome{Task: task, Command: command, Enqueued: task.State == core.TaskQueued && durable != nil && durable.IsDurable()}, nil
}

// StartOver admits the compound operator command. The backend checks replay,
// authorization and state under the same lock as cancellation and creation.
// req-task-lifecycle-and-queue REQ-7, AC-7.1 through AC-7.5.
func (p *Plane) StartOver(ctx context.Context, request core.TaskStartOverRequest) (core.TaskStartOverResult, error) {
	if p == nil || p.backend == nil {
		return core.TaskStartOverResult{}, fmt.Errorf("taskops plane requires a backend")
	}
	if err := request.Validate(); err != nil {
		return core.TaskStartOverResult{}, err
	}
	backend, ok := p.backend.(interface {
		StartOverTaskCommand(context.Context, TaskLease, core.TaskStartOverRequest) (core.TaskStartOverResult, error)
	})
	if !ok {
		return core.TaskStartOverResult{}, fmt.Errorf("taskops backend does not support start over")
	}
	ctx, done := watch(ctx, request.TaskID)
	result, err := backend.StartOverTaskCommand(ctx, TaskLease{taskID: request.TaskID, command: string(core.TaskStartOver), seal: &leaseSeal{}}, request)
	done(err)
	return result, err
}

// ExecuteVerification admits only the registered VK command vocabulary. Every
// backend rechecks this lease under its own task and claim transaction lock.
func ExecuteVerification[T any](ctx context.Context, backend Backend, taskID, command string, apply func(TaskLease) (T, error)) (T, error) {
	var zero T
	switch command {
	case "context.create", "selection.record", "obligation.register", "attempt.start", "attempt.terminate", "attempt.authorize_retry", "attempt.reconcile_claim_loss", "operation.prepare", "operation.observe", "operation.reconcile", "evidence.write", "artifact.finalize", "chunk.stage", "chunk.expire", "publication.create", "context.seal":
	default:
		return zero, fmt.Errorf("unknown verification command %q", command)
	}
	if backend == nil || taskID == "" || apply == nil {
		return zero, fmt.Errorf("verification command requires backend, task and handler")
	}
	return apply(TaskLease{taskID: taskID, command: "verification." + command, seal: &leaseSeal{}})
}
