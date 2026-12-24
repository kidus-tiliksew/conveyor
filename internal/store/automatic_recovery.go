package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// AutomaticRecoveryKind is the pure decision for one order at one clock tick.
type AutomaticRecoveryKind string

const (
	AutomaticRecoveryNone       AutomaticRecoveryKind = "none"
	AutomaticRecoverySchedule   AutomaticRecoveryKind = "schedule"
	AutomaticRecoveryRecover    AutomaticRecoveryKind = "recover"
	AutomaticRecoveryRedispatch AutomaticRecoveryKind = "redispatch"
	AutomaticRecoveryExhausted  AutomaticRecoveryKind = "exhausted"
)

// AutomaticRecoveryDecision is the first matching AR-3 row. Number is the
// window-local recovery about to be scheduled or performed, or the count that
// hit the bound when Kind is exhausted. At is the schedule time, or now for
// an act. WindowStartedAt is the window the act will stamp.
type AutomaticRecoveryDecision struct {
	Kind            AutomaticRecoveryKind
	At              time.Time
	Number          int
	WindowStartedAt time.Time
}

// DecideAutomaticRecovery is the shared clock decision. The first matching
// row wins. Callers fill order.RecoveryRefusal from WorkOrderRecoveryRefusal
// before calling, and apply deadline transitions before that. It admits no
// order of a task that is not queued or running; the clock uses
// DecideAutomaticRecoveryAtPlanGate so the plan gate's risk order is decided
// too.
func DecideAutomaticRecovery(policy config.RecoveryPolicy, task core.Task, order core.WorkOrder, now time.Time) AutomaticRecoveryDecision {
	return DecideAutomaticRecoveryAtPlanGate(policy, task, order, "", now)
}

