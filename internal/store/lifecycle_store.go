package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// NotAtMergeGateError refuses a request for changes off the merge gate and names
// what the task's state allows. The text keeps "not at the merge gate", and the
// wrapped core.ErrInvalidTransition carries the allowed changes
// (req-task-lifecycle-and-queue AC-1.1).
func NotAtMergeGateError(task core.Task) error {
	return fmt.Errorf("task %s is not at the merge gate: %w", task.ID, &core.ErrInvalidTransition{
		Space: core.TaskLifecycle, From: string(task.State), Command: taskops.RequestChangesCommand,
		Allowed: core.TaskTransitionAlternatives(task.State),
	})
}

type taskCommandReadHookKey struct{}

// WithTaskCommandReadHook runs fn after a durable lifecycle command reads its
// task's state and before it writes, so an integration test can force another
// writer into that window. It is an in-process test hook, never a request field.
func WithTaskCommandReadHook(ctx context.Context, fn func(taskID string, read core.TaskState)) context.Context {
	return context.WithValue(ctx, taskCommandReadHookKey{}, fn)
}

// TaskCommandRead fires the hook WithTaskCommandReadHook installed, if any.
func TaskCommandRead(ctx context.Context, taskID string, read core.TaskState) {
	if fn, ok := ctx.Value(taskCommandReadHookKey{}).(func(string, core.TaskState)); ok {
		fn(taskID, read)
	}
}

// ErrPlanRevisionNoApprovedPlan refuses a plan-revision request on a task
// whose planning is completed but which has no approved plan version.
var ErrPlanRevisionNoApprovedPlan = Refusef("request_plan_revision requires an approved execution plan")

// PlanRevisionRequestable admits a plan-revision request by the task's plan
// state: planning completed, where it contests the approved plan, or no plan
// required, where it asks for planning. Every other plan state refuses it
// (component-work-orders invariant 57; req-task-plan-state AC-3.3).
func PlanRevisionRequestable(state core.PlanState) error {
	switch state {
	case core.PlanCompleted, core.PlanNotRequired:
		return nil
	}
	return Refusef("request_plan_revision requires plan state completed with an approved plan, or not_required; the task's plan state is %q", state)
}

// PlanRevisionRequestedPayload is the work_order.plan_revision_requested
// payload on every backend. A planning request from a no-plan-required task
// contests no plan version and carries none (component-work-orders invariant
// 57).
func PlanRevisionRequestedPayload(workOrderID, attemptID, sessionID, rationale string, planVersion int) json.RawMessage {
	payload := map[string]any{"work_order_id": workOrderID, "attempt_id": attemptID, "session_id": sessionID, "rationale": rationale}
	if planVersion > 0 {
		payload["plan_version"] = planVersion
	}
	return core.JSONPayload(payload)
}

// PlanRevisionRequestResult is the atomic projection committed when an
// implementer contests its approved execution plan (REQ-1, AC-1.1–AC-1.3).
type PlanRevisionRequestResult struct {
	WorkOrder   core.WorkOrder `json:"work_order"`
	Task        core.Task      `json:"task"`
	PlanVersion int            `json:"plan_version"`
	Rationale   string         `json:"rationale"`
}

