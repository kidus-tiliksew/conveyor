package core

import (
	"errors"
	"testing"
	"time"
)

// The recover route and the next action share one queued eligibility: each
// queued flag alone or combined admits the order, a queued order without any
// is refused with the route's text, stale and timed-out orders are admitted,
// and other states keep their own refusals (component-work-orders, Recovery;
// req-operator-next-action AC-1.4).
func TestRecoverStateRefusalSharesTheRouteEligibility(t *testing.T) {
	retry := time.Date(2026, 10, 17, 10, 30, 0, 0, time.UTC)
	routeText := OrderNotRecoverableCode
	cases := []struct {
		name        string
		order       WorkOrder
		recoverable bool
		state       string
		nextAction  string
	}{
		{name: "queued never claimed", order: WorkOrder{State: WorkOrderQueued}, state: routeText, nextAction: routeText},
		{name: "queued after operator recovery", order: WorkOrder{State: WorkOrderQueued, OperatorDirection: "Continue.", RedispatchCount: 1, LastFailureMessage: WorkOrderReleaseReasonOperatorCheckpointReached, Checkpoint: &WorkOrderCheckpoint{DecisionRequest: "Confirm.", Class: WorkOrderCheckpointClassAuthorityConflict}}, state: routeText, nextAction: routeText},
		{name: "queued released", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeReleased}, recoverable: true},
		{name: "queued expired", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeExpired}, recoverable: true},
		{name: "queued retry-suppressed", order: WorkOrder{State: WorkOrderQueued, RetrySuppressed: true}, recoverable: true},
		{name: "queued retry scheduled", order: WorkOrder{State: WorkOrderQueued, NextRetryAt: retry}, recoverable: true},
		{name: "queued for its one retry after a failure", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeChildFailure}, state: routeText, nextAction: routeText},
		{name: "queued for its one retry after a stall", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeStalled}, state: routeText, nextAction: routeText},
		{name: "queued failure with its retry count", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeChildFailure, AutomaticRetryCount: 1}, recoverable: true},
		{name: "queued failure with a retry scheduled", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeChildFailure, NextRetryAt: retry}, recoverable: true},
		{name: "queued failure suppressed", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeChildFailure, RetrySuppressed: true}, recoverable: true},
		{name: "claimed for its one retry", order: WorkOrder{State: WorkOrderClaimed, LastAttemptOutcome: WorkOrderOutcomeChildFailure}, state: routeText, nextAction: routeText},
		{name: "queued all flags", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeReleased, RetrySuppressed: true, NextRetryAt: retry}, recoverable: true},
		{name: "stale", order: WorkOrder{State: WorkOrderStale}},
		{name: "timed out", order: WorkOrder{State: WorkOrderTimedOut}},
		{name: "claimed", order: WorkOrder{State: WorkOrderClaimed, LastAttemptOutcome: WorkOrderOutcomeReleased}, state: routeText, nextAction: routeText},
		{name: "submitted", order: WorkOrder{State: WorkOrderSubmitted}, state: routeText, nextAction: routeText},
		{name: "stamped refusal", order: WorkOrder{State: WorkOrderQueued, LastAttemptOutcome: WorkOrderOutcomeReleased, RecoveryRefusal: "frozen policy refuses"}, recoverable: true, nextAction: "frozen policy refuses"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.order.ID = "o"
			if got := RecoverableQueuedWorkOrder(tc.order); got != tc.recoverable {
				t.Fatalf("RecoverableQueuedWorkOrder = %v, want %v", got, tc.recoverable)
			}
			// The string projections are the typed refusals' messages, and the
			// code names the cause (req-refusal-next-step AC-1.3).
			stateErr := WorkOrderRecoverStateRefusalError(tc.order)
			if got := RefusalCodeOf(errOrNil(stateErr)); got != tc.state {
				t.Fatalf("WorkOrderRecoverStateRefusalError code = %q, want %q", got, tc.state)
			}
			if got := WorkOrderRecoverStateRefusal(tc.order); stateErr != nil && got != stateErr.Message || stateErr == nil && got != "" {
				t.Fatalf("WorkOrderRecoverStateRefusal = %q, want the refusal message", got)
			}
			nextErr := NextActionRecoverRefusalError(tc.order)
			got := NextActionRecoverRefusal(tc.order)
			switch {
			case tc.order.RecoveryRefusal != "":
				if got != tc.nextAction || nextErr != nil {
					t.Fatalf("NextActionRecoverRefusal = %q, want the stamped %q", got, tc.nextAction)
				}
			case RefusalCodeOf(errOrNil(nextErr)) != tc.nextAction || nextErr != nil && got != nextErr.Message:
				t.Fatalf("NextActionRecoverRefusal = %q (%v), want code %q", got, nextErr, tc.nextAction)
			}
			if stateErr != nil && (stateErr.Unchanged != RecoveryOpRecover.Unchanged() || *stateErr.NextStep != *StatusStep(tc.order.TaskID, RefusalOperator)) {
				t.Fatalf("state refusal = %+v", stateErr)
			}
		})
	}
}

