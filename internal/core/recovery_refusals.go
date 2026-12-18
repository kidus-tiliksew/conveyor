package core

import (
	"errors"
	"fmt"
	"strings"
)

// RecoveryOperation names the act that a shared recovery guard refused. The
// guard's message states a neutral fact about the task or the order, and the
// operation states what this act did not do and who takes the next step, so a
// claim never reads as a failed recovery and a recovery never reads as a
// failed claim (req-refusal-next-step AC-1.1; DEC-184(1);
// feature-refusal-next-step change 4).
type RecoveryOperation string

const (
	// RecoveryOpClaim is an agent's claim of a queued or stale order.
	RecoveryOpClaim RecoveryOperation = "claim"
	// RecoveryOpRecover is a person's recovery of a work order.
	RecoveryOpRecover RecoveryOperation = "recover"
	// RecoveryOpRedispatch is a work order's redispatch.
	RecoveryOpRedispatch RecoveryOperation = "redispatch"
	// RecoveryOpTaskRedispatch is a person's redispatch of a task.
	RecoveryOpTaskRedispatch RecoveryOperation = "task_redispatch"
	// RecoveryOpClose is a person's close of a task.
	RecoveryOpClose RecoveryOperation = "close"
)

// Unchanged is what the refused act did not do.
func (op RecoveryOperation) Unchanged() string {
	switch op {
	case RecoveryOpClaim:
		return "Conveyor did not give you a claim on the work order."
	case RecoveryOpRedispatch:
		return "Conveyor did not queue the work order again."
	case RecoveryOpTaskRedispatch:
		return "Conveyor did not queue the task again."
	case RecoveryOpClose:
		return "Conveyor did not close the task."
	}
	return "Conveyor did not recover the work order."
}

// Actor is who takes the status step of a refused act: the calling agent for
// a claim and a person for every other act.
func (op RecoveryOperation) Actor() RefusalActor {
	if op == RecoveryOpClaim {
		return RefusalThisAgent
	}
	return RefusalOperator
}

// Stable codes of recovery and redispatch refusals (req-refusal-next-step
// AC-1.3). The dashboard keys its choice-refusal text on these codes and on no
// message text (component-web-dashboard invariant 13).
const (
	OrderNotRecoverableCode           = "order_not_recoverable"
	OrderPlanRevisionPendingCode      = "order_plan_revision_pending"
	OrderRecoveryChangedCode          = "order_recovery_changed"
	OrderRecoveryRequestIDMissingCode = "order_recovery_request_id_missing"
	TaskAlreadyActiveCode             = "task_already_active"
	TaskPlanRevisionPendingCode       = "task_plan_revision_pending"
	PlanRevisionUnreadableCode        = "plan_revision_unreadable"
	TaskStageHeldCode                 = "task_stage_held"
	TaskNoNextStageCode               = "task_no_next_stage"
	TaskTerminalCode                  = "task_terminal"
	OrderSupersededCode               = "order_superseded"
	OrderMergeGateCode                = "order_merge_gate"
	OrderTaskTerminalCode             = "order_task_terminal"
	OrderInvalidStageCode             = "order_invalid_stage"
	OrderPlanPassedCode               = "order_plan_passed"
	VerifySupersededCode              = "verify_superseded"
	OrderAdvancedReviewCode           = "order_advanced_review"
	OrderAdvancedVerifyCode           = "order_advanced_verify"
	VerifyDisabledCode                = "verify_disabled"
	VerifyStageChangedCode            = "verify_stage_changed"
	VerifyHeadMissingCode             = "verify_head_missing"
	VerifyHeadMismatchCode            = "verify_head_mismatch"
	InvalidTransitionCode             = "invalid_transition"
	OrderNotStaleCode                 = "order_not_stale"
	OrderClaimActiveCode              = "order_claim_active"
	OrderPreviouslyClaimedCode        = "order_previously_claimed"
)

// RecoveryRefusal builds a refusal of op on a task's order: code and message
// state the cause, op states what did not change, and the status step names
// the real task ID with op's actor.
func RecoveryRefusal(cause error, op RecoveryOperation, taskID, code, message string) *Refusal {
	return NewRefusal(cause, code, message, op.Unchanged(), StatusStep(taskID, op.Actor()))
}

// planRevisionStep is the operator's step while a plan revision request waits
// for its decision.
func planRevisionStep(taskID string) *RefusalStep {
	return &RefusalStep{
		Actor:   RefusalOperator,
		Text:    "Decide the plan revision request on the task.",
		Command: "conveyor task status " + taskID,
	}
}

// PlanRevisionPendingMessage is the plain sentence of a pending plan revision
// decision.
const PlanRevisionPendingMessage = "The task waits for a decision on its plan revision request."

// PlanRevisionUnreadableMessage is the plain sentence of an unreadable plan
// revision request.
const PlanRevisionUnreadableMessage = "Conveyor cannot read the plan revision request of this task."