func (m *memory) RequestPlanRevisionCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, rationale string) (PlanRevisionRequestResult, error) {
	// The claim records the caller's actor, which must be complete before the
	// order, job, session, or task changes (component-persistence, Actor
	// context).
	if _, err := RequireActor(ctx); err != nil {
		return PlanRevisionRequestResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return PlanRevisionRequestResult{}, err
	}
	rationale = strings.TrimSpace(rationale)
	if rationale == "" {
		return PlanRevisionRequestResult{}, fmt.Errorf("rationale is required")
	}
	order, ok := m.workOrders[workOrderID]
	if !ok || !taskLease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRequestPlanRevision)) {
		return PlanRevisionRequestResult{}, ErrWorkOrderClaimLost
	}
	now := time.Now().UTC()
	if order.SessionID == "" || order.SessionID != claim.SessionID || order.State != core.WorkOrderClaimed ||
		!order.LeaseExpiresAt.After(now) || (!order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now)) {
		return PlanRevisionRequestResult{}, ErrWorkOrderClaimLost
	}
	if order.WorkerID != claim.WorkerID || order.ClaimantID != claim.ClaimantID {
		return PlanRevisionRequestResult{}, ErrWorkOrderClaimUnauthorized
	}
	// The caller is judged against the order read under m.mu
	// (component-mcp-protocol v48 invariant 8).
	if err := ClaimCommandRefusal(ctx, order); err != nil {
		return PlanRevisionRequestResult{}, err
	}
	if order.Stage != core.StageImplement {
		return PlanRevisionRequestResult{}, fmt.Errorf("request_plan_revision requires an implement-stage work order")
	}
	task, ok := m.tasks[order.TaskID]
	if !ok {
		return PlanRevisionRequestResult{}, fmt.Errorf("task %s: %w", order.TaskID, ErrNotFound)
	}
	planVersion := 0
	if err := PlanRevisionRequestable(task.PlanState); err != nil {
		return PlanRevisionRequestResult{}, err
	}
	if task.PlanState == core.PlanCompleted {
		plan, ok := m.approvedExecutionDocumentLocked(task)
		if !ok {
			return PlanRevisionRequestResult{}, ErrPlanRevisionNoApprovedPlan
		}
		planVersion = plan.Version
	}
	nextOrder, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRequestPlanRevision)
	if err != nil {
		return PlanRevisionRequestResult{}, err
	}
	nextTask, err := core.TransitionTask(task.State, core.TaskGatePlanRevision)
	if err != nil {
		return PlanRevisionRequestResult{}, err
	}
	queueTimeout := order.QueueDeadline.Sub(order.QueueEnteredAt)
	if queueTimeout <= 0 {
		queueTimeout = config.DefaultWorkOrderQueueTimeout
	}
	attemptID := order.AttemptID
	order.LastAttemptID = attemptID
	clearActiveAttempt(&order)
	order.ClearExecutionPins()
	order.OperatorDirection = ""
	order.State = nextOrder
	order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
	order.LastFailureCategory = ""
	order.LastFailureMessage = core.WorkOrderReleaseReasonPlanRevisionRequested
	order.LastFailureDetail = ""
	order.LastFailureExitStatus = nil
	order.LastFailureAt = now
	order.NextRetryAt = time.Time{}
	order.RetrySuppressed = true
	order.RetrySuppressionReason = ""
	order.QueueEnteredAt, order.QueueDeadline = now, now.Add(queueTimeout)
	order.UpdatedAt = now
	order.Claimable = false
	m.workOrders[workOrderID] = order
	for taskID, jobs := range m.jobs {
		for i := range jobs {
			if jobs[i].ID == order.JobID {
				jobs[i].State = core.JobPending
				jobs[i].StartedAt = time.Time{}
				jobs[i].EndedAt = time.Time{}
				m.jobs[taskID] = jobs
			}
		}
	}
	task.State = nextTask
	task.GateKind = core.GateKindFor(nextTask, core.TaskGatePlanRevision)
	m.tasks[task.ID] = task
	actor := ctx
	m.appendEventLocked(actor, core.Event{TaskID: task.ID, JobID: order.JobID, Kind: "work_order.plan_revision_requested", Payload: PlanRevisionRequestedPayload(order.ID, attemptID, claim.SessionID, rationale, planVersion), At: now})
	m.appendEventLocked(actor, core.Event{TaskID: task.ID, JobID: order.JobID, Kind: "work_order.released", Payload: core.JSONPayload(map[string]any{"attempt_id": attemptID, "session_id": claim.SessionID, "reason": core.WorkOrderReleaseReasonPlanRevisionRequested, "release_cause": core.WorkOrderReleaseCauseOperatorAction, "outcome": core.WorkOrderOutcomeReleased, "automatic_retry_count": order.AutomaticRetryCount, "retry_suppressed": true}), At: now})
	m.appendEventLocked(actor, core.Event{TaskID: task.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": nextTask, "command": core.TaskGatePlanRevision}), At: now})
	return PlanRevisionRequestResult{WorkOrder: order, Task: task, PlanVersion: planVersion, Rationale: rationale}, nil
}

func (m *memory) CancelPlanRevisionWorkOrderCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID, attemptID string) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	order, ok := m.workOrders[workOrderID]
	if !ok {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", workOrderID, ErrNotFound)
	}
	if !taskLease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdCancel)) {
		return core.WorkOrder{}, fmt.Errorf("plan-revision cancellation requires a valid taskops lease")
	}
	if order.Stage != core.StageImplement || order.LastAttemptID != attemptID || order.LastFailureMessage != core.WorkOrderReleaseReasonPlanRevisionRequested {
		return core.WorkOrder{}, fmt.Errorf("work order %s is not the contested plan-revision attempt", workOrderID)
	}
	if order.State == core.WorkOrderCancelled {
		return order, nil
	}
	next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdCancel)
	if err != nil {
		return core.WorkOrder{}, err
	}
	now := time.Now().UTC()
	priorState := order.State
	order.State, order.Claimable, order.UpdatedAt = next, false, now
	m.workOrders[workOrderID] = order
	for taskID, jobs := range m.jobs {
		for i := range jobs {
			if jobs[i].ID != order.JobID || jobs[i].State == core.JobDone {
				continue
			}
			jobs[i].State, jobs[i].EndedAt = core.JobFailed, now
			m.jobs[taskID] = jobs
		}
	}
	actor := ActorFromContext(ctx)
	m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.cancelled", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{
		"work_order_id": order.ID, "attempt_id": attemptID, "prior_state": priorState, "state": next,
		"command": core.WorkOrderCmdCancel, "reason": "plan revision approved",
	}), At: now})
	return order, nil
}