// The predicate states exactly the route's 409 conditions for every task
// state (req-operator-next-action AC-1.4; component-next-action, Invariants 7).
func TestNextActionRedispatchRefusalStatesTheRouteConditions(t *testing.T) {
	held := []WorkOrder{{ID: "o", Stage: StageImplement, State: WorkOrderStale}}
	cases := []struct {
		name   string
		task   Task
		orders []WorkOrder
		want   string
	}{
		{"running", Task{ID: "t", State: TaskRunning, NextStage: StageImplement}, nil, TaskAlreadyActiveCode},
		{"queued and held", Task{ID: "t", State: TaskQueued, NextStage: StageImplement}, held, TaskStageHeldCode},
		{"queued with another stage next", Task{ID: "t", State: TaskQueued, NextStage: StageReview}, held, ""},
		{"queued with no orders", Task{ID: "t", State: TaskQueued, NextStage: StageImplement}, nil, ""},
		{"queued with no next stage", Task{ID: "t", State: TaskQueued}, held, ""},
		{"parked at its recovery stage", Task{ID: "t", State: TaskParked, RecoveryStage: StageImplement}, held, ""},
		{"parked at its next stage", Task{ID: "t", State: TaskParked, NextStage: StageImplement}, nil, ""},
		{"parked with no stage", Task{ID: "t", State: TaskParked}, nil, TaskNoNextStageCode},
		{"awaiting with a stage", Task{ID: "t", State: TaskAwaiting, NextStage: StageImplement}, nil, ""},
		{"awaiting with only a recovery stage", Task{ID: "t", State: TaskAwaiting, RecoveryStage: StageImplement}, nil, TaskNoNextStageCode},
		{"approved with a stage", Task{ID: "t", State: TaskApproved, NextStage: StageReview}, nil, ""},
		{"approved with no stage", Task{ID: "t", State: TaskApproved}, nil, TaskNoNextStageCode},
		{"claiming with a stage", Task{ID: "t", State: TaskClaiming, NextStage: StageImplement}, nil, ""},
		{"claiming with no stage", Task{ID: "t", State: TaskClaiming}, nil, TaskNoNextStageCode},
		{"merged with no stage", Task{ID: "t", State: TaskMerged}, nil, TaskNoNextStageCode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refusal := NextActionRedispatchRefusalError(tc.task, tc.orders)
			if got := RefusalCodeOf(errOrNil(refusal)); got != tc.want {
				t.Fatalf("refusal code = %q, want %q", got, tc.want)
			}
			if got := NextActionRedispatchRefusal(tc.task, tc.orders); refusal != nil && got != refusal.Message || refusal == nil && got != "" {
				t.Fatalf("refusal = %q, want the typed message", got)
			}
			if refusal != nil && (refusal.Unchanged != "Conveyor did not queue the task again." || *refusal.NextStep != *StatusStep("t", RefusalOperator)) {
				t.Fatalf("refusal = %+v", refusal)
			}
		})
	}
	for _, state := range []TaskState{TaskMerged, TaskClosed} {
		refusal := NextActionRedispatchRefusalError(Task{ID: "t", State: state, NextStage: StageImplement}, nil)
		_, err := TransitionTask(state, TaskRecover)
		var invalid *ErrInvalidTransition
		if err == nil || refusal == nil || refusal.Code != InvalidTransitionCode || !errors.As(refusal, &invalid) || refusal.Message != "The task is already "+string(state)+"." {
			t.Fatalf("%s refusal = %+v, want the transition refusal of %v", state, refusal, err)
		}
	}
}

// An unpersisted claim expiry holds the stage as the stored claim does, and
// the caller's projected orders stay unchanged.
func TestNextActionRedispatchRefusalReadsStoredClaims(t *testing.T) {
	orders := []WorkOrder{
		{ID: "claim", Stage: StageImplement, State: WorkOrderQueued, ClaimExpiryUnpersisted: true},
		{ID: "seat", Stage: StageReview, ReviewRound: 1, State: WorkOrderQueued},
	}
	task := Task{ID: "t", State: TaskQueued, NextStage: StageImplement}
	if got := NextActionRedispatchRefusalError(task, orders); got == nil || got.Code != TaskStageHeldCode || got.Unwrap().Error() != TaskHeldByWorkOrderRefusal+": task t waits on work order claim" {
		t.Fatalf("refusal = %+v, want the held stage", got)
	}
	if orders[0].State != WorkOrderQueued {
		t.Fatalf("projected order mutated: %s", orders[0].State)
	}
	orders[0].ClaimExpiryUnpersisted = false
	if got := NextActionRedispatchRefusal(task, orders); got != "" {
		t.Fatalf("persisted expiry refusal = %q", got)
	}
}

// errOrNil returns refusal as an error, or a nil error for a nil refusal.
func errOrNil(refusal *Refusal) error {
	if refusal == nil {
		return nil
	}
	return refusal
}