// OrderPlanRevisionRefusal refuses op on an order while its task waits for a
// plan revision decision, or while that request cannot be read.
func OrderPlanRevisionRefusal(cause error, op RecoveryOperation, taskID string, unreadable bool) *Refusal {
	if unreadable {
		return RecoveryRefusal(cause, op, taskID, PlanRevisionUnreadableCode, PlanRevisionUnreadableMessage)
	}
	return NewRefusal(cause, OrderPlanRevisionPendingCode, PlanRevisionPendingMessage, op.Unchanged(), planRevisionStep(taskID))
}

// TaskPlanRevisionRefusal refuses a task redispatch while the task waits for a
// plan revision decision, or while that request cannot be read.
func TaskPlanRevisionRefusal(cause error, taskID string, unreadable bool) *Refusal {
	op := RecoveryOpTaskRedispatch
	if unreadable {
		return RecoveryRefusal(cause, op, taskID, PlanRevisionUnreadableCode, PlanRevisionUnreadableMessage)
	}
	return NewRefusal(cause, TaskPlanRevisionPendingCode, PlanRevisionPendingMessage, op.Unchanged(), planRevisionStep(taskID))
}

// workOrderStateSentence states an order's state in plain words, so a claimed
// order and a finished order read apart.
func workOrderStateSentence(state WorkOrderState) string {
	switch state {
	case WorkOrderClaimed:
		return "An agent holds a live claim on this work order."
	case WorkOrderQueued:
		return "This work order waits in the queue and has not run yet."
	case WorkOrderSubmitted:
		return "This work order is submitted."
	case WorkOrderCompleted:
		return "This work order is finished."
	case WorkOrderCancelled:
		return "This work order was cancelled."
	case WorkOrderStale:
		return "This work order is stale."
	case WorkOrderTimedOut:
		return "This work order timed out."
	}
	return "This work order is not in a state that Conveyor can recover."
}

// OrderNotRecoverable is the recover route's state refusal: the order is not
// released, expired, or retry-suppressed. The message names the state, so a
// claimed order and a finished one read apart.
func OrderNotRecoverable(order WorkOrder) *Refusal {
	return RecoveryRefusal(
		fmt.Errorf("work order %s is not released, expired, or retry-suppressed", order.ID),
		RecoveryOpRecover, order.TaskID, OrderNotRecoverableCode,
		workOrderStateSentence(order.State)+" Conveyor recovers a work order only after it is released, expires, or has its retries paused.",
	)
}

// orderNotRecoverableFrom is the recover route's refusal of a claimed order or
// of an order in a state that recovery never accepts.
func orderNotRecoverableFrom(order WorkOrder, cause error) *Refusal {
	return RecoveryRefusal(cause, RecoveryOpRecover, order.TaskID, OrderNotRecoverableCode,
		workOrderStateSentence(order.State)+" Conveyor recovers a work order only after it is released, expires, or has its retries paused.")
}

// WorkOrderRecoverStateRefusalError is WorkOrderRecoverStateRefusal as the
// typed refusal, or nil when the route accepts the order's state.
func WorkOrderRecoverStateRefusalError(order WorkOrder) *Refusal {
	if RecoverableQueuedWorkOrder(order) || order.State == WorkOrderStale || order.State == WorkOrderTimedOut {
		return nil
	}
	return OrderNotRecoverable(order)
}

// NextActionRecoverRefusalError is NextActionRecoverRefusal as the typed
// refusal, or nil when the route would accept the order. A stamped recovery
// refusal keeps its stamped text.
func NextActionRecoverRefusalError(order WorkOrder) *Refusal {
	if order.State == WorkOrderClaimed {
		return orderNotRecoverableFrom(order, fmt.Errorf("work order %s cannot be recovered while it is claimed", order.ID))
	}
	if order.RecoveryRefusal != "" {
		return nil
	}
	switch order.State {
	case WorkOrderQueued, WorkOrderStale, WorkOrderTimedOut:
		return WorkOrderRecoverStateRefusalError(order)
	default:
		return orderNotRecoverableFrom(order, fmt.Errorf("work order %s cannot be recovered from %s", order.ID, order.State))
	}
}

// Task redispatch refusals. Each wraps the error it replaces, so the route's
// diagnostics and errors.Is checks keep their result.

// TaskAlreadyActive refuses a redispatch of a running task.
func TaskAlreadyActive(taskID string) *Refusal {
	return RecoveryRefusal(fmt.Errorf("%s", TaskRedispatchActiveRefusal), RecoveryOpTaskRedispatch, taskID,
		TaskAlreadyActiveCode, "The task is already running.")
}

// TaskNoNextStage refuses a redispatch of a task with no stage to resume at.
func TaskNoNextStage(taskID string) *Refusal {
	return RecoveryRefusal(fmt.Errorf("%s", TaskRedispatchNoStageRefusal), RecoveryOpTaskRedispatch, taskID,
		TaskNoNextStageCode, "The task has no next stage to go back to.")
}