func (m *memory) retireWorkOrderSiblingsLocked(ctx context.Context, authoritative core.WorkOrder, reason string, now time.Time, olderOnly bool) {
	// Review seats are intentionally parallel siblings, not superseded retries.
	if authoritative.Stage == core.StageReview {
		return
	}
	for id, sibling := range m.workOrders {
		if id == authoritative.ID || sibling.TaskID != authoritative.TaskID || sibling.Stage != authoritative.Stage ||
			(sibling.State != core.WorkOrderQueued && sibling.State != core.WorkOrderStale && sibling.State != core.WorkOrderTimedOut) {
			continue
		}
		if olderOnly && !(sibling.CreatedAt.Before(authoritative.CreatedAt) || sibling.CreatedAt.Equal(authoritative.CreatedAt) && sibling.ID < authoritative.ID) {
			continue
		}
		priorState := sibling.State
		sibling.State, sibling.Claimable = core.WorkOrderCancelled, false
		sibling.LastAttemptOutcome = core.WorkOrderOutcomeCancelled
		sibling.RetrySuppressed, sibling.RetrySuppressionReason = true, "superseded"
		sibling.NextRetryAt, sibling.LeaseExpiresAt = time.Time{}, time.Time{}
		sibling.UpdatedAt = now
		m.workOrders[id] = sibling
		if job, index, found := m.findJobLocked(sibling.JobID); found {
			job.State, job.EndedAt = core.JobFailed, now
			m.jobs[job.TaskID][index] = job
		}
		m.appendEventLocked(ctx, core.Event{TaskID: sibling.TaskID, JobID: sibling.JobID, Kind: "work_order.retired", Payload: core.JSONPayload(map[string]any{
			"work_order_id": sibling.ID, "authoritative_work_order_id": authoritative.ID, "stage": sibling.Stage,
			"prior_state": priorState, "new_state": sibling.State, "reason": reason,
		}), At: now})
	}
}

// WorkOrderRecoveryRefusal is the shared deterministic predicate recover and
// redispatch apply before any write. Callers hold the task-operation
// serialization boundary while evaluating it. It is
// WorkOrderRecoveryRefusalFor with the recover operation.
func WorkOrderRecoveryRefusal(task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder) error {
	return WorkOrderRecoveryRefusalFor(core.RecoveryOpRecover, task, order, taskOrders)
}

// WorkOrderRecoveryRefusalFor is the shared guard for a recovery or a
// redispatch. Each branch is a typed refusal under the code that the claim's
// ClaimRecoveryRefusal gives the same cause, with a neutral message that
// names no ID; op states what did not change and who takes the status step,
// so a recovery never reads as a failed claim (req-refusal-next-step AC-1.1,
// AC-1.3; DEC-184(1)). The refusal wraps the branch's earlier diagnostic and
// keeps ErrRefusal.
func WorkOrderRecoveryRefusalFor(op core.RecoveryOperation, task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder) error {
	cause := workOrderRecoveryCause(task, order, taskOrders)
	if cause.err == nil {
		return nil
	}
	return Refuse(core.RecoveryRefusal(cause.err, op, task.ID, cause.code, recoveryCauseMessage(cause.code, task)))
}

// recoveryCauseMessage is the plain sentence of a recovery guard branch, by
// its code.
func recoveryCauseMessage(code string, task core.Task) string {
	switch code {
	case RefusalOrderSuperseded:
		return "A newer work order took over this stage of the task."
	case RefusalTaskTerminal:
		switch task.State {
		case core.TaskMerged:
			return "The task is already merged."
		case core.TaskClosed:
			return "The task is already closed."
		}
		return "The task is approved and waits to merge."
	case RefusalMergeGateReached:
		return "The task has reached the merge gate."
	case RefusalInvalidOrderStage:
		return "This work order has a stage that Conveyor does not know."
	case RefusalPlanGatePassed:
		return "The task has moved past the plan stage."
	case RefusalVerifySuperseded:
		return "The task has moved past the verify stage."
	case RefusalImplementationPassedReview:
		return "The task has moved on to review."
	case RefusalImplementationPassedVerify:
		return "The task has moved on to verify."
	case ReviewSeatVerifiedPinsCode:
		return "The polished commit failed verification, and the record of that failure is missing."
	case RefusalVerifyDisabled:
		return "The verify stage is off in the task's frozen policy."
	case RefusalVerifyNotNext:
		return "The task is no longer at the verify stage."
	case RefusalVerifyHeadMissing:
		return "This verify order has no commit to verify."
	case RefusalVerifyHeadChanged:
		if task.ApprovalStale && task.RefreshHeadSHA != "" {
			return "This verify order is for a different commit than the new commits the task must verify."
		}
		return "This verify order is for a different commit than the one the task must verify."
	}
	return "The current state of the task does not allow this act."
}

func workOrderRecoveryRefusal(task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder) error {
	return workOrderRecoveryCause(task, order, taskOrders).err
}