// DecideAutomaticRecoveryAtPlanGate is DecideAutomaticRecovery with the one
// exception of component-work-orders invariant 46: planGateRiskOrderID names
// the risk order of the plan version at the plan approval gate of an
// enforcing task, as PlanGateRiskOrderID returns it, and the decision then
// applies to that order while the task is awaiting_human. Every other
// exclusion still applies. An empty ID admits no order of a gated task
// (req-bounded-automatic-recovery AC-1.1, AC-2.3; DEC-117(4)).
func DecideAutomaticRecoveryAtPlanGate(policy config.RecoveryPolicy, task core.Task, order core.WorkOrder, planGateRiskOrderID string, now time.Time) AutomaticRecoveryDecision {
	if !AutomaticRecoveryTaskAdmits(task, order, planGateRiskOrderID) {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	if order.State == core.WorkOrderClaimed && liveClaim(order, now) {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	if order.RetrySuppressionReason != "" && order.RetrySuppressionReason != core.AttemptRetriesExhaustedReason {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	if order.Checkpoint.Open() {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	if order.RecoveryRefusal != "" {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	if policy.AutomaticRecoveries == 0 {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	recoverable, redispatch := recoverableOrder(order, now)
	if !recoverable {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	count := order.AutomaticRecoveryCount
	windowStart := order.AutomaticRecoveryWindowStartedAt
	if !windowStart.IsZero() && !now.Before(windowStart.Add(policy.Window)) {
		count = 0
		windowStart = time.Time{}
	}
	if count >= policy.AutomaticRecoveries {
		return AutomaticRecoveryDecision{
			Kind:            AutomaticRecoveryExhausted,
			Number:          count,
			WindowStartedAt: order.AutomaticRecoveryWindowStartedAt,
		}
	}
	number := count + 1
	if order.NextAutomaticRecoveryAt.IsZero() {
		return AutomaticRecoveryDecision{
			Kind:            AutomaticRecoverySchedule,
			At:              now.Add(AutomaticRecoveryDelay(number)),
			Number:          number,
			WindowStartedAt: windowStart,
		}
	}
	if order.NextAutomaticRecoveryAt.After(now) {
		return AutomaticRecoveryDecision{Kind: AutomaticRecoveryNone}
	}
	kind := AutomaticRecoveryRecover
	if redispatch {
		kind = AutomaticRecoveryRedispatch
	}
	if windowStart.IsZero() {
		windowStart = now
	}
	return AutomaticRecoveryDecision{Kind: kind, At: now, Number: number, WindowStartedAt: windowStart}
}

// AutomaticRecoveryTaskAdmits is the task half of the decision. The clock
// acts for the orders of a queued or running task. The one exception is the
// risk order of the plan version at the plan approval gate of an
// awaiting_human task whose frozen risk mode is enforce: planGateRiskOrderID
// names it, and only that order is admitted. A recovery of it returns the
// order to the queue, applies no task command, records no approval, and
// leaves the gate as it is (component-work-orders invariant 46 and its State
// and failure entry "Stopped risk order of a task at a gate"; DEC-117(4)).
func AutomaticRecoveryTaskAdmits(task core.Task, order core.WorkOrder, planGateRiskOrderID string) bool {
	if core.TaskTerminal(task.State) {
		return false
	}
	if task.State == core.TaskQueued || task.State == core.TaskRunning {
		return true
	}
	return planGateRiskOrderID != "" && order.ID == planGateRiskOrderID && order.Stage == core.StageRisk &&
		order.TaskID == task.ID && PlanGateRiskTask(task)
}

// PlanGateRiskTask reports whether the task waits where the exception of
// invariant 46 applies: awaiting_human at the plan_approval gate with a frozen
// risk mode of enforce. Under record, and at every other gate, the clock
// leaves the task's orders alone.
func PlanGateRiskTask(task core.Task) bool {
	return task.State == core.TaskAwaiting && task.GateKind == core.GateKindPlanApproval && task.SetupContract.Risk.Enforcing()
}

// PlanGateRiskOrderID returns the ID of the open risk order whose subject is
// gateVersion, the plan version at the task's plan approval gate, or empty
// when the task is not a PlanGateRiskTask or the version has no open risk
// order. An earlier plan version's order and a head's order never match.
// Every backend resolves gateVersion as the task's latest plan version, the
// version the gate holds, inside the clock's per-task transaction or mutex.
func PlanGateRiskOrderID(task core.Task, orders []core.RiskOrder, gateVersion int) string {
	if !PlanGateRiskTask(task) || gateVersion <= 0 {
		return ""
	}
	for _, order := range orders {
		if order.Order.TaskID == task.ID && order.Order.Stage == core.StageRisk && order.Subject.Kind() == riskpolicy.RiskSubjectPlan &&
			order.Subject.PlanVersion == gateVersion && order.Open() {
			return order.Order.ID
		}
	}
	return ""
}

// ScheduleAutomaticRecovery applies a schedule decision to the ledger. A
// window that rolled before the decision is reset here, as the decision
// counted it, so the stored count is the one the scheduled recovery stamps
// on and the projection's attempt is count+1 on every backend.
func ScheduleAutomaticRecovery(order *core.WorkOrder, decision AutomaticRecoveryDecision) {
	order.NextAutomaticRecoveryAt = decision.At
	order.AutomaticRecoveryCount = decision.Number - 1
	order.AutomaticRecoveryWindowStartedAt = decision.WindowStartedAt
}

// AutomaticRecoveryDelay is one minute times five to the power of n-1, capped
// at one hour. The loop refuses to multiply past the cap.
func AutomaticRecoveryDelay(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	delay := time.Minute
	cap := time.Hour
	for i := 1; i < n; i++ {
		if delay > cap/5 {
			return cap
		}
		delay *= 5
		if delay > cap {
			return cap
		}
	}
	if delay > cap {
		return cap
	}
	return delay
}

// RecoverableStop is the allowlist ListElapsedWorkOrderTaskIDs mirrors in SQL.
// An unanswered checkpoint or any suppression reason other than attempt-retry
// exhaustion is not recoverable. Claimed orders are recoverable only after
// the claim lease has expired; the clock's deadline pass turns those into
// queued orders with outcome expired before it decides. A plain release is
// recoverable as PlainReleaseStop states. The caller passes the copy that
// AutomaticRecoveryDecisionOrder returns, so a release that a plan revision
// request made is not.
func RecoverableStop(order core.WorkOrder, now time.Time) bool {
	ok, _ := recoverableOrder(order, now)
	return ok
}

// PlainReleaseStop reports whether order is a queued order that an agent
// released with no decision request: its last attempt ended released, retry
// stays suppressed with no suppression reason, it has no unanswered stop, and
// it is not a review seat. A released review seat belongs to its round's own
// recovery (component-review invariant 29). A release that a plan revision
// request made reads as a plain release in the stored row, so the decision
// reads it through AutomaticRecoveryDecisionOrder, which names that cause
// (req-bounded-automatic-recovery AC-1.1, AC-1.6, AC-2.4;
// feature-stops-clear-themselves change 1; DEC-185(1)).
func PlainReleaseStop(order core.WorkOrder) bool {
	return order.State == core.WorkOrderQueued && order.LastAttemptOutcome == core.WorkOrderOutcomeReleased &&
		order.RetrySuppressed && order.RetrySuppressionReason == "" && !order.Checkpoint.Open() &&
		order.Stage != core.StageReview
}

// PlanRevisionRequestedEventKind is the event a plan revision request
// appends beside its release, on every backend.
const PlanRevisionRequestedEventKind = "work_order.plan_revision_requested"

// PlanRevisionAttempt names one attempt that a plan revision request
// released: the order and the attempt that the request's event names.
type PlanRevisionAttempt struct {
	WorkOrderID string
	AttemptID   string
}

// PlanRevisionAttempts is the set of released attempts that plan revision
// requests made, as the clock reads them for one task.
type PlanRevisionAttempts map[PlanRevisionAttempt]struct{}

// PlanRevisionReleaseCandidate reports whether a plan revision request can
// have made the order's last release: a queued implement order whose last
// attempt ended released. Only such an order needs the event lookup.
func PlanRevisionReleaseCandidate(order core.WorkOrder) bool {
	return order.Stage == core.StageImplement && order.State == core.WorkOrderQueued &&
		order.LastAttemptOutcome == core.WorkOrderOutcomeReleased && order.LastAttemptID != ""
}

// PlanRevisionAttemptOf reads the order and attempt of one
// work_order.plan_revision_requested event. It reports false for another
// kind or a payload that names no order or attempt.
func PlanRevisionAttemptOf(event core.Event) (PlanRevisionAttempt, bool, error) {
	if event.Kind != PlanRevisionRequestedEventKind {
		return PlanRevisionAttempt{}, false, nil
	}
	var payload struct {
		WorkOrderID string `json:"work_order_id"`
		AttemptID   string `json:"attempt_id"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return PlanRevisionAttempt{}, false, fmt.Errorf("read plan revision request event %d: %w", event.ID, err)
	}
	if payload.WorkOrderID == "" || payload.AttemptID == "" {
		return PlanRevisionAttempt{}, false, nil
	}
	return PlanRevisionAttempt{WorkOrderID: payload.WorkOrderID, AttemptID: payload.AttemptID}, true, nil
}

// AutomaticRecoveryDecisionOrder returns the copy of order that the shared
// decision reads. When requested holds the order's last released attempt,
// the copy carries the plan revision reason as its suppression reason, so the
// decision leaves the order to the operator (req-bounded-automatic-recovery
// AC-2.4). The match is by order and attempt, so an earlier request never
// holds back a later plain release. The copy is for the decision only: no
// caller writes it back.
func AutomaticRecoveryDecisionOrder(order core.WorkOrder, requested PlanRevisionAttempts) core.WorkOrder {
	if !PlanRevisionReleaseCandidate(order) {
		return order
	}
	if _, ok := requested[PlanRevisionAttempt{WorkOrderID: order.ID, AttemptID: order.LastAttemptID}]; ok {
		order.RetrySuppressionReason = core.WorkOrderReleaseReasonPlanRevisionRequested
	}
	return order
}

func recoverableOrder(order core.WorkOrder, now time.Time) (bool, bool) {
	if order.Checkpoint.Open() {
		return false, false
	}
	if order.RetrySuppressionReason != "" && order.RetrySuppressionReason != core.AttemptRetriesExhaustedReason {
		return false, false
	}
	// An order nobody has claimed since it entered the queue is waiting, not
	// stopped, so it schedules and counts nothing. A stored stale order is the
	// retired queue clock's mark: the clock returns it to queued first, and
	// only genuine attempt evidence then makes it recoverable
	// (component-work-orders invariants 5 and 46; DEC-117(2)).
	switch order.State {
	case core.WorkOrderTimedOut:
		return true, false
	case core.WorkOrderQueued:
		if order.LastAttemptOutcome == core.WorkOrderOutcomeExpired {
			return true, false
		}
		// An agent's release with no decision request is a mechanical stop
		// that the clock recovers after the backoff. Retry stays suppressed
		// until that recovery, so no session claims the order first. This
		// branch and the attempt-retry branch below are disjoint: a release
		// carries no suppression reason (component-work-orders invariants 16
		// and 46, as feature-stops-clear-themselves change 1 states them;
		// DEC-185(1)).
		if order.LastAttemptOutcome == core.WorkOrderOutcomeReleased {
			return PlainReleaseStop(order), false
		}
		if order.RetrySuppressed && order.RetrySuppressionReason == core.AttemptRetriesExhaustedReason {
			return true, false
		}
		return false, false
	case core.WorkOrderClaimed:
		if !liveClaim(order, now) && !order.LeaseExpiresAt.IsZero() {
			return true, false
		}
		return false, false
	default:
		return false, false
	}
}

func liveClaim(order core.WorkOrder, now time.Time) bool {
	return order.LeaseExpiresAt.IsZero() || order.LeaseExpiresAt.After(now)
}

// StampAutomaticRecovery applies the ledger of one automatic act. The window
// starts on the first recovery of the window. next_automatic_recovery_at is
// cleared. count is the stored count before this act; a rolled window counts
// as zero.
func StampAutomaticRecovery(order *core.WorkOrder, policy config.RecoveryPolicy, now time.Time) (number int, windowStart time.Time) {
	count := order.AutomaticRecoveryCount
	windowStart = order.AutomaticRecoveryWindowStartedAt
	if !windowStart.IsZero() && !now.Before(windowStart.Add(policy.Window)) {
		count = 0
		windowStart = time.Time{}
	}
	count++
	if windowStart.IsZero() {
		windowStart = now
	}
	order.AutomaticRecoveryCount = count
	order.AutomaticRecoveryWindowStartedAt = windowStart
	order.NextAutomaticRecoveryAt = time.Time{}
	return count, windowStart
}

// NextAutomaticRecoveryRecord is the next_automatic_recovery_at value of the
// event that records mechanical recovery number at time at: the earliest time
// the clock could recover the order again, or nil when the bound is spent. It
// uses the delay of the next recovery number also when the window ends sooner,
// as the schedule does. The value is a record for a reader. It sets no
// schedule and wakes no alarm.
func NextAutomaticRecoveryRecord(policy config.RecoveryPolicy, number int, at time.Time) any {
	if number >= policy.AutomaticRecoveries {
		return nil
	}
	return at.UTC().Truncate(time.Microsecond).Add(AutomaticRecoveryDelay(number + 1)).Format(time.RFC3339Nano)
}

// AnswerCheckpoint returns the checkpoint that a person's recovery leaves on
// the order: the same question, marked with the person and the time of the
// act. Only a person answers a stop, so any other actor gets the checkpoint
// back unchanged, and an answered one keeps its first mark. The result is a
// copy, because receipts and earlier reads can share the pointer.
func AnswerCheckpoint(ctx context.Context, checkpoint *core.WorkOrderCheckpoint, at time.Time) *core.WorkOrderCheckpoint {
	actor := ActorFromContext(ctx)
	if !checkpoint.Open() || actor.Role != core.ActorHuman || strings.TrimSpace(actor.ID) == "" {
		return checkpoint
	}
	answered := *checkpoint
	answered.Answer = &core.WorkOrderCheckpointAnswer{ActorID: actor.ID, At: at.UTC().Truncate(time.Microsecond)}
	return &answered
}

// ReleasedCheckpoint returns the checkpoint that a release stores and records.
// It drops an answer that the release supplied, because a session never
// answers its own stop.
func ReleasedCheckpoint(checkpoint *core.WorkOrderCheckpoint) *core.WorkOrderCheckpoint {
	if checkpoint == nil || checkpoint.Answer == nil {
		return checkpoint
	}
	asked := *checkpoint
	asked.Answer = nil
	return &asked
}

// ResetAutomaticRecoveryLedger clears the three order columns. An operator
// recovery or redispatch calls it, which starts a new window.
func ResetAutomaticRecoveryLedger(order *core.WorkOrder) {
	order.AutomaticRecoveryCount = 0
	order.AutomaticRecoveryWindowStartedAt = time.Time{}
	order.NextAutomaticRecoveryAt = time.Time{}
}

// ClearAutomaticRecoveryExhaustion clears the exhaustion suppression an
// operator redispatch must not keep. Recover already clears every suppression.
func ClearAutomaticRecoveryExhaustion(order *core.WorkOrder) {
	if order.RetrySuppressionReason == core.AutomaticRecoveryExhaustedReason {
		order.RetrySuppressed = false
		order.RetrySuppressionReason = ""
	}
}

// AutomaticRecoveryRequestID is unique across operator resets because
// redispatch_count is monotonic and never reset. recoveryNumber is the
// window-local count and is not part of the id.
func AutomaticRecoveryRequestID(orderID string, redispatchCount int) string {
	return "auto-recovery/" + orderID + "/" + itoa(redispatchCount+1)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