// TaskStageHeldMessage is the plain sentence of a task whose stage a work
// order holds.
const TaskStageHeldMessage = "A work order holds the current stage of the task."

// TaskStageHeld refuses a task redispatch while a work order holds its stage.
// cause is the store's held-order error.
func TaskStageHeld(cause error, taskID string) *Refusal {
	return RecoveryRefusal(cause, RecoveryOpTaskRedispatch, taskID, TaskStageHeldCode, TaskStageHeldMessage)
}

// TaskTerminalMessage is the plain sentence of a merged or closed task.
const TaskTerminalMessage = "The task is already merged or closed."

// TaskTerminalRefusal refuses op on a merged or closed task. cause is the
// store's terminal-task error.
func TaskTerminalRefusal(cause error, op RecoveryOperation, taskID string) *Refusal {
	return RecoveryRefusal(cause, op, taskID, TaskTerminalCode, TaskTerminalMessage)
}

// taskStateSentences state a task state in plain words.
var taskStateSentences = map[TaskState]string{
	TaskClaiming: "The task is still being taken in.",
	TaskQueued:   "The task is already in the queue.",
	TaskRunning:  "The task is already running.",
	TaskAwaiting: "The task waits for a decision from a person.",
	TaskApproved: "The task is approved and waits to merge.",
	TaskMerged:   "The task is already merged.",
	TaskClosed:   "The task is already closed.",
	TaskParked:   "The task is parked.",
}

// workOrderTransitionSentences state a work order state in plain words.
var workOrderTransitionSentences = map[WorkOrderState]string{
	WorkOrderQueued:    "The work order is already in the queue.",
	WorkOrderClaimed:   "An agent is already working on the work order.",
	WorkOrderSubmitted: "The work order is already submitted.",
	WorkOrderCompleted: "The work order is already finished.",
	WorkOrderCancelled: "The work order was cancelled.",
	WorkOrderStale:     "The work order is stale.",
	WorkOrderTimedOut:  "The work order timed out.",
}

// InvalidTransitionRefusal refuses op when the lifecycle refuses its command
// from the current state. The message names the current state in plain
// words, with no command, ID, or list of allowed transitions. It returns nil
// when err holds no refused transition.
func InvalidTransitionRefusal(err error, op RecoveryOperation, taskID string) *Refusal {
	var transition *ErrInvalidTransition
	if !errors.As(err, &transition) {
		return nil
	}
	message := "The current state does not allow this act."
	from, _, _ := strings.Cut(transition.From, "/")
	switch transition.Space {
	case TaskLifecycle:
		if sentence, ok := taskStateSentences[TaskState(from)]; ok {
			message = sentence
		}
	case WorkOrderLifecycle:
		if sentence, ok := workOrderTransitionSentences[WorkOrderState(from)]; ok {
			message = sentence
		}
	}
	return RecoveryRefusal(err, op, taskID, InvalidTransitionCode, message)
}

// Order redispatch refusals of a work order that is not stale, that holds a
// live claim, or that an agent claimed before.

// OrderNotStale refuses a redispatch of an order that is not stale.
func OrderNotStale(order WorkOrder) *Refusal {
	return RecoveryRefusal(fmt.Errorf("work order %s is not stale and cannot be redispatched", order.ID),
		RecoveryOpRedispatch, order.TaskID, OrderNotStaleCode, "The work order is not stale.")
}

// OrderClaimActive refuses a redispatch of an order under a live claim.
func OrderClaimActive(order WorkOrder) *Refusal {
	return RecoveryRefusal(fmt.Errorf("work order %s has an active claim and cannot be redispatched", order.ID),
		RecoveryOpRedispatch, order.TaskID, OrderClaimActiveCode, "An agent holds a live claim on the work order.")
}

// OrderPreviouslyClaimed refuses a redispatch of an order that an agent
// claimed before. Such an order needs a person's recovery.
func OrderPreviouslyClaimed(order WorkOrder) *Refusal {
	return RecoveryRefusal(fmt.Errorf("work order %s was already claimed and requires operator recovery", order.ID),
		RecoveryOpRedispatch, order.TaskID, OrderPreviouslyClaimedCode, "An agent claimed the work order before, so it needs a person to recover it.")
}

// OrderRecoveryChanged refuses a recovery whose order changed while Conveyor
// recovered it. cause is the backend's concurrent-change error.
func OrderRecoveryChanged(cause error, taskID string) *Refusal {
	return RecoveryRefusal(cause, RecoveryOpRecover, taskID, OrderRecoveryChangedCode, "The work order changed while Conveyor recovered it.")
}

// OrderRecoveryRequestIDMissing refuses a recovery request with no request ID.
// The request has not resolved an order, so the step names the status read
// in words only when taskID is empty.
func OrderRecoveryRequestIDMissing(cause error, taskID string) *Refusal {
	return RecoveryRefusal(cause, RecoveryOpRecover, taskID, OrderRecoveryRequestIDMissingCode, "The recovery request has no request ID.")
}