// workOrderRecoveryCause is the shared predicate with the claim code of the
// branch that refused. Only ClaimRecoveryRefusal reads the code.
func workOrderRecoveryCause(task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder) recoveryRefusalCause {
	laterThanTarget := func(candidate core.WorkOrder) bool {
		return candidate.CreatedAt.After(order.CreatedAt) || candidate.CreatedAt.Equal(order.CreatedAt) && candidate.ID > order.ID
	}
	// Review seats and risk orders run beside their peers, so a later order of
	// the same stage does not supersede them (component-work-orders invariant
	// 62).
	if order.Stage != core.StageReview && order.Stage != core.StageRisk {
		for _, candidate := range taskOrders {
			if candidate.ID == order.ID || candidate.Stage != order.Stage || candidate.State == core.WorkOrderCancelled {
				continue
			}
			if laterThanTarget(candidate) {
				return recoveryRefusalCause{RefusalOrderSuperseded, fmt.Errorf("work order %s was superseded by same-stage successor %s", order.ID, candidate.ID)}
			}
		}
	}
	pastStage := func(stage core.Stage) bool {
		// A bounce makes the target stage current again. Historical orders from
		// later stages cannot contradict the task-stage projection
		// (component-persistence).
		if task.NextStage == stage {
			return false
		}
		for _, candidate := range taskOrders {
			if candidate.State == core.WorkOrderCancelled || !laterThanTarget(candidate) {
				continue
			}
			if stage == core.StageSpec && (candidate.Stage == core.StageImplement || candidate.Stage == core.StageVerify || candidate.Stage == core.StageReview) {
				return true
			}
			if (stage == core.StageImplement || stage == core.StageVerify) && candidate.Stage == core.StageReview {
				return true
			}
		}
		return false
	}
	if (task.State == core.TaskApproved || task.State == core.TaskMerged || task.State == core.TaskClosed) &&
		(order.State != core.WorkOrderQueued || strings.TrimSpace(order.LastAttemptOutcome) != "") {
		gate, code := "terminal task state", RefusalTaskTerminal
		if order.Stage == core.StageReview {
			gate, code = "merge gate", RefusalMergeGateReached
		}
		return recoveryRefusalCause{code, fmt.Errorf("work order %s cannot be recovered after its task reached the %s", order.ID, gate)}
	}
	if !core.ValidWorkOrderStage(order.Stage) {
		return recoveryRefusalCause{RefusalInvalidOrderStage, fmt.Errorf("work order %s cannot be recovered because stage %s is not a work-order stage", order.ID, order.Stage)}
	}
	if err := core.ValidateVerifyDispatch(task, order); err != nil {
		return recoveryRefusalCause{verifyDispatchCode(task, order), err}
	}
	switch order.Stage {
	case core.StageSpec:
		if pastStage(core.StageSpec) || task.NextStage == core.StageImplement || task.NextStage == core.StageVerify || task.NextStage == core.StageReview ||
			task.RecoveryStage == core.StageImplement || task.RecoveryStage == core.StageVerify || task.RecoveryStage == core.StageReview {
			return recoveryRefusalCause{RefusalPlanGatePassed, fmt.Errorf("work order %s cannot be recovered because task %s has passed the plan gate", order.ID, task.ID)}
		}
	case core.StageVerify:
		if pastStage(core.StageVerify) || task.NextStage == core.StageReview || task.RecoveryStage == core.StageReview {
			return recoveryRefusalCause{RefusalVerifySuperseded, fmt.Errorf("verify work order %s is superseded", order.ID)}
		}
	case core.StageReview:
		if _, failure := core.FailedPolishVerifyOrder(task, taskOrders); failure == core.PolishFailureUnrecorded {
			return recoveryRefusalCause{ReviewSeatVerifiedPinsCode, PolishFailureUnrecordedRefusal(ErrReviewSeatVerifiedPins)}
		}
	case core.StageImplement:
		if pastStage(core.StageImplement) || task.NextStage == core.StageVerify || task.NextStage == core.StageReview || task.RecoveryStage == core.StageVerify || task.RecoveryStage == core.StageReview {
			reached, code := "review", RefusalImplementationPassedReview
			if !pastStage(core.StageImplement) && task.NextStage != core.StageReview && task.RecoveryStage != core.StageReview {
				reached, code = "verify", RefusalImplementationPassedVerify
			}
			return recoveryRefusalCause{code, fmt.Errorf("work order %s cannot be recovered because task %s has advanced to %s", order.ID, task.ID, reached)}
		}
	}
	return recoveryRefusalCause{}
}

// verifyDispatchCode names the ValidateVerifyDispatch branch that refused,
// with the same order of checks.
func verifyDispatchCode(task core.Task, order core.WorkOrder) string {
	switch {
	case !task.SetupContract.VerifyStage:
		return RefusalVerifyDisabled
	case task.NextStage != core.StageVerify:
		return RefusalVerifyNotNext
	case order.HeadSHA == "":
		return RefusalVerifyHeadMissing
	}
	return RefusalVerifyHeadChanged
}

// PlanRevisionRequest is the readable work_order.plan_revision_requested
// payload bound to a pending plan-revision gate.
type PlanRevisionRequest struct {
	WorkOrderID string
	AttemptID   string
	Rationale   string
	PlanVersion int
}

// PlanRevisionGateState is the scan shared by recover/redispatch refusal and
// dispatch.PendingPlanRevisionGate. An awaiting task whose latest transition
// is undecodable, or whose latest transition is the plan-revision gate with a
// missing, undecodable, or incomplete request, is pending and unreadable.
func PlanRevisionGateState(task core.Task, events []core.Event) (PlanRevisionRequest, bool, error) {
	if task.State != core.TaskAwaiting {
		return PlanRevisionRequest{}, false, nil
	}
	gateAt := -1
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "task.state_changed" {
			continue
		}
		var transition struct {
			Command core.TaskCommand `json:"command"`
		}
		if err := json.Unmarshal(events[i].Payload, &transition); err != nil {
			return PlanRevisionRequest{}, true, fmt.Errorf("decode latest task transition for %s: %w", task.ID, ErrPlanRevisionGateUnreadable)
		}
		if transition.Command != core.TaskGatePlanRevision {
			return PlanRevisionRequest{}, false, nil
		}
		gateAt = i
		break
	}
	if gateAt < 0 {
		return PlanRevisionRequest{}, false, nil
	}
	for i := gateAt - 1; i >= 0; i-- {
		if events[i].Kind != "work_order.plan_revision_requested" {
			continue
		}
		var request struct {
			WorkOrderID string `json:"work_order_id"`
			AttemptID   string `json:"attempt_id"`
			Rationale   string `json:"rationale"`
			PlanVersion int    `json:"plan_version"`
		}
		if err := json.Unmarshal(events[i].Payload, &request); err != nil {
			return PlanRevisionRequest{}, true, fmt.Errorf("decode plan-revision request for %s: %w", task.ID, ErrPlanRevisionGateUnreadable)
		}
		// A planning request from a no-plan-required task contests no plan
		// version (component-work-orders invariant 57).
		if request.WorkOrderID == "" || request.AttemptID == "" || strings.TrimSpace(request.Rationale) == "" || request.PlanVersion < 0 || (request.PlanVersion == 0 && task.PlanState != core.PlanNotRequired) {
			return PlanRevisionRequest{}, true, fmt.Errorf("plan-revision request for %s is incomplete: %w", task.ID, ErrPlanRevisionGateUnreadable)
		}
		return PlanRevisionRequest{
			WorkOrderID: request.WorkOrderID,
			AttemptID:   request.AttemptID,
			Rationale:   request.Rationale,
			PlanVersion: request.PlanVersion,
		}, true, nil
	}
	return PlanRevisionRequest{}, true, fmt.Errorf("plan-revision gate for %s has no request event: %w", task.ID, ErrPlanRevisionGateUnreadable)
}

// WorkOrderPlanRevisionRefusal refuses recover and redispatch while the task
// awaits a plan-revision decision. The event remains the authority because
// TaskAwaiting is shared by every operator gate. The claim reads its plain
// error through ClaimPlanRevisionRefusal; recover and redispatch read the
// typed refusal of WorkOrderPlanRevisionRefusalFor.
func WorkOrderPlanRevisionRefusal(task core.Task, events []core.Event, orderID string) error {
	_, pending, err := PlanRevisionGateState(task, events)
	if !pending {
		return nil
	}
	if err != nil {
		return fmt.Errorf("work order %s cannot be recovered while task %s has an unreadable plan-revision request; use the plan-revision decision gate", orderID, task.ID)
	}
	return fmt.Errorf("work order %s cannot be recovered while task %s awaits the pending plan-revision decision; use the plan-revision decision gate", orderID, task.ID)
}

// WorkOrderPlanRevisionRefusalFor is WorkOrderPlanRevisionRefusal for a
// recovery or a redispatch: the same error, wrapped in its typed refusal with
// its own code for an unreadable request, and kept as ErrRefusal
// (req-refusal-next-step AC-1.1, AC-1.3).
func WorkOrderPlanRevisionRefusalFor(op core.RecoveryOperation, task core.Task, events []core.Event, orderID string) error {
	_, _, readErr := PlanRevisionGateState(task, events)
	err := WorkOrderPlanRevisionRefusal(task, events, orderID)
	if err == nil {
		return nil
	}
	return Refuse(core.OrderPlanRevisionRefusal(err, op, task.ID, readErr != nil))
}

// RecoveryRequestIDMissing refuses a recovery request with no request ID. The
// request has resolved no order yet, so the step names the status read in
// words only (req-refusal-next-step AC-1.2). It keeps ErrRefusal.
func RecoveryRequestIDMissing() error {
	return Refuse(core.OrderRecoveryRequestIDMissing(errors.New("recovery request_id is required"), ""))
}

// WorkOrderRecoverySupersessionError is the historical name of
// WorkOrderRecoveryRefusal. Call sites use WorkOrderRecoveryRefusal.
func WorkOrderRecoverySupersessionError(task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder) error {
	return WorkOrderRecoveryRefusal(task, order, taskOrders)
}

// ValidateJobTransition keeps whole-record metadata updates compatible while
// rejecting every state change absent from the canonical job machine.
func ValidateJobTransition(from, to core.JobState) error {
	if from == to {
		return nil
	}
	command := ""
	switch to {
	case core.JobRunning:
		command = "job.start"
	case core.JobDone:
		command = "job.complete"
	case core.JobFailed:
		command = "job.fail"
	case core.JobPending:
		command = "job.retry"
	default:
		command = "job.invalid"
	}
	expected, err := core.TransitionJob(from, command)
	if err != nil {
		return err
	}
	if expected != to {
		return fmt.Errorf("job command %q resolves to %q, not %q", command, expected, to)
	}
	return nil
}

func (m *memory) recordDependencyOutcomeLocked(ctx context.Context, dependencyID string, state core.TaskState, at time.Time) {
	if state == core.TaskMerged || !core.TaskTerminal(state) {
		for dependentID, dependencies := range m.dependencies {
			if _, exists := dependencies[dependencyID]; exists {
				m.resumeDependencyQueueClocksLocked(dependentID, at)
			}
		}
		return
	}
	for dependentID, dependencies := range m.dependencies {
		if _, exists := dependencies[dependencyID]; !exists {
			continue
		}
		duplicate := false
		for _, event := range m.events[dependentID] {
			if event.Kind != "task.dependency_unsatisfiable" {
				continue
			}
			var payload struct {
				DependsOnTaskID string         `json:"depends_on_task_id"`
				DependencyState core.TaskState `json:"dependency_state"`
			}
			if json.Unmarshal(event.Payload, &payload) == nil &&
				payload.DependsOnTaskID == dependencyID && payload.DependencyState == state {
				duplicate = true
				break
			}
		}
		if !duplicate {
			m.appendEventLocked(ctx, core.Event{
				TaskID: dependentID, Kind: "task.dependency_unsatisfiable", At: at,
				Payload: core.JSONPayload(map[string]any{
					"task_id": dependentID, "depends_on_task_id": dependencyID, "dependency_state": state,
				}),
			})
		}
	}
}

func (m *memory) resumeDependencyQueueClocksLocked(taskID string, now time.Time) {
	for dependencyID := range m.dependencies[taskID] {
		if dependency, exists := m.tasks[dependencyID]; exists && dependency.State != core.TaskMerged {
			return
		}
	}
	resumed := false
	for id, order := range m.workOrders {
		if order.TaskID != taskID || (order.Stage != core.StageImplement && order.Stage != core.StageVerify) ||
			order.State != core.WorkOrderQueued || order.QueueBlockedAt.IsZero() {
			continue
		}
		order.QueueDeadline = order.QueueDeadline.Add(now.Sub(order.QueueBlockedAt))
		order.QueueBlockedAt = time.Time{}
		order.Claimable = order.ClaimableAt(now)
		order.UpdatedAt = now
		m.workOrders[id] = order
		resumed = true
	}
	if resumed {
		// The resume appends no event, so it raises its own deadline notice
		// (component-task-lifecycle, Dependency commands).
		m.raiseLocked(DependencyResumeDeadlineNotice(m.tasks[taskID].Workspace, now))
	}
}

// TerminalSweepPayload is the work_order.cancelled payload every backend's
// terminal sweep records. taskCommand names the terminal task command and is
// omitted when the order clock retires an order that history left open on a
// terminal task (component-task-lifecycle "Terminal retirement of work orders").
func TerminalSweepPayload(id, attemptID, sessionID string, from core.WorkOrderState, taskCommand core.TaskCommand) json.RawMessage {
	payload := map[string]any{
		"id": id, "attempt_id": attemptID, "session_id": sessionID, "state": core.WorkOrderCancelled,
		"from": from, "command": core.WorkOrderCmdCancel, "reason": core.TaskTerminalSuppressionReason,
	}
	if taskCommand != "" {
		payload["task_command"] = taskCommand
	}
	return core.JSONPayload(payload)
}

// DispatchFailure is the evidence that one dispatch job failed its last
// attempt. JobID names the job's stream and generation, so a job enqueued
// again after recovery has its own failure (component-durable-queue rule 9).
type DispatchFailure struct {
	JobID       string `json:"job_id"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
	Error       string `json:"error"`
}

// DispatchFailedEventKind is the event kind of a failed dispatch attempt.
const DispatchFailedEventKind = "dispatch.failed"

// Event is the dispatch.failed event that records f for the task.
func (f DispatchFailure) Event(taskID string) core.Event {
	return core.Event{TaskID: taskID, Kind: DispatchFailedEventKind, Payload: core.JSONPayload(f)}
}

// Validate refuses a failure that names no job, which no lookup could find.
func (f DispatchFailure) Validate() error {
	if f.JobID == "" {
		return fmt.Errorf("dispatch failure requires a queue job id")
	}
	return nil
}

// FirstDispatchFailure returns the earliest failure events record for jobID,
// by event time and then ID. Every backend decides with it, so an event whose
// payload names no job, or names one in another shape, matches on none.
func FirstDispatchFailure(events []core.Event, jobID string) (DispatchFailure, bool) {
	var first core.Event
	var recorded DispatchFailure
	found := false
	for _, event := range events {
		if event.Kind != DispatchFailedEventKind || jobID == "" {
			continue
		}
		var failure DispatchFailure
		if err := json.Unmarshal(event.Payload, &failure); err != nil || failure.JobID != jobID {
			continue
		}
		if !found || event.At.Before(first.At) || event.At.Equal(first.At) && event.ID < first.ID {
			first, recorded, found = event, failure, true
		}
	}
	return recorded, found
}

// CommandDispatchFailure returns the event a dispatch.fail_final command must
// append before its task.state_changed event, or false when it appends none:
// another command, no failure message, or a failure recorded already holds for
// its job. recorded is asked only for a command that names its job. A command
// without a job ID keeps its unkeyed event.
func CommandDispatchFailure(taskID string, command taskops.Command, recorded func(jobID string) (bool, error)) (core.Event, bool, error) {
	if command.Kind != core.TaskDispatchFailFinal || command.FailureMessage == "" {
		return core.Event{}, false, nil
	}
	if command.FailureJobID == "" {
		return UnkeyedDispatchFailedEvent(taskID, command), true, nil
	}
	exists, err := recorded(command.FailureJobID)
	if err != nil || exists {
		return core.Event{}, false, err
	}
	return DispatchFailure{
		JobID: command.FailureJobID, Attempt: command.Attempt, MaxAttempts: command.MaxAttempts, Error: command.FailureMessage,
	}.Event(taskID), true, nil
}

// UnkeyedDispatchFailedEvent is the dispatch.failed event of a command that
// names no queue job, such as a retry.
func UnkeyedDispatchFailedEvent(taskID string, command taskops.Command) core.Event {
	return core.Event{TaskID: taskID, Kind: DispatchFailedEventKind, Payload: core.JSONPayload(map[string]any{
		"attempt": command.Attempt, "max_attempts": command.MaxAttempts, "error": command.FailureMessage,
	})}
}

func (m *memory) GetDispatchFailure(_ context.Context, taskID, jobID string) (DispatchFailure, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.tasks[taskID]; !ok {
		return DispatchFailure{}, false, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	failure, found := FirstDispatchFailure(m.events[taskID], jobID)
	return failure, found, nil
}

func (m *memory) RecordDispatchFailure(ctx context.Context, taskID string, failure DispatchFailure) (DispatchFailure, error) {
	if _, err := RequireActor(ctx); err != nil {
		return DispatchFailure{}, err
	}
	if err := failure.Validate(); err != nil {
		return DispatchFailure{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[taskID]; !ok {
		return DispatchFailure{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if recorded, found := FirstDispatchFailure(m.events[taskID], failure.JobID); found {
		return recorded, nil
	}
	m.appendEventLocked(ctx, failure.Event(taskID))
	return failure, nil
}

func (m *memory) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if command.Kind == core.TaskStartOver {
		return core.Task{}, fmt.Errorf("task start over requires StartOverTaskCommand")
	}
	if !lease.ValidFor(id) {
		return core.Task{}, fmt.Errorf("task lifecycle mutation requires a valid taskops lease")
	}
	ctx = withStableDecisionPolicy(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyTaskCommandLocked(ctx, id, command)
}

func (m *memory) applyTaskCommandLocked(ctx context.Context, id string, command taskops.Command) (core.Task, error) {
	task, ok := m.tasks[id]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if command.ApprovedPlanVersion > 0 {
		versions := m.specs[id]
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval ||
			len(versions) == 0 || versions[len(versions)-1].Version != command.ApprovedPlanVersion ||
			!versions[len(versions)-1].Approved {
			taskops.NoteNoOpCommand(ctx)
			return task, nil
		}
	}
	if command.GateRefresh != nil && !GateRefreshDue(task, command.GateRefresh) {
		// Another observer or a competing act moved the gate on first
		// (component-submission-merge invariants 21 and 31).
		taskops.NoteNoOpCommand(ctx)
		return task, nil
	}
	fromState, fromStage := task.State, task.NextStage
	command, err := PrepareTaskCommand(command, task.State, task.GateKind, task.PlanState)
	if err != nil {
		return core.Task{}, err
	}
	state, err := core.TransitionTask(fromState, command.Kind)
	if err != nil {
		return core.Task{}, err
	}
	if !m.verifyReviewReadyLocked(task) {
		if state == core.TaskApproved || state == core.TaskMerged {
			return core.Task{}, fmt.Errorf("verification is required before approval or merge")
		}
		returns := ReviewReturnsToVerify(task, m.polishFailureLocked(task))
		if command.NextStage == core.StageReview && returns {
			command.NextStage = core.StageVerify
		}
		if command.RecoveryStage == core.StageReview && returns {
			command.RecoveryStage = core.StageVerify
		}
	}
	planMove, err := TaskCommandPlanStateMove(id, task.PlanState, command.PlanState)
	if err != nil {
		return core.Task{}, err
	}
	if err := ValidateTaskCommandPlanVersion(command); err != nil {
		return core.Task{}, err
	}
	var final *core.TaskApproval
	if command.FinalApproval != nil {
		prepared, prepareErr := PrepareFinalTaskApproval(task, command.Kind, *command.FinalApproval, time.Now())
		if prepareErr != nil {
			return core.Task{}, prepareErr
		}
		final = &prepared
	}
	var bypass *core.Event
	if command.Bypass != nil {
		event, bypassErr := PrepareMergeBypass(task, command.Kind, *command.Bypass, final)
		if bypassErr != nil {
			return core.Task{}, bypassErr
		}
		bypass = &event
	}
	reviewed := ReviewedMerge(task.State, task.GateKind, command.Kind)
	if err := m.taskDecisionMergeRefusalLocked(ctx, task, state, reviewed); err != nil {
		return core.Task{}, err
	}
	decisions, err := PrepareTaskDecisions(ctx, nil, id, command.Decisions)
	if err != nil {
		return core.Task{}, err
	}
	var planOrder core.WorkOrder
	if decisions != nil {
		planOrder = m.workOrders[decisions.claim.WorkOrderID]
	}
	recordDecisions, err := planTaskDecisions(ctx, m.decisionRowsLocked(ctx), id, decisions, planOrder)
	if err != nil {
		return core.Task{}, err
	}
	if command.PlanVersion != nil {
		// The submitted plan version commits with its plan-state move and its
		// risk order (taskops.Command.PlanVersion; req-task-plan-state AC-1.2).
		spec := *command.PlanVersion
		spec.TaskID = id
		if _, err := m.createSpecVersionLocked(ctx, spec); err != nil {
			return core.Task{}, err
		}
		if err := m.recordSubmittedDecisionsLocked(ctx, planOrder, "", recordDecisions); err != nil {
			return core.Task{}, err
		}
	}
	fromPlanState := task.PlanState
	if command.GateRefresh != nil {
		// The stale mark commits with the transition, so no reader sees an
		// unreviewed head still offered at the gate (req-review-gates-evidence
		// AC-4.7).
		task = ApplyGateRefreshMark(task, *command.GateRefresh)
		m.supersedeVerificationLocked(ctx, id, command.GateRefresh.Head)
		m.appendEventLocked(ctx, GateRefreshStaleEvent(task.Workspace, id, *command.GateRefresh))
	}
	task.State = state
	task.GateKind = core.GateKindFor(state, command.Kind)
	if command.ProjectStages {
		task.NextStage = command.NextStage
		task.RecoveryStage = command.RecoveryStage
	}
	if planMove != nil {
		task.PlanState = command.PlanState.To
	}
	m.tasks[id] = task
	if core.TaskTerminal(state) {
		m.deleteProposedTaskContextLocked(task.ID)
		actor := ActorFromContext(ctx)
		m.cancelTaskWorkOrdersLocked(ctx, id, command.Kind, actor.ID, actor.Role, time.Now().UTC())
	}
	// The failure that parks the task precedes its state change
	// (component-durable-queue rule 9). The memory lookup cannot fail.
	if failed, due, _ := CommandDispatchFailure(id, command, func(jobID string) (bool, error) {
		_, exists := FirstDispatchFailure(m.events[id], jobID)
		return exists, nil
	}); due {
		m.appendEventLocked(ctx, failed)
	}
	m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": command.Kind})})
	if planMove != nil {
		m.appendEventLocked(ctx, *planMove)
		if err := m.planActAtomicStepLocked(ctx, planActAtomicPlanMoved, ""); err != nil {
			return core.Task{}, err
		}
	}
	if planMove != nil || command.PlanVersion != nil {
		if err := m.applyPlanRiskMoveLocked(ctx, task, fromPlanState, command.PlanState.Cause, command.PlanVersion != nil, time.Now().UTC()); err != nil {
			return core.Task{}, err
		}
	}
	if final != nil {
		workspace := task.Workspace
		if scoped, ok := WorkspaceFromContext(ctx); ok && scoped != "" {
			workspace = scoped
		}
		m.insertTaskApprovalLocked(ctx, memoryScopedKey{workspace: workspace, id: id}, *final)
	}
	if bypass != nil {
		m.appendEventLocked(ctx, *bypass)
	}
	if command.FailureMessage != "" && command.Kind != core.TaskDispatchFailFinal {
		m.appendEventLocked(ctx, UnkeyedDispatchFailedEvent(id, command))
	}
	m.recordDependencyOutcomeLocked(ctx, id, state, time.Now().UTC())
	if command.ProjectStages {
		m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": command.NextStage, "recovery_stage": command.RecoveryStage, "state": state})})
	}
	if task.ParentTaskID != "" && core.TaskTerminal(state) {
		m.closeBlueprintParentLocked(ctx, task.ParentTaskID)
	}
	if command.Kind == core.TaskRecover && m.closeBlueprintParentLocked(ctx, task.ID) {
		task = m.tasks[task.ID]
	}
	if core.TaskTerminal(state) {
		if err := SettleTaskDecisions(ctx, m.decisionRowsLocked(ctx), id, state, reviewed); err != nil {
			return core.Task{}, err
		}
	}
	return task, nil
}

func (m *memory) closeBlueprintParentLocked(ctx context.Context, parentID string) bool {
	parent, ok := m.tasks[parentID]
	if !ok {
		return false
	}
	from := parent.State
	closed, err := core.TransitionTask(from, core.TaskBlueprintClose)
	if err != nil {
		return false
	}
	childCount := 0
	for _, child := range m.tasks {
		if child.ParentTaskID != parentID {
			continue
		}
		childCount++
		if !core.TaskTerminal(child.State) {
			return false
		}
	}
	if childCount == 0 {
		return false
	}
	parent.State = closed
	parent.GateKind = core.GateKindFor(closed, core.TaskBlueprintClose)
	m.tasks[parent.ID] = parent
	m.deleteProposedTaskContextLocked(parent.ID)
	actor := ActorFromContext(ctx)
	m.cancelTaskWorkOrdersLocked(ctx, parent.ID, core.TaskBlueprintClose, actor.ID, actor.Role, time.Now().UTC())
	m.appendEventLocked(ctx, core.Event{TaskID: parent.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": from, "to": closed, "command": core.TaskBlueprintClose})})
	m.appendEventLocked(ctx, core.Event{TaskID: parent.ID, Kind: "blueprint.closed", Payload: core.JSONPayload(map[string]any{"children": childCount, "terminal_states": []core.TaskState{core.TaskMerged, core.TaskClosed}})})
	m.recordDependencyOutcomeLocked(ctx, parent.ID, closed, time.Now().UTC())
	// A lapse writes only to memory here, so it cannot fail.
	_ = SettleTaskDecisions(ctx, m.decisionRowsLocked(ctx), parent.ID, closed, false)
	return true
}
