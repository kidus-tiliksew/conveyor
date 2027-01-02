package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// WorkOrderEventPayload preserves lifecycle and attempt identity without
// duplicating execution authority. The event names the work order, the
// content-addressed governance digest, and, when the order holds a pin, each
// pinned document and decision by identity; persisted snapshots supply the
// bodies (req-design-delivery REQ-1; DEC-103).
// The text of a failed polish verification stays on the order, so its events
// name the context only.
func WorkOrderEventPayload(order core.WorkOrder) json.RawMessage {
	digest := order.GovernanceSnapshotDigest
	if digest == "" {
		digest, _ = EncodeGovernanceSnapshot(order.GovernanceSnapshot)
	}
	var references *core.GovernanceReferences
	if order.GovernanceSnapshot != nil {
		projected := core.GovernanceEventReferences(*order.GovernanceSnapshot)
		references = &projected
	}
	order.GovernanceSnapshot = nil
	order.ServedRequirementSnapshot = nil
	order.FailedPolishFeedback = ""
	order.GovernanceSnapshotDigest = digest
	payload := core.JSONPayload(order)
	if references == nil {
		return payload
	}
	return core.AppendJSONObjectField(payload, fmt.Sprintf(`"governance_references":%s`, core.JSONPayload(references)))
}

func (m *memory) persistGovernanceSnapshotLocked(order *core.WorkOrder) {
	digest, content := EncodeGovernanceSnapshot(order.GovernanceSnapshot)
	if digest == "" {
		return
	}
	if m.governanceSnapshots == nil {
		m.governanceSnapshots = map[string][]byte{}
	}
	if _, ok := m.governanceSnapshots[digest]; !ok {
		m.governanceSnapshots[digest] = append([]byte(nil), content...)
	}
	order.GovernanceSnapshotDigest = digest
}

const (
	ReviewClaimedWithoutVerdict = "claimed_without_verdict"
	ReviewExpiredWithoutVerdict = "expired_without_verdict"
)

// ReviewVerdictDiagnostic describes a review claim that has not reached the
// authoritative submit_review_verdict lifecycle operation. It is derived from
// work-order state and audit events, never from child-process output.
type ReviewVerdictDiagnostic struct {
	Status         string    `json:"status"`
	WorkOrderID    string    `json:"work_order_id"`
	ReviewRound    int       `json:"review_round,omitempty"`
	ReviewSeat     int       `json:"review_seat,omitempty"`
	ClaimedAt      time.Time `json:"claimed_at,omitempty"`
	LeaseExpiresAt time.Time `json:"lease_expires_at,omitempty"`
	Reason         string    `json:"reason"`
}

// ReviewVerdictDiagnostics derives missing-verdict state from durable
// work-order projections and lifecycle events. A queued order is classified as
// expired only when its latest claim lease elapsed without a later release or
// accepted review decision.
func ReviewVerdictDiagnostics(orders []core.WorkOrder, events []core.Event, now time.Time) []ReviewVerdictDiagnostic {
	var diagnostics []ReviewVerdictDiagnostic
	for _, order := range orders {
		if order.Stage != core.StageReview || (order.State != core.WorkOrderClaimed && order.State != core.WorkOrderQueued) {
			continue
		}
		claimedAt := order.ExecutionStartedAt
		leaseExpiresAt := order.LeaseExpiresAt
		claimIndex, releaseIndex, terminalIndex := -1, -1, -1
		for eventIndex, event := range events {
			if !reviewLifecycleEventMatches(order, event) {
				continue
			}
			switch event.Kind {
			case "work_order.claimed":
				claimIndex, claimedAt = eventIndex, event.At
				var claimed core.WorkOrder
				if json.Unmarshal(event.Payload, &claimed) == nil && !claimed.LeaseExpiresAt.IsZero() {
					leaseExpiresAt = claimed.LeaseExpiresAt
				}
			case "work_order.lease_renewed":
				if claimIndex >= 0 && eventIndex > claimIndex {
					var payload struct {
						LeaseExpiresAt time.Time `json:"lease_expires_at"`
					}
					if json.Unmarshal(event.Payload, &payload) == nil && !payload.LeaseExpiresAt.IsZero() {
						leaseExpiresAt = payload.LeaseExpiresAt
					}
				}
			case "work_order.released":
				releaseIndex = eventIndex
			case "review.completed", "review.accepted":
				terminalIndex = eventIndex
			}
		}
		base := ReviewVerdictDiagnostic{
			WorkOrderID: order.ID, ReviewRound: order.ReviewRound, ReviewSeat: order.ReviewSeat,
			ClaimedAt: claimedAt, LeaseExpiresAt: leaseExpiresAt,
		}
		if order.State == core.WorkOrderClaimed {
			if claimIndex >= 0 && terminalIndex > claimIndex {
				continue
			}
			base.Status = ReviewClaimedWithoutVerdict
			base.Reason = "review claim is active without a successful submit_review_verdict response"
			diagnostics = append(diagnostics, base)
			continue
		}
		if claimIndex < 0 || leaseExpiresAt.IsZero() || leaseExpiresAt.After(now) ||
			releaseIndex > claimIndex || terminalIndex > claimIndex {
			continue
		}
		base.Status = ReviewExpiredWithoutVerdict
		base.Reason = "review claim lease expired without terminal verdict submission"
		diagnostics = append(diagnostics, base)
	}
	sort.Slice(diagnostics, func(i, j int) bool {
		if diagnostics[i].LeaseExpiresAt.Equal(diagnostics[j].LeaseExpiresAt) {
			return diagnostics[i].WorkOrderID < diagnostics[j].WorkOrderID
		}
		return diagnostics[i].LeaseExpiresAt.Before(diagnostics[j].LeaseExpiresAt)
	})
	return diagnostics
}

// reviewLifecycleEventMatches reports whether a review lifecycle event belongs
// to the order: an event recorded on the order's job, or, for a release or
// a review kind, one whose payload names the order.
//
// A claim and a lease renewal belong to an order only through their job.
// Every store has always recorded a claim on the job of the order it claims,
// with that order as the payload, and a renewal on the job of the order it
// renews, with a payload of the attempt and the new lease and no order ID.
// No store writes either kind on another job or on no job. So the payload of
// a claim or a renewal is not read for an order ID, and a backend may select
// the claims and renewals of an open review order by job ID alone
// (MarkerReviewJobs; component-web-task-surfaces invariant 19).
func reviewLifecycleEventMatches(order core.WorkOrder, event core.Event) bool {
	if event.JobID != "" && event.JobID == order.JobID {
		return true
	}
	if event.Kind == "work_order.claimed" || event.Kind == "work_order.lease_renewed" {
		return false
	}
	var payload struct {
		ID                string `json:"id"`
		ReviewWorkOrderID string `json:"review_work_order_id"`
	}
	return json.Unmarshal(event.Payload, &payload) == nil && (payload.ID == order.ID || payload.ReviewWorkOrderID == order.ID)
}

// InterruptedReviewRecoveryState describes only the latest round's incomplete
// seats whose worker attempts expired or were retry-suppressed. Completed seats
// remain authoritative and are never recreated.
type InterruptedReviewRecoveryState struct {
	Needed         bool             `json:"needed"`
	ReviewRound    int              `json:"review_round"`
	Reason         string           `json:"reason"`
	EligibleOrders []core.WorkOrder `json:"eligible_orders"`
	RetainedOrders []core.WorkOrder `json:"retained_orders"`
	// AutomaticRetryExhausted is true when this round already had its one
	// automatic act (feature-bounded-automatic-recovery AR-5).
	AutomaticRetryExhausted bool `json:"automatic_retry_exhausted"`
}

type InterruptedReviewRecoveryRequest struct {
	TaskID    string
	RequestID string
	Round     int
	Refreezes map[string]*RecoveryRefreeze
	// Automatic marks the AR-5 sweep's act; its audit payload records it.
	Automatic bool
}

type InterruptedReviewRecoveryResult struct {
	RequestID       string           `json:"request_id"`
	TaskID          string           `json:"task_id"`
	ReviewRound     int              `json:"review_round"`
	RecoveredOrders []core.WorkOrder `json:"recovered_orders"`
	RetainedOrders  []core.WorkOrder `json:"retained_orders"`
}

var ErrConflictReviewRecovery = errors.New("interrupted review recovery owns conflict dispatch")

type memoryInterruptedReviewRecovery struct {
	Workspace string
	Request   InterruptedReviewRecoveryRequest
	Result    InterruptedReviewRecoveryResult
}

func InterruptedReviewRecoveryNeeded(task core.Task, orders []core.WorkOrder, events []core.Event) *InterruptedReviewRecoveryState {
	// Recovery is an operator action for live work only. Historical review
	// evidence remains visible after terminal delivery, but cannot mint more
	// agent work (REQ-1/AC-1.3, REQ-6/AC-6.2; component-persistence).
	if core.TaskTerminal(task.State) {
		return nil
	}
	latest := 0
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewRound > latest {
			latest = order.ReviewRound
		}
	}
	if latest == 0 {
		return nil
	}
	state := &InterruptedReviewRecoveryState{
		Needed:         true,
		ReviewRound:    latest,
		Reason:         "latest review round has interrupted seats whose claims are no longer authorized",
		EligibleOrders: make([]core.WorkOrder, 0),
		RetainedOrders: make([]core.WorkOrder, 0),
		// One automatic act per round (AR-5); later acts are operator-only.
		AutomaticRetryExhausted: AutomaticReviewAct(events, latest),
	}
	verdicts := completedReviewWorkOrderIDs(events, latest)
	for _, order := range orders {
		if order.Stage != core.StageReview || order.ReviewRound != latest {
			continue
		}
		// The append-only verdict is authoritative even if an older projection
		// still says the seat is queued or claimed. Never recreate that seat.
		if verdicts[order.ID] {
			state.RetainedOrders = append(state.RetainedOrders, order)
			continue
		}
		if order.State == core.WorkOrderClaimed || order.State == core.WorkOrderSubmitted {
			return nil
		}
		if order.State == core.WorkOrderTimedOut || order.State == core.WorkOrderStale {
			return nil
		}
		if order.State == core.WorkOrderQueued && order.RetrySuppressed && order.SessionID == "" && order.WorkerID == "" {
			state.EligibleOrders = append(state.EligibleOrders, order)
		}
		if order.State == core.WorkOrderCompleted {
			state.RetainedOrders = append(state.RetainedOrders, order)
		}
	}
	if len(state.EligibleOrders) == 0 {
		return nil
	}
	sort.Slice(state.EligibleOrders, func(i, j int) bool { return state.EligibleOrders[i].ReviewSeat < state.EligibleOrders[j].ReviewSeat })
	sort.Slice(state.RetainedOrders, func(i, j int) bool { return state.RetainedOrders[i].ReviewSeat < state.RetainedOrders[j].ReviewSeat })
	return state
}

func completedReviewWorkOrderIDs(events []core.Event, round int) map[string]bool {
	result := map[string]bool{}
	for _, event := range events {
		if event.Kind != "review.completed" {
			continue
		}
		var payload struct {
			ReviewWorkOrderID string `json:"review_work_order_id"`
			ReviewRound       int    `json:"review_round"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && payload.ReviewWorkOrderID != "" && payload.ReviewRound == round {
			result[payload.ReviewWorkOrderID] = true
		}
	}
	return result
}

// ReviewRecoveryState is the actionable projection of a latest review round
// that cannot finish because a seat timed out or durable terminal facts
// contradict a later child outcome.
// Prior work orders remain immutable; recovery always creates a new round.
type ReviewRecoveryState struct {
	Needed             bool             `json:"needed"`
	PriorRound         int              `json:"prior_round"`
	Reason             string           `json:"reason"`
	TimedOutOrders     []core.WorkOrder `json:"timed_out_orders"`
	InconsistentOrders []core.WorkOrder `json:"inconsistent_orders"`
	// ExhaustedOrders are queued seats whose bounded automatic recovery is
	// exhausted. A retry replaces them with a new round; they stay unchanged.
	ExhaustedOrders []core.WorkOrder `json:"exhausted_orders"`
	// AutomaticRetryExhausted is true when this round already had its one
	// automatic act (feature-bounded-automatic-recovery AR-5).
	AutomaticRetryExhausted bool `json:"automatic_retry_exhausted"`
}

type ReviewRoundRetryRequest struct {
	TaskID     string
	RequestID  string
	Reason     string
	PriorRound int
	PRHead     string
	// Automatic marks the AR-5 sweep's act; its audit payload records it.
	Automatic bool
}

type ReviewRoundRetryResult struct {
	RequestID  string           `json:"request_id"`
	TaskID     string           `json:"task_id"`
	PriorRound int              `json:"prior_round"`
	NewRound   int              `json:"new_round"`
	PRHead     string           `json:"pr_head"`
	WorkOrders []core.WorkOrder `json:"work_orders"`
}

type memoryReviewRoundRetry struct {
	Workspace string
	Request   ReviewRoundRetryRequest
	Result    ReviewRoundRetryResult
}

// ReviewRecoveryNeeded derives the retry gate from the latest review round.
// A round is terminal only when no seat is queued, claimed, or submitted.
func ReviewRecoveryNeeded(orders []core.WorkOrder, eventSets ...[]core.Event) *ReviewRecoveryState {
	latest := 0
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewRound > latest {
			latest = order.ReviewRound
		}
	}
	if latest == 0 {
		return nil
	}
	for _, events := range eventSets {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Kind != "review.round_completed" {
				continue
			}
			var resolution struct {
				ReviewRound int `json:"review_round"`
			}
			if json.Unmarshal(events[i].Payload, &resolution) == nil && resolution.ReviewRound == latest {
				return nil
			}
		}
	}
	state := &ReviewRecoveryState{
		Needed: true, PriorRound: latest,
		Reason:             "latest review round is terminal after a reviewer timed out",
		TimedOutOrders:     make([]core.WorkOrder, 0),
		InconsistentOrders: make([]core.WorkOrder, 0),
		ExhaustedOrders:    make([]core.WorkOrder, 0),
	}
	for _, events := range eventSets {
		if AutomaticReviewAct(events, latest) {
			state.AutomaticRetryExhausted = true
		}
	}
	for _, order := range orders {
		if order.Stage != core.StageReview || order.ReviewRound != latest {
			continue
		}
		if ReviewSeatRecoveryExhausted(order) {
			state.ExhaustedOrders = append(state.ExhaustedOrders, order)
			continue
		}
		if order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed || order.State == core.WorkOrderSubmitted {
			return nil
		}
		switch order.State {
		case core.WorkOrderTimedOut:
			state.TimedOutOrders = append(state.TimedOutOrders, order)
		case core.WorkOrderCompleted:
			failedOutcome := core.WorkOrderOutcomeConsumesRetry(order.LastAttemptOutcome) || order.RetrySuppressed || order.LastFailureMessage != ""
			contradictsTerminalAttempt := order.AttemptID == "" || order.LastAttemptID == order.AttemptID
			if failedOutcome && contradictsTerminalAttempt {
				state.InconsistentOrders = append(state.InconsistentOrders, order)
			}
		}
	}
	if len(state.TimedOutOrders) == 0 && len(state.InconsistentOrders) == 0 && len(state.ExhaustedOrders) == 0 {
		return nil
	}
	if len(state.InconsistentOrders) > 0 {
		state.Reason = "latest review round is non-progressing because a completed seat has a contradictory failed child outcome"
	} else if len(state.TimedOutOrders) == 0 {
		state.Reason = "latest review round cannot finish because a seat's automatic recovery is exhausted"
	}
	return state
}

func (m *memory) RenewWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, lease time.Duration) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	return m.renewWorkerClaimLocked(ctx, taskLease, workOrderID, claim, lease, refuseMemoryCompanionClaim)
}

// renewWorkerClaimLocked is the memory renewal under m.mu. A lease that a
// Companion claim holds is extended only after companion admits the stored
// claim attribution again under the same hold (component-companions
// invariants 2 and 3).
func (m *memory) renewWorkerClaimLocked(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, lease time.Duration, companion memoryCompanionPolicy) (core.WorkOrder, error) {
	order, ok := m.workOrders[workOrderID]
	now := time.Now().UTC()
	if ok && !taskLease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRenew)) {
		return core.WorkOrder{}, fmt.Errorf("work-order renewal requires a valid taskops lease")
	}
	if ok {
		order = m.refreshWorkOrderLocked(ctx, order, now)
	}
	if ok && order.State == core.WorkOrderCancelled &&
		((order.LastAttemptID != "" && order.LastAttemptID == claim.SessionID) ||
			m.cancelledSessionMatchesLocked(order, claim.SessionID) ||
			(order.WorkerID == claim.WorkerID && order.ClaimantID == claim.ClaimantID && order.SessionID == claim.SessionID)) {
		return core.WorkOrder{}, OrderCancelledRefusal(OpRenew, order, ErrWorkOrderCancelled)
	}
	if ok {
		for i := len(m.events[order.TaskID]) - 1; i >= 0; i-- {
			if WorkOrderPreemptEventMatches(m.events[order.TaskID][i], workOrderID, claim.WorkerID, claim.SessionID) {
				return core.WorkOrder{}, ClaimPreemptedRefusal(OpRenew, order, ErrWorkOrderPreempted)
			}
		}
	}
	if ok && deliberateCheckpointRelease(order) {
		for i := len(m.events[order.TaskID]) - 1; i >= 0; i-- {
			if ReleasedCheckpointClaimEventMatches(m.events[order.TaskID][i], order, claim) {
				return core.WorkOrder{}, ReleasedAtCheckpointRefusal(OpRenew, order, ErrWorkOrderReleasedAtCheckpoint)
			}
		}
	}
	loss := ClaimLoss{Op: OpRenew, OrderID: workOrderID, SessionID: claim.SessionID, ClaimantID: claim.ClaimantID, WorkerID: claim.WorkerID, Now: now}
	if ok {
		loss.Order = &order
	}
	if !ok || order.WorkerID != claim.WorkerID || order.ClaimantID != claim.ClaimantID || order.SessionID == "" || order.SessionID != claim.SessionID {
		return core.WorkOrder{}, RenewalClaimRefusal(loss, func() (bool, error) {
			return m.otherWorkOrderHoldsSessionLocked(ctx, workOrderID, claim.SessionID, now), nil
		})
	}
	// The caller is judged against the order read under m.mu, so a claim
	// that another caller holds with the same session is never renewed
	// (component-mcp-protocol v48 invariant 8).
	if err := ClaimCommandRefusal(ctx, order); err != nil {
		return core.WorkOrder{}, err
	}
	if order.State == core.WorkOrderSubmitted || order.State == core.WorkOrderCompleted {
		// The acknowledgement keeps the digest that names the pin and leaves
		// the pin's text in the store.
		digest := order.GovernanceSnapshotDigest
		order = withoutAuthoritySnapshots(order)
		order.GovernanceSnapshotDigest = digest
		return order, nil
	}
	if order.State != core.WorkOrderClaimed {
		return core.WorkOrder{}, loss.Refusal()
	}
	if _, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRenew); err != nil {
		return core.WorkOrder{}, err
	}
	if order.CompanionID != "" {
		task := m.tasks[order.TaskID]
		if err := companion(CompanionRenewalSubject(task.Workspace, order, m.taskAssigneeLocked(order.TaskID))); err != nil {
			return core.WorkOrder{}, CompanionRefusal(OpRenew, order, err)
		}
	}
	expires := now.Add(lease)
	if !order.ExecutionDeadline.IsZero() && expires.After(order.ExecutionDeadline) {
		expires = order.ExecutionDeadline
	}
	order.LeaseExpiresAt = expires
	order.UpdatedAt = now
	m.workOrders[workOrderID] = order
	m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.lease_renewed", Payload: core.JSONPayload(map[string]any{"attempt_id": order.AttemptID, "lease_expires_at": expires})})
	// The renewal answers with the order the durable backends' snapshot-free
	// renewal read returns; the stored order keeps both snapshots
	// (component-work-orders invariant 23).
	return withoutAuthoritySnapshots(order), nil
}

func (m *memory) ReleaseWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, release core.WorkOrderRelease) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	order, ok := m.workOrders[workOrderID]
	now := time.Now().UTC()
	if ok && !taskLease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRelease)) {
		return core.WorkOrder{}, fmt.Errorf("work-order release requires a valid taskops lease")
	}
	if ok {
		order = m.refreshWorkOrderLocked(ctx, order, now)
	}
	if ok && order.Stage == core.StageReview && m.reviewSeatAcceptedLocked(order) {
		return core.WorkOrder{}, ReviewVerdictRecordedRefusal(OpRelease, order, fmt.Errorf("accepted review seat %s is terminal", workOrderID))
	}
	if ok && order.State == core.WorkOrderCancelled &&
		((order.LastAttemptID != "" && order.LastAttemptID == release.SessionID) ||
			m.cancelledSessionMatchesLocked(order, release.SessionID) ||
			(order.WorkerID == claim.WorkerID && order.SessionID == release.SessionID)) {
		return core.WorkOrder{}, OrderCancelledRefusal(OpRelease, order, ErrWorkOrderCancelled)
	}
	if !ok || order.SessionID == "" || order.SessionID != release.SessionID || order.State != core.WorkOrderClaimed ||
		!order.LeaseExpiresAt.After(now) || (!order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now)) {
		loss := ClaimLoss{Op: OpRelease, OrderID: workOrderID, SessionID: release.SessionID, ClaimantID: claim.ClaimantID, WorkerID: claim.WorkerID, Now: now}
		if ok {
			loss.Order = &order
		}
		return core.WorkOrder{}, loss.Refusal()
	}
	if order.WorkerID != claim.WorkerID || order.ClaimantID != claim.ClaimantID {
		return core.WorkOrder{}, ErrWorkOrderClaimUnauthorized
	}
	// The caller is judged against the order read under m.mu
	// (component-mcp-protocol v48 invariant 8).
	if err := ClaimCommandRefusal(ctx, order); err != nil {
		return core.WorkOrder{}, err
	}
	queueTimeout := order.QueueDeadline.Sub(order.QueueEnteredAt)
	if queueTimeout <= 0 {
		queueTimeout = config.DefaultWorkOrderQueueTimeout
	}
	next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRelease)
	if err != nil {
		return core.WorkOrder{}, err
	}
	attemptID := order.AttemptID
	order.LastAttemptID = attemptID
	clearActiveAttempt(&order)
	order.OperatorDirection = ""
	release.Checkpoint = ReleasedCheckpoint(release.Checkpoint)
	order.Checkpoint = release.Checkpoint
	order.State = next
	previousOutcome := order.LastAttemptOutcome
	progressed := m.attemptReportedProgressLocked(order)
	previousTransientFailures := m.previousTransientFailuresLocked(order)
	order.LastAttemptOutcome = release.Outcome
	order.NextRetryAt = time.Time{}
	order.RetrySuppressionReason = ""
	if core.WorkOrderOutcomeConsumesRetry(release.Outcome) {
		previousDetail := order.LastFailureDetail
		detail := strings.TrimSpace(release.FailureDetail)
		order.LastFailureMessage = strings.TrimSpace(release.Reason)
		order.LastFailureCategory = strings.TrimSpace(release.FailureCategory)
		order.LastFailureDetail = detail
		order.LastFailureExitStatus = release.ExitStatus
		order.LastFailureAt = now
		limit := release.AutomaticRetryLimit
		if limit <= 0 {
			limit = 3
		}
		transientConnectivity := order.LastFailureCategory == core.WorkOrderFailureTransientConnectivity
		consecutiveTransientFailures := 0
		if transientConnectivity {
			consecutiveTransientFailures = 1
			if !progressed && previousOutcome == release.Outcome {
				consecutiveTransientFailures += previousTransientFailures
			}
		}
		identical := detail != "" && previousOutcome == release.Outcome && detail == previousDetail && !transientConnectivity
		if order.AutomaticRetryCount < limit {
			order.AutomaticRetryCount++
			if identical {
				order.RetrySuppressed = true
				order.RetrySuppressionReason = core.IdenticalFailureSuppressionReason
			} else {
				delay := workOrderRetryDelay(release, order.AutomaticRetryCount)
				if transientConnectivity {
					delay = core.TransientConnectivityRetryDelay(consecutiveTransientFailures)
				}
				order.NextRetryAt = now.Add(delay)
				order.RetrySuppressed = false
			}
		} else {
			order.RetrySuppressed = true
			order.RetrySuppressionReason = core.AttemptRetriesExhaustedReason
		}
		if transientConnectivity {
			order.LastFailureDetail = core.TransientConnectivityFailureDetail(detail, consecutiveTransientFailures, order.NextRetryAt)
		}
	} else {
		order.LastFailureCategory = ""
		order.LastFailureMessage = strings.TrimSpace(release.Reason)
		order.LastFailureDetail = strings.TrimSpace(release.FailureDetail)
		order.LastFailureExitStatus = nil
		order.LastFailureAt = now
		order.RetrySuppressed = true
	}
	order.ClearExecutionPins()
	order.UpdatedAt = now
	order.QueueEnteredAt, order.QueueDeadline = now, now.Add(queueTimeout)
	order.Claimable = order.ClaimableAt(now)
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
	kind := "work_order.released"
	if core.WorkOrderOutcomeConsumesRetry(release.Outcome) {
		kind = "work_order.child_failed"
		if release.Outcome == core.WorkOrderOutcomeStalled {
			kind = "work_order.stalled"
		}
	}
	payload := map[string]any{"attempt_id": attemptID, "session_id": release.SessionID, "reason": release.Reason, "release_cause": release.Cause, "detail": order.LastFailureDetail, "outcome": release.Outcome, "failure_category": order.LastFailureCategory, "consecutive_transient_failures": core.ConsecutiveTransientFailureCount(order.LastFailureCategory, previousTransientFailures, progressed, previousOutcome == release.Outcome), "exit_status": release.ExitStatus, "automatic_retry_count": order.AutomaticRetryCount, "next_retry_at": order.NextRetryAt, "retry_suppressed": order.RetrySuppressed, "suppression_reason": order.RetrySuppressionReason}
	if release.Checkpoint != nil {
		payload["checkpoint"] = release.Checkpoint
	}
	m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: kind, Payload: core.JSONPayload(payload), At: now})
	return order, nil
}

func (m *memory) attemptReportedProgressLocked(order core.WorkOrder) bool {
	events := ChronologicalTaskEvents(m.events[order.TaskID])
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.JobID != order.JobID {
			continue
		}
		if event.Kind == "work_order.progress_reported" {
			return true
		}
		if event.Kind == "work_order.claimed" {
			return false
		}
	}
	return false
}

func (m *memory) previousTransientFailuresLocked(order core.WorkOrder) int {
	if order.LastFailureCategory != core.WorkOrderFailureTransientConnectivity {
		return 0
	}
	events := ChronologicalTaskEvents(m.events[order.TaskID])
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.JobID != order.JobID || (event.Kind != "work_order.child_failed" && event.Kind != "work_order.stalled") {
			continue
		}
		var payload struct {
			Consecutive int `json:"consecutive_transient_failures"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil {
			return payload.Consecutive
		}
		return 0
	}
	return 0
}

// ReleasedCheckpointClaimEventMatches binds a post-release renewal outcome to
// the immutable claim event for the retained last attempt. This prevents a
// later or differently authenticated session from inheriting graceful exit.
func ReleasedCheckpointClaimEventMatches(event core.Event, order core.WorkOrder, claim core.WorkOrderClaimIdentity) bool {
	if event.Kind != "work_order.claimed" || event.JobID != order.JobID || order.LastAttemptID == "" {
		return false
	}
	var claimed core.WorkOrder
	if json.Unmarshal(event.Payload, &claimed) != nil {
		return false
	}
	workerIdentityMatches := claimed.WorkerID != "" && claim.WorkerID != "" && claimed.WorkerID == claim.WorkerID
	runIdentityMatches := claimed.WorkerID == "" && claim.WorkerID == "" &&
		core.IsTaskRunClaimantID(claimed.ClaimantID) && core.IsTaskRunClaimantID(claim.ClaimantID)
	return claimed.ID == order.ID && claimed.AttemptID == order.LastAttemptID &&
		(workerIdentityMatches || runIdentityMatches) && claimed.ClaimantID == claim.ClaimantID &&
		claimed.SessionID == claim.SessionID
}

// ReleasedCheckpointClaimMatches verifies a deliberate queued release against
// the immutable claim event for the exact retained attempt. It is read-only so
// reconciliation can distinguish a child's own checkpoint handoff from real
// authority loss without renewing or restoring the claim.
func ReleasedCheckpointClaimMatches(ctx context.Context, st Store, order core.WorkOrder, claim core.WorkOrderClaimIdentity) (bool, error) {
	if !deliberateCheckpointRelease(order) {
		return false, nil
	}
	events, err := st.ListCompactEvents(ctx, order.TaskID)
	if err != nil {
		return false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if ReleasedCheckpointClaimEventMatches(events[i], order, claim) {
			return true, nil
		}
	}
	return false, nil
}

func deliberateCheckpointRelease(order core.WorkOrder) bool {
	return order.State == core.WorkOrderQueued && order.WorkerID == "" && order.ClaimantID == "" && order.SessionID == "" &&
		(order.LastFailureMessage == core.WorkOrderReleaseReasonOperatorCheckpointReached ||
			order.LastFailureMessage == core.WorkOrderReleaseReasonPlanRevisionRequested)
}

func clearActiveAttempt(order *core.WorkOrder) {
	clearClaimOwnership(order)
	order.ExecutionStartedAt, order.ExecutionDeadline = time.Time{}, time.Time{}
}

func (m *memory) cancelledSessionMatchesLocked(order core.WorkOrder, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	for i := len(m.events[order.TaskID]) - 1; i >= 0; i-- {
		event := m.events[order.TaskID][i]
		if event.Kind != "work_order.cancelled" || event.JobID != order.JobID {
			continue
		}
		var payload struct {
			SessionID string `json:"session_id"`
		}
		return json.Unmarshal(event.Payload, &payload) == nil && payload.SessionID == sessionID
	}
	return false
}

func clearClaimOwnership(order *core.WorkOrder) {
	order.ClaimantID, order.SessionID, order.AttemptID, order.ClientTokenHash = "", "", "", ""
	order.Agent, order.Model, order.WorkerID, order.ModelEnforcement = "", "", "", ""
	order.LeaseExpiresAt = time.Time{}
}

func workOrderRetryDelay(release core.WorkOrderRelease, retry int) time.Duration {
	initial := release.InitialRetryDelay
	if initial <= 0 {
		initial = time.Second
	}
	maximum := release.MaximumRetryDelay
	if maximum < initial {
		maximum = initial
	}
	delay := initial
	for attempt := 1; attempt < retry && delay < maximum; attempt++ {
		delay *= 2
		if delay > maximum {
			delay = maximum
		}
	}
	return delay
}

// ValidateReviewDecisionSeat refuses a decision that names another round or
// seat than the review order it answers. Such a decision would count toward
// the wrong round and could settle it before every seat has judged the change.
// Each store calls it after its repeat check, so that a replay of an accepted
// verdict stays a repeat.
func ValidateReviewDecisionSeat(order core.WorkOrder, decision core.ReviewDecision) error {
	if decision.ReviewRound == order.ReviewRound && decision.ReviewSeat == order.ReviewSeat {
		return nil
	}
	return fmt.Errorf("review decision names round %d seat %d, but review work order %s is round %d seat %d",
		decision.ReviewRound, decision.ReviewSeat, order.ID, order.ReviewRound, order.ReviewSeat)
}

func (m *memory) AcceptReviewDecisionCommand(ctx context.Context, lease taskops.TaskLease, decision core.ReviewDecision) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if !lease.ValidFor(decision.TaskID) {
		return fmt.Errorf("review lifecycle mutation requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return err
	}
	task, ok := m.tasks[decision.TaskID]
	if !ok {
		return fmt.Errorf("task %s: %w", decision.TaskID, ErrNotFound)
	}
	repeats := m.polishFailureLocked(task) == core.NoPolishFailure && FailedPolishSeatAnswered(m.workOrders[decision.ReviewWorkOrderID])
	if !repeats && !core.ReviewRoundReady(task, m.taskOrdersLocked(task.ID)) {
		return fmt.Errorf("review requires completed verification for the submitted head")
	}
	lookup := ExecutionDocumentLookup(func(ctx context.Context, id string, version int) (core.SpecVersion, bool, error) {
		if selected, scoped := WorkspaceFromContext(ctx); scoped && m.tasks[id].Workspace != selected {
			return core.SpecVersion{}, false, nil
		}
		versions := m.specs[id]
		for i := len(versions) - 1; i >= 0; i-- {
			spec := versions[i]
			if (version == 0 && spec.Approved) || (version > 0 && spec.Version == version) {
				return spec, true, nil
			}
		}
		return core.SpecVersion{}, false, nil
	})
	if err := ValidateReviewAcceptance(ctx, lookup, task, &decision, m.verificationReviewStateLocked(task, decision.ReviewWorkOrderID)); err != nil {
		return err
	}
	job, _, ok := m.findJobLocked(decision.JobID)
	if !ok || job.TaskID != decision.TaskID {
		return fmt.Errorf("job %s does not belong to task %s", decision.JobID, decision.TaskID)
	}
	completed := false
	accepted := false
	for _, event := range m.events[decision.TaskID] {
		var prior struct {
			ReviewWorkOrderID string `json:"review_work_order_id"`
		}
		if json.Unmarshal(event.Payload, &prior) != nil || prior.ReviewWorkOrderID != decision.ReviewWorkOrderID {
			continue
		}
		if event.Kind == "review.accepted" {
			accepted = true
		}
		completed = completed || event.Kind == "review.completed"
	}
	// A verdict not yet accepted for a fail-fast round that already settled
	// is late; it changes no round, bounce, or order (component-work-orders).
	if !accepted {
		if err := ValidateFailFastReviewDecision(task, decision, reviewRoundSettled(m.events[decision.TaskID], decision.ReviewRound)); err != nil {
			return err
		}
	}
	order := m.workOrders[decision.ReviewWorkOrderID]
	if decision.ClaimSession != "" {
		if order.ID == "" || order.TaskID != decision.TaskID || order.JobID != decision.JobID || order.Stage != core.StageReview {
			return fmt.Errorf("review work order %s does not belong to task %s", decision.ReviewWorkOrderID, decision.TaskID)
		}
		// The verdict, and its replay, are judged against the review order
		// read under the mutex: a session and a live lease do not establish
		// claim attribution (component-mcp-protocol v48 invariant 8).
		if err := ClaimCommandRefusal(ctx, order); err != nil {
			return err
		}
		if order.State != core.WorkOrderCompleted {
			if _, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdSubmitReviewVerdict); err != nil {
				return err
			}
		}
		if job.State != core.JobDone {
			if err := ValidateJobTransition(job.State, core.JobDone); err != nil {
				return err
			}
		}
	}
	if accepted {
		if decision.ClaimSession != "" {
			return m.settleAcceptedReviewLocked(ctx, decision, order, job, time.Now().UTC())
		}
		return nil
	}
	if order.ID != "" {
		if err := ValidateReviewDecisionSeat(order, decision); err != nil {
			return err
		}
	}
	rows := m.decisionRowsLocked(ctx)
	pendingDecisions, err := rows.TaskPending(task.ID)
	if err != nil {
		return err
	}
	if err := ValidateDecisionCoverage(decision.DecisionCoverage, decision.Verdict, pendingDecisions); err != nil {
		return err
	}
	// An enforcing task's ratings, authors, and live trust state decide the
	// merge hold when the round settles. The memory store cannot roll back, so
	// it reads them before its first write and a read error changes nothing
	// (req-risk-based-review AC-8.2, AC-9.2; component-risk-review invariants
	// 16 and 19).
	_, riskHold, err := RiskAcceptanceHold(task, m.riskRatingsLocked(ctx, task), m.riskAcceptanceReadsLocked(task))
	if err != nil {
		return err
	}
	if len(decision.Findings) > 0 {
		AssignFindingIDs(&decision, m.taskFindings[decision.TaskID])
		if err := ValidateFindingReopens(decision.Findings, m.taskFindings[decision.TaskID]); err != nil {
			return err
		}
	}
	// A verdict records no rating and adds no seat: only a completed risk
	// order gives an agent's rating, and a person's raise adds seats in its
	// own act (req-risk-based-review AC-5.7, AC-7.2; component-review
	// invariant 13).
	if !completed {
		if decision.ClaimSession != "" {
			if order.State != core.WorkOrderClaimed || order.SessionID != decision.ClaimSession || !order.LeaseExpiresAt.After(time.Now()) {
				return ErrWorkOrderClaimLost
			}
			if task.State == core.TaskQueued {
				from := task.State
				task.State = core.TaskRunning
				task.GateKind = core.GateKindFor(core.TaskRunning, core.TaskOrderClaim)
				m.tasks[task.ID] = task
				m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: decision.JobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{
					"from": from, "to": task.State, "command": core.TaskOrderClaim, "claim_authority_work_order_id": order.ID,
				})})
			}
		}
		payload := reviewDecisionPayload(decision)
		m.appendEventLocked(ctx, core.Event{TaskID: decision.TaskID, JobID: decision.JobID, Kind: "review.completed", Payload: payload})
	}
	if decision.PublicationEligible {
		if _, exists := m.publications[decision.ReviewWorkOrderID]; !exists {
			now := time.Now().UTC()
			publication := reviewPublicationFromDecision(decision)
			publication.State, publication.CreatedAt, publication.UpdatedAt = core.ReviewPublicationQueued, now, now
			m.publications[publication.ReviewWorkOrderID] = publication
			m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: decision.JobID, Kind: "review.publication_queued", Payload: core.JSONPayload(publication)})
		}
	}
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: decision.JobID, Kind: "review.accepted", Payload: core.JSONPayload(map[string]any{"review_work_order_id": decision.ReviewWorkOrderID, "review_round": decision.ReviewRound, "review_seat": decision.ReviewSeat})})
	if len(decision.Findings) > 0 {
		m.recordTaskFindingsLocked(decision, time.Now().UTC())
	}
	failedPolish, judgesFailure := FailedPolishRound(m.taskOrdersLocked(task.ID), task.ID, decision.ReviewRound, decision.ReviewWorkOrderID)
	if decision.ReviewRound > 0 && decision.ReviewSeat > 0 {
		covering := decision.Verdict
		if judgesFailure {
			// An approval of a commit that failed verification covers no later
			// round, and it ends what the seat covered before.
			covering = "changes_requested"
		}
		if err := RecordVerdictDecisions(rows, decision, covering); err != nil {
			return err
		}
		switch covering {
		case "approve":
			approvedHead := decision.ReviewedCommitSHA
			if approvedHead == "" {
				approvedHead = decision.HeadSHA
			}
			if approvedHead != "" {
				m.upsertSeatApprovalCoverageLocked(task.Workspace, core.SeatApprovalCoverage{
					TaskID:            task.ID,
					SeatIndex:         decision.ReviewSeat,
					ReviewRound:       decision.ReviewRound,
					ApprovedHeadSHA:   approvedHead,
					CoveredPaths:      decision.CoveredPaths,
					ReviewWorkOrderID: decision.ReviewWorkOrderID,
					UpdatedAt:         time.Now().UTC(),
				}, decision.ReviewScope == ReviewScopeDelta)
			}
		case "changes_requested":
			m.deleteSeatApprovalCoverageLocked(task.Workspace, task.ID, decision.ReviewSeat)
		}
	}
	if decision.ClaimSession != "" {
		if err := m.settleAcceptedReviewLocked(ctx, decision, order, job, time.Now().UTC()); err != nil {
			return err
		}
	}
	reviews, required := m.completedReviewRoundLocked(decision.TaskID, decision.ReviewRound, decision.ReviewWorkOrderID)
	failFast := FailFastSettles(task, decision)
	if len(reviews) < required && !failFast {
		m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "review.round_pending", Payload: core.JSONPayload(map[string]any{"review_round": decision.ReviewRound, "completed": len(reviews), "required": required})})
		return nil
	}
	for _, event := range m.events[decision.TaskID] {
		var payload struct {
			ReviewRound int `json:"review_round"`
		}
		if event.Kind == "review.round_completed" && json.Unmarshal(event.Payload, &payload) == nil && payload.ReviewRound == decision.ReviewRound {
			return nil
		}
	}
	var carriedSeats []core.CarriedSeatApproval
	for _, rec := range m.reviewRoundSeatsLocked(task.Workspace, task.ID) {
		if rec.ReviewRound == decision.ReviewRound {
			carriedSeats = rec.CarriedSeats
			break
		}
	}
	if !failFast && len(carriedSeats) > 0 {
		if err := ValidateCarriedSeatsForCompletion(carriedSeats, m.listSeatApprovalCoverageLocked(task.Workspace, task.ID)); err != nil {
			return err
		}
	}
	aggregate := aggregateReviewRound(decision.ReviewRound, reviews, carriedSeats...)
	if failFast {
		// Fail-fast settlement retires every unfinished sibling seat in the
		// same critical section that settles the round (component-work-orders).
		round, settledBy := decision.ReviewRound, decision.ReviewWorkOrderID
		cancelled := m.cancelWorkOrdersLocked(ctx, task.ID, func(order core.WorkOrder) bool {
			return order.Stage == core.StageReview && order.ReviewRound == round && order.ID != settledBy
		}, core.ReviewRoundSettledSuppressionReason, func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage {
			return SettledReviewSeatPayload(id, attemptID, sessionID, from, round, settledBy)
		}, ReviewRoundActorID(round), core.ActorAgent, time.Now().UTC())
		aggregate.Settlement = ReviewFailFastSettlement
		for _, id := range cancelled {
			aggregate.CancelledSeats = append(aggregate.CancelledSeats, m.workOrders[id].ReviewSeat)
		}
		sort.Ints(aggregate.CancelledSeats)
	}
	if judgesFailure {
		resolved := FailedPolishResolution(failedPolish.FailedPolishFeedback, RoundVerdict{aggregate.Verdict, aggregate.ReasonCode, aggregate.Summary, aggregate.Feedback, aggregate.ApprovedHeadSHA})
		aggregate.Verdict, aggregate.ReasonCode, aggregate.Summary, aggregate.Feedback, aggregate.ApprovedHeadSHA = resolved.Verdict, resolved.ReasonCode, resolved.Summary, resolved.Feedback, resolved.ApprovedHeadSHA
	}
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: decision.JobID, Kind: "review.round_completed", Payload: core.JSONPayload(aggregate)})

	command, next, recovery := core.TaskGateMerge, core.Stage(""), core.StageImplement
	if aggregate.Verdict == "changes_requested" {
		count := 0
		for _, event := range m.events[decision.TaskID] {
			if event.Kind == "pipeline.bounced" {
				count++
			}
		}
		// The check-in comparison uses bounces since the last human
		// intervention, not the lifetime count; the recorded
		// count in the event payload stays lifetime for the timeline.
		window := m.countEventsSinceHumanInterventionLocked(decision.TaskID, "pipeline.bounced")
		actorID := fmt.Sprintf("review:round:%d", decision.ReviewRound)
		count++
		window++
		plan := PlanChangesRequested(ChangesRequestedInput{
			TaskID: decision.TaskID, JobID: decision.JobID, ActorID: actorID, ActorRole: core.ActorAgent,
			ReasonCode: aggregate.ReasonCode, Feedback: aggregate.Feedback, Source: "mcp-review-panel",
			Count: count, Window: window, MaxBounces: decision.MaxBounces, ReviewRound: decision.ReviewRound,
			Reviews: aggregate.Reviews, ReviewPolicy: FrozenReviewPolicySummaryFor(task.SetupContract),
			Requeue: core.TaskStageAdvance, EnforceLimit: true, VerificationFeedback: failedPolish.FailedPolishFeedback,
		})
		if task.State == core.TaskAwaiting && plan.Command == core.TaskStageBounceLimit {
			return nil
		}
		m.nextReviewID++
		plan.Intervention.ID = m.nextReviewID
		m.interventions[decision.TaskID] = append(m.interventions[decision.TaskID], plan.Intervention)
		for _, event := range plan.Events {
			m.appendEventLocked(ctx, event)
		}
		command, next, recovery = plan.Command, plan.NextStage, plan.Recovery
		task.PolishPending = false
		task.PolishFastCloseActive = false
		task.PolishFallbackDelta = false
		task.PolishBaselineSHA = ""
		task.PolishHeadSHA = ""
		task.PolishRound = 0
		task.PolishCitedPaths = nil
	} else if offerPolish, citedPaths, findingCount := ShouldOfferAdvisoryPolish(task, decision, aggregate.Verdict, aggregate.ApprovedHeadSHA, findingEntriesSlice(m.taskFindings[task.ID]), m.events[task.ID]); offerPolish {
		command, next, recovery = core.TaskStageAdvance, core.StageImplement, core.Stage("")
		task.PolishPending = true
		task.PolishFastCloseActive = false
		task.PolishFallbackDelta = false
		task.PolishBaselineSHA = aggregate.ApprovedHeadSHA
		task.PolishHeadSHA = ""
		task.PolishRound = decision.ReviewRound
		task.PolishCitedPaths = citedPaths
		m.appendEventLocked(ctx, AdvisoryPolishOfferedEvent(task, decision.JobID, decision.ReviewRound, aggregate.ApprovedHeadSHA, citedPaths, findingCount))
	} else {
		task.PolishPending = false
		task.PolishFastCloseActive = false
		task.PolishFallbackDelta = false
		task.PolishBaselineSHA = ""
		task.PolishHeadSHA = ""
		task.PolishRound = 0
		task.PolishCitedPaths = nil
		if ReviewAcceptAdmitted(decision, aggregate.Verdict, riskHold) && !GateRefreshRound(task, decision) {
			// DEC-64(8): one running -> approved edge, no intervention.
			command, recovery = core.TaskReviewAccept, ""
		}
	}
	fromState, fromStage := task.State, task.NextStage
	state, err := core.TransitionTask(fromState, command)
	if err != nil {
		return err
	}
	nonAdvancingRefresh := NonAdvancingRefreshBinding(decision, aggregate.ApprovedHeadSHA)
	if nonAdvancingRefresh {
		m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: decision.JobID, Kind: "review.refresh_binding_not_advanced", Payload: core.JSONPayload(map[string]any{
			"review_work_order_id": decision.ReviewWorkOrderID, "review_round": decision.ReviewRound,
			"baseline_sha": decision.BaselineSHA, "head_sha": decision.HeadSHA, "bound_sha": aggregate.ApprovedHeadSHA,
		})})
	}
	if aggregate.Verdict == "approve" && aggregate.ApprovedHeadSHA != "" {
		gateRefresh := GateRefreshRound(task, decision)
		task.ReviewedHeadSHA = aggregate.ApprovedHeadSHA
		if state == core.TaskApproved && !nonAdvancingRefresh {
			task.ApprovedHeadSHA, task.ApprovalStale = aggregate.ApprovedHeadSHA, false
			task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = "", "", ""
		} else if state == core.TaskAwaiting && gateRefresh && !nonAdvancingRefresh {
			// A gate refresh returns to merge_approval at the new reviewed
			// head and binds no approval (req-review-gates-evidence AC-4.7).
			task = ReturnToGateAfterRefresh(task, aggregate.ApprovedHeadSHA)
		}
	}
	task.State, task.NextStage, task.RecoveryStage = state, next, recovery
	task.GateKind = core.GateKindFor(state, command)
	m.tasks[task.ID] = task
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": command})})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": next, "recovery_stage": recovery, "state": state, "review_work_order_id": decision.ReviewWorkOrderID})})
	return nil
}

// riskAcceptanceReadsLocked supplies RiskAcceptanceHold's reads from the
// state m.mu guards, for a caller that holds m.mu: the task's claim events and
// implementation orders, the live trust list, and each author's role. A raw
// memory store without a membership boundary answers no trust list and no
// operate_gates holder, so every named author is untrusted.
func (m *memory) riskAcceptanceReadsLocked(task core.Task) RiskAcceptanceReads {
	return RiskAcceptanceReads{
		Claims: func() ([]core.Event, []core.WorkOrder, error) {
			var orders []core.WorkOrder
			for _, order := range m.workOrders {
				if order.TaskID == task.ID && order.Stage == core.StageImplement {
					orders = append(orders, order)
				}
			}
			return m.events[task.ID], orders, nil
		},
		TrustedAuthors: func() ([]string, error) {
			if m.readTrustedAuthors == nil {
				return nil, nil
			}
			return m.readTrustedAuthors(task.Workspace, task.Repo)
		},
		OperateGates: func(userID string) (bool, error) {
			return m.operateGatesLocked != nil && m.operateGatesLocked(task.Workspace, userID), nil
		},
	}
}

func (m *memory) settleAcceptedReviewLocked(ctx context.Context, decision core.ReviewDecision, order core.WorkOrder, job core.Job, now time.Time) error {
	if order.State != core.WorkOrderCompleted {
		next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdSubmitReviewVerdict)
		if err != nil {
			return err
		}
		order.State, order.Claimable, order.OperatorDirection, order.UpdatedAt = next, false, "", now
		m.workOrders[order.ID] = order
		m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", Payload: WorkOrderEventPayload(order), At: now})
	}
	if job.State != core.JobDone {
		if err := ValidateJobTransition(job.State, core.JobDone); err != nil {
			return err
		}
		job.State, job.EndedAt = core.JobDone, now
		job.TokensIn, job.TokensOut = order.TokensIn, order.TokensOut
		job.CacheReadTokens, job.CacheWriteTokens = order.CacheReadTokens, order.CacheWriteTokens
		if cost := order.KnownCostUSD(); cost != nil {
			job.CostUSD = cost
		}
		_, index, _ := m.findJobLocked(job.ID)
		m.jobs[job.TaskID][index] = job
		m.appendEventLocked(ctx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job), At: now})
	}
	return nil
}

type completedReview struct {
	DocumentationAssessment *core.DocumentationAssessment `json:"documentation_assessment,omitempty"`
	ReviewWorkOrderID       string                        `json:"review_work_order_id"`
	Verdict                 string                        `json:"verdict"`
	ReasonCode              string                        `json:"reason_code"`
	Summary                 string                        `json:"summary"`
	Feedback                string                        `json:"feedback"`
	ReviewerModel           string                        `json:"reviewer_model"`
	ReviewRound             int                           `json:"review_round"`
	ReviewSeat              int                           `json:"review_seat"`
	RequiredModel           string                        `json:"required_model"`
	RequiredHarness         string                        `json:"required_harness"`
	RequiredEffort          string                        `json:"required_effort"`
	ModelEnforcement        string                        `json:"model_enforcement"`
	ReviewedCommitSHA       string                        `json:"reviewed_commit_sha"`
	AuthorityDrift          bool                          `json:"authority_drift,omitempty"`
}

type reviewRoundResult struct {
	ReviewRound     int               `json:"review_round"`
	Verdict         string            `json:"verdict"`
	ReasonCode      string            `json:"reason_code"`
	Summary         string            `json:"summary"`
	Feedback        string            `json:"feedback,omitempty"`
	Reviews         []completedReview `json:"reviews"`
	ApprovedHeadSHA string            `json:"approved_head_sha,omitempty"`
	AuthorityDrift  bool              `json:"authority_drift,omitempty"`
	// Settlement is "fail_fast" when a changes-requested verdict settled the
	// round before every seat answered; CancelledSeats lists the seats retired.
	Settlement     string                     `json:"settlement,omitempty"`
	CancelledSeats []int                      `json:"cancelled_seats,omitempty"`
	CarriedSeats   []core.CarriedSeatApproval `json:"carried_seats,omitempty"`
}

func (m *memory) completedReviewRoundLocked(taskID string, round int, workOrderID string) ([]completedReview, int) {
	superseded := SupersededReviewWorkOrders(m.events[taskID])
	required := 0
	for _, order := range m.workOrders {
		if order.TaskID == taskID && order.Stage == core.StageReview && order.ReviewRound == round && !superseded[order.ID] && (round > 0 || order.ID == workOrderID) {
			required++
		}
	}
	var reviews []completedReview
	for _, event := range m.events[taskID] {
		if event.Kind != "review.completed" {
			continue
		}
		var review completedReview
		if json.Unmarshal(event.Payload, &review) == nil && review.ReviewRound == round && !superseded[review.ReviewWorkOrderID] && (round > 0 || review.ReviewWorkOrderID == workOrderID) {
			reviews = append(reviews, review)
		}
	}
	if required == 0 {
		required = 1
	}
	sort.Slice(reviews, func(i, j int) bool { return reviews[i].ReviewSeat < reviews[j].ReviewSeat })
	return reviews, required
}

func aggregateReviewRound(round int, reviews []completedReview, carried ...core.CarriedSeatApproval) reviewRoundResult {
	if round == 0 && len(reviews) == 1 {
		review := reviews[0]
		result := reviewRoundResult{ReviewRound: round, Verdict: review.Verdict, ReasonCode: review.ReasonCode, Summary: review.Summary, Feedback: review.Feedback, Reviews: reviews, AuthorityDrift: review.AuthorityDrift}
		if review.Verdict == "approve" {
			result.ApprovedHeadSHA = review.ReviewedCommitSHA
		}
		return result
	}
	result := reviewRoundResult{ReviewRound: round, Verdict: "approve", ReasonCode: "approved", Summary: "All review panel seats approved.", Reviews: reviews, CarriedSeats: append([]core.CarriedSeatApproval(nil), carried...)}
	var feedback []string
	for _, review := range reviews {
		if review.Verdict == "changes_requested" {
			result.Verdict, result.ReasonCode, result.Summary = "changes_requested", "panel_changes_requested", "The review panel requested changes."
			if review.AuthorityDrift {
				result.AuthorityDrift = true
			}
		}
		if strings.TrimSpace(review.Feedback) != "" {
			feedback = append(feedback, fmt.Sprintf("Seat %d (%s, %s): %s", review.ReviewSeat, review.RequiredModel, review.ModelEnforcement, strings.TrimSpace(review.Feedback)))
		}
	}
	if result.Verdict == "approve" && len(reviews) > 0 {
		result.ApprovedHeadSHA = reviews[0].ReviewedCommitSHA
		for _, review := range reviews[1:] {
			if review.ReviewedCommitSHA != result.ApprovedHeadSHA {
				result.Verdict, result.ReasonCode, result.Summary, result.ApprovedHeadSHA = "changes_requested", "review_head_mismatch", "Review seats evaluated different pull-request heads.", ""
				break
			}
		}
	}
	result.Feedback = strings.Join(feedback, "\n")
	return result
}

func reviewDecisionPayload(decision core.ReviewDecision) []byte {
	payload := map[string]any{
		"review_work_order_id": decision.ReviewWorkOrderID, "verdict": decision.Verdict,
		"reason_code": decision.ReasonCode, "summary": decision.Summary, "feedback": decision.Feedback,
		"reviewed_commit_sha": decision.ReviewedCommitSHA, "reviewer": decision.Reviewer,
		"evidence_ids":            decision.EvidenceIDs,
		"requirement_citations":   decision.RequirementCitations,
		"done_criteria_coverage":  decision.DoneCriteriaAssessment,
		"governance_assessment":   decision.GovernanceAssessment,
		"verification_assessment": decision.VerificationAssessment,
		"reviewer_model":          decision.ReviewerModel, "reviewer_session": decision.ReviewerSession,
		"same_model_as_implementer": decision.SameModelAsImplementer,
		"review_round":              decision.ReviewRound, "review_seat": decision.ReviewSeat,
		"review_kind": decision.ReviewKind, "review_scope": decision.ReviewScope,
		"baseline_sha": decision.BaselineSHA, "head_sha": decision.HeadSHA,
		"required_model": decision.RequiredModel, "required_harness": decision.RequiredHarness,
		"required_effort":      decision.RequiredEffort,
		"model_enforcement":    decision.ModelEnforcement,
		"publication_eligible": decision.PublicationEligible,
	}
	if decision.AuthorityDrift {
		payload["authority_drift"] = true
	}
	if decision.DocumentationAssessment != nil {
		payload["documentation_assessment"] = decision.DocumentationAssessment
	}
	if len(decision.Findings) > 0 {
		payload["findings"] = decision.Findings
	}
	if len(decision.DecisionCoverage) > 0 {
		payload["decision_coverage"] = decision.DecisionCoverage
	}
	return core.JSONPayload(payload)
}

func (m *memory) CreateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdCreate)) {
		return fmt.Errorf("work-order create requires a valid taskops lease")
	}
	if !core.ValidWorkOrderStage(order.Stage) {
		return fmt.Errorf("invalid work-order stage %s", order.Stage)
	}
	// Creation never writes a declared review seat count (RS-2; RS-4 owns it).
	order.DeclaredReviewSeats = nil
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[order.TaskID]
	if !ok {
		return fmt.Errorf("task %s: %w", order.TaskID, ErrNotFound)
	}
	if selected, present := WorkspaceFromContext(ctx); present && task.Workspace != selected {
		return fmt.Errorf("task %s belongs to workspace %s, not %s", order.TaskID, task.Workspace, selected)
	}
	job, _, ok := m.findJobLocked(order.JobID)
	if !ok {
		return fmt.Errorf("job %s not found", order.JobID)
	}
	if job.TaskID != order.TaskID || job.Stage != order.Stage {
		return fmt.Errorf("work order job %s is not linked to task %s at stage %s", order.JobID, order.TaskID, order.Stage)
	}
	if _, exists := m.workOrders[order.ID]; exists {
		return fmt.Errorf("work order %s already exists", order.ID)
	}
	now := memoryAuditTime(ctx)
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	}
	if order.QueueEnteredAt.IsZero() {
		order.QueueEnteredAt = order.CreatedAt
	}
	if order.QueueDeadline.IsZero() {
		order.QueueDeadline = order.QueueEnteredAt.Add(24 * time.Hour)
	}
	order.UpdatedAt = now
	expected, err := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
	if err != nil {
		return err
	}
	if order.State == "" {
		order.State = expected
	} else if order.State != expected {
		return &core.ErrInvalidTransition{Space: core.WorkOrderLifecycle, From: "", Command: string(core.WorkOrderCmdCreate), Allowed: []core.TransitionAlternative{{Command: string(core.WorkOrderCmdCreate), To: string(expected)}}}
	}
	if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && m.taskBlockedLocked(order.TaskID) {
		order.QueueBlockedAt = order.QueueEnteredAt
	}
	if order.Stage == core.StageImplement {
		m.repinTaskDesignContextLocked(ctx, order.TaskID, order.QueueEnteredAt)
	}
	order.Claimable = order.ClaimableAt(now)
	if !order.QueueBlockedAt.IsZero() {
		order.Claimable = false
	}
	order.OperatorDirection = m.firstOrderDirectionLocked(order.TaskID, order.OperatorDirection)
	FreezePolishFailureReview(task, &order)
	m.persistGovernanceSnapshotLocked(&order)

	m.workOrders[order.ID] = order
	m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.created", Payload: WorkOrderEventPayload(order)})
	m.retireWorkOrderSiblingsLocked(ctx, order, "superseded by successor creation", now, true)
	return nil
}

func (m *memory) CreateReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, taskID string, seats ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if !lease.ValidForCommand(taskID, string(core.WorkOrderCmdCreate)) {
		return fmt.Errorf("review-round create requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if selected, present := WorkspaceFromContext(ctx); present && selected != "" && task.Workspace != selected {
		return fmt.Errorf("task %s belongs to workspace %s, not %s", taskID, task.Workspace, selected)
	}
	verifyOrders := m.taskOrdersLocked(taskID)
	if !core.ReviewRoundReady(task, verifyOrders) {
		return fmt.Errorf("review requires completed verification for the submitted head")
	}
	// Every seat names the sealed context it reviews (component-verification-service).
	binding, _ := ReviewRoundBindingFor(task, verifyOrders)
	if len(jobs) == 0 || len(jobs) != len(orders) {
		return fmt.Errorf("review round requires one job per work order")
	}
	round := orders[0].ReviewRound
	// A recorded round replays as a no-op (feature-review-seat-minimum RS-2).
	if m.reviewRoundSeatsExistLocked(task.Workspace, taskID, round) {
		return nil
	}
	existing := 0
	for _, order := range orders {
		if _, ok := m.workOrders[order.ID]; ok {
			existing++
		}
	}
	// A legacy round without a record keeps the order-count check.
	if existing == len(orders) {
		return nil
	}
	if existing != 0 {
		return fmt.Errorf("review round %d is only partially persisted", round)
	}
	for i, job := range jobs {
		if job.TaskID != taskID || job.Stage != core.StageReview || orders[i].TaskID != taskID || orders[i].JobID != job.ID || orders[i].ReviewRound != round {
			return fmt.Errorf("invalid review round member %d", i)
		}
		if _, _, exists := m.findJobLocked(job.ID); exists {
			return fmt.Errorf("%w: job %s already exists", ErrDispatchJobConflict, job.ID)
		}
	}
	// An enforcing task's round waits for its head's risk order; the hold is
	// rechecked here, in the act that writes the round
	// (component-review invariant 41; req-risk-based-review AC-5.10).
	if err := m.reviewRoundRiskHoldLocked(ctx, task, ReviewRoundHead(orders)); err != nil {
		return err
	}
	if err := CheckReviewRoundSeats(seats, task.SetupContract, m.approvedPlannedSeatsLocked(taskID), RiskSeatCount(task, m.riskRatingsLocked(ctx, task)), m.reviewRoundSeatsLocked(task.Workspace, taskID), len(orders)); err != nil {
		return err
	}
	if err := CheckReviewRoundCarriedSeats(seats, orders, m.listSeatApprovalCoverageLocked(task.Workspace, taskID)); err != nil {
		return err
	}
	now := time.Now().UTC()
	record := seats.Record(taskID, round, now)
	if err := record.Validate(); err != nil {
		return err
	}
	created, err := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
	if err != nil {
		return err
	}
	for i, job := range jobs {
		m.jobs[taskID] = append(m.jobs[taskID], job)
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job)})
		order := orders[i]
		if order.CreatedAt.IsZero() {
			order.CreatedAt = now
		}
		if order.QueueEnteredAt.IsZero() {
			order.QueueEnteredAt = order.CreatedAt
		}
		if order.QueueDeadline.IsZero() {
			order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
		}
		order.State, order.Claimable, order.UpdatedAt = created, true, now
		order.DeclaredReviewSeats = nil
		binding.Apply(&order)
		m.workOrders[order.ID] = order
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: job.ID, Kind: "work_order.created", Payload: WorkOrderEventPayload(order)})
	}
	m.putReviewRoundSeatsLocked(task.Workspace, record)
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "review.round_created", Payload: core.JSONPayload(ReviewRoundCreatedPayload(round, seats, orders))})
	return nil
}

func (m *memory) CreateStageWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, job core.Job, order core.WorkOrder) (bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return false, err
	}
	if !lease.ValidForCommand(job.TaskID, string(core.WorkOrderCmdCreate)) {
		return false, fmt.Errorf("stage work-order create requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[job.TaskID]
	if !ok {
		return false, fmt.Errorf("task %s: %w", job.TaskID, ErrNotFound)
	}
	if selected, present := WorkspaceFromContext(ctx); present && selected != "" && task.Workspace != selected {
		return false, fmt.Errorf("task %s belongs to workspace %s, not %s", job.TaskID, task.Workspace, selected)
	}
	if !core.ValidWorkOrderStage(order.Stage) || job.Stage == core.StageReview || order.Stage != job.Stage || order.TaskID != job.TaskID || order.JobID != job.ID || order.ID != job.ID {
		return false, fmt.Errorf("invalid stage work order %s", order.ID)
	}
	if err := core.ValidateVerifyDispatch(task, order); err != nil {
		return false, err
	}
	order.DeclaredReviewSeats = nil
	// Creation agrees with core.WorkOrderHoldsStage: for non-review stages, a
	// stored same-stage claim refuses creation for executor exclusivity even
	// behind a newer stage. In the absence of a claim, the latest-order
	// holding predicate governs admission; review rounds use their own
	// latest-round predicate (component-work-orders "Stages and order minting";
	// DEC-62).
	var taskOrders []core.WorkOrder
	for _, existing := range m.workOrders {
		if existing.TaskID == job.TaskID {
			taskOrders = append(taskOrders, existing)
		}
	}
	sortWorkOrders(taskOrders)
	if _, held := core.WorkOrderHoldsStage(taskOrders, job.Stage); held {
		return false, nil
	}
	if _, exists := m.workOrders[order.ID]; exists {
		return false, nil
	}
	if _, _, exists := m.findJobLocked(job.ID); exists {
		return false, fmt.Errorf("%w: job %s already exists without work order", ErrDispatchJobConflict, job.ID)
	}
	now := time.Now().UTC()
	m.jobs[job.TaskID] = append(m.jobs[job.TaskID], job)
	m.appendEventLocked(ctx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job)})
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	}
	if order.QueueEnteredAt.IsZero() {
		order.QueueEnteredAt = order.CreatedAt
	}
	if order.QueueDeadline.IsZero() {
		order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
	}
	state, err := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
	if err != nil {
		return false, err
	}
	order.State, order.Claimable, order.UpdatedAt = state, true, now
	if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && m.taskBlockedLocked(order.TaskID) {
		order.QueueBlockedAt, order.Claimable = order.QueueEnteredAt, false
	}
	order.OperatorDirection = m.firstOrderDirectionLocked(order.TaskID, order.OperatorDirection)
	FreezePolishFailureReview(task, &order)
	m.workOrders[order.ID] = order
	m.appendEventLocked(ctx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "work_order.created", Payload: WorkOrderEventPayload(order)})
	m.retireWorkOrderSiblingsLocked(ctx, order, "superseded by stage re-entry", now, true)
	return true, nil
}

// sortWorkOrders orders one task's orders by (created_at, id), the order
// core.WorkOrderBlocksStageMint expects.
func sortWorkOrders(orders []core.WorkOrder) {
	sort.Slice(orders, func(i, j int) bool {
		if orders[i].CreatedAt.Equal(orders[j].CreatedAt) {
			return orders[i].ID < orders[j].ID
		}
		return orders[i].CreatedAt.Before(orders[j].CreatedAt)
	})
}

func (m *memory) taskBlockedLocked(taskID string) bool {
	for dependencyID := range m.dependencies[taskID] {
		if dependency, exists := m.tasks[dependencyID]; exists && dependency.State != core.TaskMerged {
			return true
		}
	}
	return false
}

func (m *memory) RetryReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, request ReviewRoundRetryRequest, seats ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) (ReviewRoundRetryResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return ReviewRoundRetryResult{}, err
	}
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdCreate)) {
		return ReviewRoundRetryResult{}, fmt.Errorf("review retry requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.PRHead = strings.TrimSpace(request.PRHead)
	if request.RequestID == "" || request.Reason == "" || request.PRHead == "" {
		return ReviewRoundRetryResult{}, Refusef("review retry request_id, reason, and verified PR head are required")
	}
	workspace, _ := WorkspaceFromContext(ctx)
	key := request.RequestID
	if prior, ok := m.reviewRetries[key]; ok {
		if prior.Workspace != workspace || prior.Request != request {
			return ReviewRoundRetryResult{}, fmt.Errorf("%w: request_id %s was already used for different inputs", ErrReviewRetryConflict, request.RequestID)
		}
		return prior.Result, nil
	}
	task, ok := m.tasks[request.TaskID]
	if !ok || (workspace != "" && task.Workspace != workspace) {
		return ReviewRoundRetryResult{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	if len(jobs) == 0 || len(jobs) != len(orders) {
		return ReviewRoundRetryResult{}, fmt.Errorf("review retry requires one job per work order")
	}
	now := time.Now().UTC()
	var taskOrders []core.WorkOrder
	for id, order := range m.workOrders {
		if order.TaskID != request.TaskID || order.Stage != core.StageReview {
			continue
		}
		order = m.refreshWorkOrderLocked(ctx, order, now)
		m.workOrders[id] = order
		taskOrders = append(taskOrders, order)
	}
	recovery := ReviewRecoveryNeeded(taskOrders, m.events[request.TaskID])
	if recovery == nil || recovery.PriorRound != request.PriorRound {
		return ReviewRoundRetryResult{}, fmt.Errorf("%w: task %s has no matching terminal timed-out review round", ErrReviewRetryConflict, request.TaskID)
	}
	if err := AutomaticReviewRetryRefusal(request, recovery); err != nil {
		return ReviewRoundRetryResult{}, err
	}
	// The retried round reviews the same sealed context (component-verification-service).
	binding, failure := ReviewRoundBindingFor(task, m.taskOrdersLocked(request.TaskID))
	if failure == core.PolishFailureUnrecorded {
		return ReviewRoundRetryResult{}, PolishFailureUnrecordedRefusal(ErrReviewRetryConflict)
	}
	newRound := request.PriorRound + 1
	seenSeats := make(map[int]struct{}, len(orders))
	for i, job := range jobs {
		order := orders[i]
		if job.TaskID != request.TaskID || job.Stage != core.StageReview || order.TaskID != request.TaskID || order.JobID != job.ID || order.Stage != core.StageReview || order.ReviewRound != newRound || order.ReviewSeat < 1 || order.ReviewSeat > seats.SeatCount {
			return ReviewRoundRetryResult{}, fmt.Errorf("invalid review retry member %d", i)
		}
		if _, dup := seenSeats[order.ReviewSeat]; dup {
			return ReviewRoundRetryResult{}, fmt.Errorf("duplicate review retry seat %d", order.ReviewSeat)
		}
		seenSeats[order.ReviewSeat] = struct{}{}
		if _, _, exists := m.findJobLocked(job.ID); exists {
			return ReviewRoundRetryResult{}, fmt.Errorf("%w: %w: job %s already exists", ErrReviewRetryConflict, ErrDispatchJobConflict, job.ID)
		}
		if _, exists := m.workOrders[order.ID]; exists {
			return ReviewRoundRetryResult{}, fmt.Errorf("%w: work order %s already exists", ErrReviewRetryConflict, order.ID)
		}
	}
	if m.reviewRoundSeatsExistLocked(task.Workspace, request.TaskID, newRound) {
		return ReviewRoundRetryResult{}, fmt.Errorf("%w: review round %d is already recorded", ErrReviewRetryConflict, newRound)
	}
	head := ReviewRoundHead(orders)
	if head == "" {
		head = request.PRHead
	}
	if err := m.reviewRoundRiskHoldLocked(ctx, task, head); err != nil {
		return ReviewRoundRetryResult{}, fmt.Errorf("%w: %w", ErrReviewRetryConflict, err)
	}
	if err := CheckReviewRoundSeats(seats, task.SetupContract, m.approvedPlannedSeatsLocked(request.TaskID), RiskSeatCount(task, m.riskRatingsLocked(ctx, task)), m.reviewRoundSeatsLocked(task.Workspace, request.TaskID), len(orders)); err != nil {
		return ReviewRoundRetryResult{}, fmt.Errorf("%w: %w", ErrReviewRetryConflict, err)
	}
	if err := CheckReviewRoundCarriedSeats(seats, orders, m.listSeatApprovalCoverageLocked(task.Workspace, request.TaskID)); err != nil {
		return ReviewRoundRetryResult{}, fmt.Errorf("%w: %w", ErrReviewRetryConflict, err)
	}
	record := seats.Record(request.TaskID, newRound, now)
	if err := record.Validate(); err != nil {
		return ReviewRoundRetryResult{}, fmt.Errorf("%w: %w", ErrReviewRetryConflict, err)
	}
	createdState, err := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
	if err != nil {
		return ReviewRoundRetryResult{}, err
	}
	created := make([]core.WorkOrder, 0, len(orders))
	for i, job := range jobs {
		m.jobs[request.TaskID] = append(m.jobs[request.TaskID], job)
		m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job), At: now})
		order := orders[i]
		if order.CreatedAt.IsZero() {
			order.CreatedAt = now
		}
		if order.QueueEnteredAt.IsZero() {
			order.QueueEnteredAt = order.CreatedAt
		}
		if order.QueueDeadline.IsZero() {
			order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
		}
		order.State, order.Claimable, order.UpdatedAt = createdState, true, now
		order.DeclaredReviewSeats = nil
		binding.Apply(&order)
		m.workOrders[order.ID] = order
		created = append(created, order)
		m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, JobID: job.ID, Kind: "work_order.created", Payload: WorkOrderEventPayload(order), At: now})
	}
	actor := ActorFromContext(ctx)
	timedOutIDs := make([]string, 0, len(recovery.TimedOutOrders))
	for _, order := range recovery.TimedOutOrders {
		timedOutIDs = append(timedOutIDs, order.ID)
	}
	inconsistentIDs := make([]string, 0, len(recovery.InconsistentOrders))
	for _, order := range recovery.InconsistentOrders {
		inconsistentIDs = append(inconsistentIDs, order.ID)
	}
	exhaustedIDs := make([]string, 0, len(recovery.ExhaustedOrders))
	for _, order := range recovery.ExhaustedOrders {
		exhaustedIDs = append(exhaustedIDs, order.ID)
	}
	payload := map[string]any{"request_id": request.RequestID, "workspace_id": workspace, "task_id": request.TaskID, "actor": actor.ID, "reason": request.Reason, "prior_round": request.PriorRound, "new_round": newRound, "pr_head": request.PRHead, "timed_out_work_order_ids": timedOutIDs, "inconsistent_work_order_ids": inconsistentIDs, "exhausted_work_order_ids": exhaustedIDs, "setup_name": task.SetupName, "setup_contract": task.SetupContract}
	if request.Automatic {
		payload["automatic"] = true
	}
	m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, Kind: "review.round_retried", Payload: core.JSONPayload(payload), At: now})
	m.putReviewRoundSeatsLocked(task.Workspace, record)
	createdPayload := ReviewRoundCreatedPayload(newRound, seats, orders)
	createdPayload["retry_request_id"] = request.RequestID
	m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, Kind: "review.round_created", Payload: core.JSONPayload(createdPayload), At: now})
	result := ReviewRoundRetryResult{RequestID: request.RequestID, TaskID: request.TaskID, PriorRound: request.PriorRound, NewRound: newRound, PRHead: request.PRHead, WorkOrders: created}
	m.reviewRetries[key] = memoryReviewRoundRetry{Workspace: workspace, Request: request, Result: result}
	return result, nil
}

func (m *memory) RecoverInterruptedReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, request InterruptedReviewRecoveryRequest, queueTimeout time.Duration) (InterruptedReviewRecoveryResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return InterruptedReviewRecoveryResult{}, err
	}
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdRecover)) {
		return InterruptedReviewRecoveryResult{}, fmt.Errorf("interrupted review recovery requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.RequestID == "" || request.TaskID == "" || request.Round <= 0 || queueTimeout <= 0 {
		return InterruptedReviewRecoveryResult{}, Refusef("interrupted review recovery requires task, request_id, round, and queue timeout")
	}
	workspace, _ := WorkspaceFromContext(ctx)
	key := request.RequestID
	if prior, ok := m.interruptedReviewRecoveries[key]; ok {
		if prior.Workspace != workspace || prior.Request.TaskID != request.TaskID || prior.Request.RequestID != request.RequestID || prior.Request.Round != request.Round {
			return InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: request_id %s was already used for different inputs", ErrReviewRetryConflict, request.RequestID)
		}
		return prior.Result, nil
	}
	task, ok := m.tasks[request.TaskID]
	if !ok || task.Workspace != workspace {
		return InterruptedReviewRecoveryResult{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	if core.TaskTerminal(task.State) {
		return InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: terminal task %s cannot recover review work", ErrReviewRetryConflict, request.TaskID)
	}
	now := time.Now().UTC()
	latestRound := 0
	for _, order := range m.workOrders {
		if order.TaskID == request.TaskID && order.Stage == core.StageReview && order.ReviewRound > latestRound {
			latestRound = order.ReviewRound
		}
	}
	verdicts := completedReviewWorkOrderIDs(m.events[request.TaskID], latestRound)
	var taskOrders []core.WorkOrder
	for id, order := range m.workOrders {
		if order.TaskID != request.TaskID || order.Stage != core.StageReview {
			continue
		}
		// Durable verdict evidence owns the seat even when an old queue row's
		// clocks have elapsed. Recovery must not rewrite that historical row.
		if !verdicts[order.ID] {
			order = m.refreshWorkOrderLocked(ctx, order, now)
			m.workOrders[id] = order
		}
		taskOrders = append(taskOrders, order)
	}
	recovery := InterruptedReviewRecoveryNeeded(task, CurrentReviewOrders(taskOrders, m.events[request.TaskID]), m.events[request.TaskID])
	if recovery == nil || recovery.ReviewRound != request.Round {
		return InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: task %s has no matching interrupted review round", ErrReviewRetryConflict, request.TaskID)
	}
	if err := AutomaticInterruptedRecoveryRefusal(request, recovery); err != nil {
		return InterruptedReviewRecoveryResult{}, err
	}
	if m.polishFailureLocked(task) == core.PolishFailureUnrecorded {
		return InterruptedReviewRecoveryResult{}, PolishFailureUnrecordedRefusal(ErrReviewRetryConflict)
	}
	result := InterruptedReviewRecoveryResult{
		RequestID:       request.RequestID,
		TaskID:          request.TaskID,
		ReviewRound:     request.Round,
		RecoveredOrders: make([]core.WorkOrder, 0, len(recovery.EligibleOrders)),
		RetainedOrders:  append(make([]core.WorkOrder, 0, len(recovery.RetainedOrders)), recovery.RetainedOrders...),
	}
	actor := ActorFromContext(ctx)
	for _, eligible := range recovery.EligibleOrders {
		order := m.workOrders[eligible.ID]
		priorOutcome := order.LastAttemptOutcome
		if !request.Automatic {
			order.Checkpoint = AnswerCheckpoint(ctx, order.Checkpoint, now)
		}
		order.LastAttemptOutcome = ""
		order.RetrySuppressed = false
		order.RetrySuppressionReason = ""
		order.AutomaticRetryCount = 0
		order.NextRetryAt = time.Time{}
		order.QueueEnteredAt, order.QueueDeadline = now, now.Add(queueTimeout)
		order.RedispatchCount++
		order.UpdatedAt, order.Claimable = now, true
		order.ClearExecutionPins()
		if change := request.Refreezes[order.ID]; change != nil {
			order.ExecutionTimeoutText = change.ExecutionTimeoutText
		}
		m.workOrders[order.ID] = order
		result.RecoveredOrders = append(result.RecoveredOrders, order)
		m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, JobID: order.JobID, Kind: "review.seat_recovered", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"workspace_id": workspace, "review_round": request.Round, "review_seat": order.ReviewSeat, "work_order_id": order.ID, "request_id": request.RequestID, "prior_state": core.WorkOrderQueued, "prior_outcome": priorOutcome, "resulting_state": order.State, "outcome": "recovered", "setup_name": task.SetupName, "setup_contract": task.SetupContract}), At: now})
	}
	for _, retained := range recovery.RetainedOrders {
		m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, JobID: retained.JobID, Kind: "review.seat_recovery_skipped", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"workspace_id": workspace, "review_round": request.Round, "review_seat": retained.ReviewSeat, "work_order_id": retained.ID, "request_id": request.RequestID, "prior_state": retained.State, "resulting_state": retained.State, "outcome": "retained_completed", "setup_name": task.SetupName, "setup_contract": task.SetupContract}), At: now})
	}
	recoveredPayload := map[string]any{"workspace_id": workspace, "review_round": request.Round, "request_id": request.RequestID, "actor": actor.ID, "recovered_seats": len(result.RecoveredOrders), "retained_completed_seats": len(result.RetainedOrders)}
	if request.Automatic {
		recoveredPayload["automatic"] = true
	}
	m.appendEventLocked(ctx, core.Event{TaskID: request.TaskID, Kind: "review.round_recovered", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(recoveredPayload), At: now})
	m.interruptedReviewRecoveries[key] = memoryInterruptedReviewRecovery{Workspace: workspace, Request: request, Result: result}
	return result, nil
}

// memoryWorkOrderNotFound keeps the memory backend's existing message while
// classifying it as ErrNotFound, as the PostgreSQL and SingleStore readers do,
// so callers can tell a missing order from a failed read.
type memoryWorkOrderNotFound string

func (id memoryWorkOrderNotFound) Error() string { return "work order " + string(id) + " not found" }

func (memoryWorkOrderNotFound) Is(target error) bool { return target == ErrNotFound }

func (m *memory) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	order, ok := m.workOrders[id]
	if !ok {
		return core.WorkOrder{}, memoryWorkOrderNotFound(id)
	}
	if selected, present := WorkspaceFromContext(ctx); present && selected != "" && m.tasks[order.TaskID].Workspace != selected {
		return core.WorkOrder{}, memoryWorkOrderNotFound(id)
	}
	order.Assignee = m.taskAssigneeLocked(order.TaskID)
	return ProjectWorkOrderAt(order, time.Now().UTC()), nil
}

func (m *memory) ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	orders := make([]core.WorkOrder, 0, len(m.workOrders))
	for _, order := range m.workOrders {
		order.Assignee = m.taskAssigneeLocked(order.TaskID)
		orders = append(orders, ProjectWorkOrderAt(order, now))
	}
	// Ties break by ID, as PostgreSQL's ORDER BY created_at,id does, so the
	// latest order a reader picks is stable across reads.
	sort.Slice(orders, func(i, j int) bool {
		if orders[i].CreatedAt.Equal(orders[j].CreatedAt) {
			return orders[i].ID < orders[j].ID
		}
		return orders[i].CreatedAt.Before(orders[j].CreatedAt)
	})
	return orders, nil
}

// LiveWorkOrderStates are the stored states ListLiveWorkOrders selects. Clock
// projection maps them only to each other, so the read never needs a terminal
// order (component-work-orders, Listing).
var LiveWorkOrderStates = []core.WorkOrderState{core.WorkOrderQueued, core.WorkOrderClaimed, core.WorkOrderStale, core.WorkOrderTimedOut}

func (m *memory) ListLiveWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	selected, scoped := WorkspaceFromContext(ctx)
	now := time.Now()
	orders := make([]core.WorkOrder, 0)
	for _, order := range m.workOrders {
		if !slices.Contains(LiveWorkOrderStates, order.State) {
			continue
		}
		if scoped && selected != "" && m.tasks[order.TaskID].Workspace != selected {
			continue
		}
		order.Assignee = m.taskAssigneeLocked(order.TaskID)
		orders = append(orders, withoutAuthoritySnapshots(ProjectWorkOrderAt(order, now)))
	}
	sortLiveQueue(orders)
	return orders, nil
}

func (m *memory) ListLiveWorkOrderPage(ctx context.Context, q LiveWorkOrderQuery) ([]core.WorkOrder, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	selected, scoped := WorkspaceFromContext(ctx)
	// A caller can build the cursor from a returned order, whose entry holds
	// nanoseconds here. The cut is the one the SQL predicate makes.
	var after WorkOrderKey
	if q.After != nil {
		after = WorkOrderKey{QueueEnteredAt: queueInstant(q.After.QueueEnteredAt), ID: q.After.ID}
	}
	orders := []core.WorkOrder{}
	for _, order := range m.workOrders {
		if !slices.Contains(LiveWorkOrderStates, order.State) || scoped && selected != "" && m.tasks[order.TaskID].Workspace != selected || q.Stage != "" && order.Stage != q.Stage {
			continue
		}
		// The seek reads the projected queue entry, as the SQL predicate does.
		order = ProjectWorkOrderAt(order, q.Now)
		if q.After != nil && QueueKey(order).Compare(after) <= 0 {
			continue
		}
		state := q.State
		if state == "claimable" {
			state = "queued"
		}
		if state != "" && string(order.State) != state || q.Candidates && !order.Claimable {
			continue
		}
		order.Assignee = m.taskAssigneeLocked(order.TaskID)
		orders = append(orders, withoutAuthoritySnapshots(order))
	}
	sortLiveQueue(orders)
	total := len(orders)
	start := min(q.Offset, total)
	end := min(start+q.Limit, total)
	return orders[start:end], total, nil
}

// withoutAuthoritySnapshots clears the served-requirement and governance
// snapshots on a copy, as the durable backends' activityWorkOrderColumns
// leave them NULL, so a fold read returns the same order on every backend
// (component-work-orders invariant 23).
func withoutAuthoritySnapshots(order core.WorkOrder) core.WorkOrder {
	order.ServedRequirementSnapshot = nil
	order.GovernanceSnapshot = nil
	order.GovernanceSnapshotDigest = ""
	return order
}

// ListWorkOrdersForTasks reads the requested tasks' orders of the selected
// workspace without authority snapshots, as PostgreSQL and SingleStore do.
func (m *memory) ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	if len(taskIDs) == 0 {
		return []core.WorkOrder{}, nil
	}
	wanted := make(map[string]bool, len(taskIDs))
	for _, taskID := range taskIDs {
		wanted[taskID] = true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	selected, scoped := WorkspaceFromContext(ctx)
	now := time.Now()
	orders := make([]core.WorkOrder, 0)
	for _, order := range m.workOrders {
		task, ok := m.tasks[order.TaskID]
		if !wanted[order.TaskID] || scoped && selected != "" && (!ok || task.Workspace != selected) {
			continue
		}
		order.Assignee = m.hydrateAssigneeLocked(task.Workspace, task.Assignee)
		orders = append(orders, withoutAuthoritySnapshots(ProjectWorkOrderAt(order, now)))
	}
	sort.Slice(orders, func(i, j int) bool {
		if orders[i].CreatedAt.Equal(orders[j].CreatedAt) {
			return orders[i].ID < orders[j].ID
		}
		return orders[i].CreatedAt.Before(orders[j].CreatedAt)
	})
	return orders, nil
}

func (m *memory) ListCheckpointContextCandidates(ctx context.Context, requirementID string) ([]CheckpointContextCandidate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	result := []CheckpointContextCandidate{}
	for _, task := range m.tasks {
		if task.Workspace != workspace || core.TaskTerminal(task.State) {
			continue
		}
		attached, _ := ActiveTaskContextReferences(ChronologicalTaskEvents(m.events[task.ID]))
		if attached[requirementID] {
			continue
		}
		// The latest order is read from the view the next action selects
		// from, so a record-mode risk order never hides a checkpoint that
		// the task's agent question states (component-next-action, The
		// statement).
		var taskOrders []core.WorkOrder
		for _, order := range m.workOrders {
			if order.TaskID == task.ID {
				taskOrders = append(taskOrders, order)
			}
		}
		sortWorkOrders(taskOrders)
		taskOrders = nextaction.SelectableOrders(task, taskOrders)
		var latest *core.WorkOrder
		if len(taskOrders) > 0 {
			latest = &taskOrders[len(taskOrders)-1]
		}
		if latest == nil || latest.State != core.WorkOrderQueued ||
			latest.LastAttemptOutcome != core.WorkOrderOutcomeReleased ||
			latest.LastFailureMessage != core.WorkOrderReleaseReasonOperatorCheckpointReached {
			continue
		}
		result = append(result, CheckpointContextCandidate{ID: task.ID, Title: task.Title, State: task.State})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

// ProjectWorkOrderAt applies elapsed clock semantics to a copy for
// observational responses. It performs no store writes; the queue order clock
// persists the same canonical commands asynchronously. The copy owns its
// declared review seat count, so a reader cannot mutate stored state through
// it (feature-review-seat-minimum RS-2, RS-4).
//
// No clock reads queue_deadline: an order nobody has claimed waits with no
// deadline, and a stored order still holding the retired stale value reads as
// the queued order the clock persists (component-work-orders invariants 5 and
// 8; req-task-lifecycle-and-queue AC-9.5).
func ProjectWorkOrderAt(order core.WorkOrder, now time.Time) core.WorkOrder {
	order.DeclaredReviewSeats = copySeatCount(order.DeclaredReviewSeats)
	order = NormalizeLegacyStaleWorkOrder(order, now)
	if (order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed) &&
		clockElapsed(order.ExecutionDeadline, now) {
		if order.State == core.WorkOrderClaimed {
			order.LastAttemptID = order.AttemptID
			clearClaimOwnership(&order)
			order.ClaimExpiryUnpersisted = true
		}
		order.State = core.WorkOrderTimedOut
		order.Claimable = false
		order.LeaseExpiresAt = time.Time{}
		return order
	}
	if order.State == core.WorkOrderClaimed && clockElapsed(order.LeaseExpiresAt, now) {
		taskRunClaim := core.IsTaskRunClaimantID(order.ClaimantID)
		reenterQueueAtLeaseExpiry(&order)
		order.LastAttemptID = order.AttemptID
		clearActiveAttempt(&order)
		order.ClearExecutionPins()
		order.State = core.WorkOrderQueued
		order.Claimable = taskRunClaim
		order.LastAttemptOutcome = core.WorkOrderOutcomeExpired
		order.NextRetryAt = time.Time{}
		order.RetrySuppressed = !taskRunClaim
		order.ClaimExpiryUnpersisted = true
		return order
	}
	if order.State == core.WorkOrderQueued && !order.QueueBlockedAt.IsZero() {
		order.Claimable = false
		return order
	}
	order.Claimable = order.ClaimableAt(now)
	return order
}

func (m *memory) ListTaskWorkOrders(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, workspaceSelected := WorkspaceFromContext(ctx)
	now := time.Now().UTC()
	out := make([]core.WorkOrder, 0)
	for _, order := range m.workOrders {
		task, ok := m.tasks[order.TaskID]
		if !ok || order.TaskID != taskID || workspaceSelected && workspace != "" && task.Workspace != workspace {
			continue
		}
		order.Assignee = m.hydrateAssigneeLocked(task.Workspace, task.Assignee)
		// Pin bodies stay out of the projected read, as in the SQL backends;
		// the digest stays, ListTaskWorkOrdersSnapshot returns the bodies.
		order.ServedRequirementSnapshot, order.GovernanceSnapshot = nil, nil
		out = append(out, ProjectWorkOrderAt(order, now))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}
func (m *memory) ListTaskWorkOrdersStored(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, workspaceSelected := WorkspaceFromContext(ctx)
	out := make([]core.WorkOrder, 0)
	for _, order := range m.workOrders {
		task, ok := m.tasks[order.TaskID]
		if !ok || order.TaskID != taskID || workspaceSelected && workspace != "" && task.Workspace != workspace {
			continue
		}
		order.Assignee = m.hydrateAssigneeLocked(task.Workspace, task.Assignee)
		order.DeclaredReviewSeats = copySeatCount(order.DeclaredReviewSeats)
		out = append(out, withoutAuthoritySnapshots(order))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// WorkOrderAuditPins says which pin bodies one stored order holds: a
// served-requirement snapshot with at least one requirement, and a governance
// snapshot. These are the cases where the snapshot read's JSON carries the
// served_requirement_snapshot or governance_snapshot field.
type WorkOrderAuditPins struct {
	ServedRequirements bool
	Governance         bool
}

// Any reports whether the order holds at least one pin body.
func (p WorkOrderAuditPins) Any() bool { return p.ServedRequirements || p.Governance }

func (m *memory) ListTaskWorkOrderAuditPins(ctx context.Context, taskID string) (map[string]WorkOrderAuditPins, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, workspaceSelected := WorkspaceFromContext(ctx)
	out := map[string]WorkOrderAuditPins{}
	for _, order := range m.workOrders {
		task, ok := m.tasks[order.TaskID]
		if !ok || order.TaskID != taskID || workspaceSelected && workspace != "" && task.Workspace != workspace {
			continue
		}
		pins := WorkOrderAuditPins{ServedRequirements: len(order.ServedRequirementSnapshot) > 0, Governance: order.GovernanceSnapshot != nil}
		if pins.Any() {
			out[order.ID] = pins
		}
	}
	return out, nil
}

func (m *memory) ListTaskWorkOrdersSnapshot(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, workspaceSelected := WorkspaceFromContext(ctx)
	now := time.Now().UTC()
	orders := make([]core.WorkOrder, 0)
	for _, order := range m.workOrders {
		task, ok := m.tasks[order.TaskID]
		if !ok || order.TaskID != taskID || workspaceSelected && workspace != "" && task.Workspace != workspace {
			continue
		}
		order.Assignee = m.hydrateAssigneeLocked(task.Workspace, task.Assignee)
		orders = append(orders, ProjectWorkOrderAt(order, now))
	}
	sort.Slice(orders, func(i, j int) bool {
		if orders[i].CreatedAt.Equal(orders[j].CreatedAt) {
			return orders[i].ID < orders[j].ID
		}
		return orders[i].CreatedAt.Before(orders[j].CreatedAt)
	})
	return orders, nil
}

func (m *memory) ListElapsedWorkOrderTaskIDs(ctx context.Context, now time.Time) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	selected, _ := WorkspaceFromContext(ctx)
	seen := map[string]struct{}{}
	// The plan revision attempts are read once per task that has a
	// candidate order (req-bounded-automatic-recovery AC-2.4).
	taskOrders := map[string][]core.WorkOrder{}
	for _, order := range m.workOrders {
		taskOrders[order.TaskID] = append(taskOrders[order.TaskID], order)
	}
	requestedByTask := map[string]PlanRevisionAttempts{}
	for _, order := range m.workOrders {
		if selected != "" && m.tasks[order.TaskID].Workspace != selected {
			continue
		}
		requested, read := requestedByTask[order.TaskID]
		if !read {
			var err error
			if requested, err = m.planRevisionAttemptsLocked(order.TaskID, taskOrders[order.TaskID]); err != nil {
				return nil, err
			}
			requestedByTask[order.TaskID] = requested
		}
		elapsedExecution := (order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed) &&
			!order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now)
		elapsedClaim := order.State == core.WorkOrderClaimed && !order.LeaseExpiresAt.IsZero() && !order.LeaseExpiresAt.After(now)
		// No queue deadline selects clock work; a stored stale order is
		// selected so the clock returns it to queued (component-work-orders
		// invariant 5).
		legacyStale := order.State == core.WorkOrderStale
		// A released authority conflict is a candidate whatever the recovery
		// bound (feature-bounded-automatic-recovery AR-3a).
		answered := AnsweredAuthorityCandidate(m.tasks[order.TaskID], order)
		if elapsedExecution || elapsedClaim || legacyStale || answered || m.automaticRecoveryCandidateLocked(ctx, order, requested, now) {
			seen[order.TaskID] = struct{}{}
		}
	}
	orphans := map[string]struct{}{}
	for _, order := range m.workOrders {
		task := m.tasks[order.TaskID]
		if (selected != "" && task.Workspace != selected) || !core.TaskTerminal(task.State) ||
			order.State == core.WorkOrderCompleted || order.State == core.WorkOrderCancelled {
			continue
		}
		orphans[order.TaskID] = struct{}{}
	}
	orphanIDs := make([]string, 0, len(orphans))
	for taskID := range orphans {
		orphanIDs = append(orphanIDs, taskID)
	}
	sort.Strings(orphanIDs)
	if len(orphanIDs) > TerminalOrphanTaskBatch {
		orphanIDs = orphanIDs[:TerminalOrphanTaskBatch]
	}
	for _, taskID := range orphanIDs {
		seen[taskID] = struct{}{}
	}
	result := make([]string, 0, len(seen))
	for taskID := range seen {
		result = append(result, taskID)
	}
	sort.Strings(result)
	return result, nil
}

// TerminalOrphanTaskBatch bounds how many merged or closed tasks still holding
// a non-terminal order one order-clock tick selects per workspace, beside the
// tasks with a due transition (component-work-orders "Three clocks").
const TerminalOrphanTaskBatch = 100

func (m *memory) ApplyWorkOrderClock(ctx context.Context, lease taskops.TaskLease, taskID string, now time.Time) (int, error) {
	if _, err := RequireActor(ctx); err != nil {
		return 0, err
	}
	if !lease.ValidFor(taskID) {
		return 0, fmt.Errorf("work-order lifecycle mutation requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// An order of a terminal task has no clock: retire what history left open
	// instead of marking it stale or timed_out (component-work-orders "Three
	// clocks").
	if task, ok := m.tasks[taskID]; ok && core.TaskTerminal(task.State) {
		actor := ActorFromContext(ctx)
		return len(m.cancelTaskWorkOrdersLocked(ctx, taskID, "", actor.ID, actor.Role, now)), nil
	}
	count := 0
	for id, order := range m.workOrders {
		if order.TaskID != taskID {
			continue
		}
		before := order.State
		order = m.refreshWorkOrderLocked(ctx, order, now)
		m.workOrders[id] = order
		if order.State != before {
			count++
		}
	}
	acted, err := m.applyAutomaticRecoveryLocked(ctx, taskID, now)
	return count + acted, err
}

func (m *memory) ClaimWorkOrderCommand(ctx context.Context, lifecycleLease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	return m.claimUnderTaskLock(ctx, id, func(locked context.Context) (core.WorkOrder, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.claimWorkOrderLocked(locked, lifecycleLease, id, claim, refuseMemoryCompanionClaim)
	})
}

// claimUnderTaskLock serializes a memory claim, or a report on one, with the
// task's side-effect lock, as PostgreSQL lockWorkOrderTaskTx and SingleStore orderTx → taskTx
// do, so a reclaim never interleaves with plan or implementation submission
// work done under that lock (component-mcp-protocol v48 invariant 8). It
// resolves the task ID under a read hold it releases first, takes the
// workspace and task lock before m.mu, and runs claim, which takes m.mu and
// re-reads and validates the order and task. It never waits for the task
// lock while it holds m.mu, and a context that already owns the lock reuses
// it.
func (m *memory) claimUnderTaskLock(ctx context.Context, id string, claim func(context.Context) (core.WorkOrder, error)) (core.WorkOrder, error) {
	m.mu.RLock()
	order, ok := m.workOrders[id]
	m.mu.RUnlock()
	if !ok {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", id, ErrNotFound)
	}
	workspace, _ := WorkspaceFromContext(ctx)
	var result core.WorkOrder
	err := m.withTaskSideEffectLock(ctx, workspace, order.TaskID, func(locked context.Context) error {
		// A request cancelled while it waited for the lock claims nothing,
		// as a SQL claim whose context ends while it waits is rolled back.
		if ctxErr := locked.Err(); ctxErr != nil {
			return ctxErr
		}
		var claimErr error
		result, claimErr = claim(locked)
		return claimErr
	})
	return result, err
}

// claimWorkOrderLocked is the memory claim under m.mu. A Companion claim
// (claim.CompanionID set) runs companion under the same hold before any
// write, in place of the person's assignee comparison
// (component-companions invariant 2).
func (m *memory) claimWorkOrderLocked(ctx context.Context, lifecycleLease taskops.TaskLease, id string, claim core.WorkOrderClaim, companion memoryCompanionPolicy) (core.WorkOrder, error) {
	order, ok := m.workOrders[id]
	if !ok {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", id, ErrNotFound)
	}
	if !lifecycleLease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdClaim)) {
		return core.WorkOrder{}, fmt.Errorf("work-order claim requires a valid taskops lease")
	}
	// The assignee, with an assigned connection's live allowed_stages, is
	// read under the same hold that accepts the claim (component-work-orders
	// invariant 10; component-companions invariant 2).
	assignee := m.taskAssigneeLocked(order.TaskID)
	if strings.TrimSpace(claim.CompanionID) != "" {
		task := m.tasks[order.TaskID]
		if err := companion(CompanionClaimSubjectFor(task.Workspace, claim, order, assignee)); err != nil {
			return core.WorkOrder{}, CompanionRefusal(OpClaim, order, err)
		}
	} else if err := MemberClaimRefusal(order.TaskID, assignee, claim.OwnerUserID, order.Stage); err != nil {
		return core.WorkOrder{}, AssignedElsewhereRefusal(OpClaim, order, err)
	}
	if !core.ValidWorkOrderStage(order.Stage) {
		return core.WorkOrder{}, InvalidOrderStageRefusal(order, fmt.Errorf("invalid work-order stage %s", order.Stage))
	}
	var claimOrders []core.WorkOrder
	for _, candidate := range m.workOrders {
		if candidate.TaskID == order.TaskID {
			claimOrders = append(claimOrders, candidate)
		}
	}
	// A stored stale order is a queued order the clock has not yet returned
	// (component-work-orders invariant 5), so it meets the same refusals.
	if order.State == core.WorkOrderQueued || order.State == core.WorkOrderStale {
		if err := ClaimRecoveryRefusal(m.tasks[order.TaskID], order, claimOrders); err != nil {
			return core.WorkOrder{}, err
		}
		if err := ClaimPlanRevisionRefusal(m.tasks[order.TaskID], m.events[order.TaskID], order); err != nil {
			return core.WorkOrder{}, err
		}
	}
	for _, other := range m.workOrders {
		if core.ConflictingExecutorClaims(order, other) {
			return core.WorkOrder{}, ActiveClaimConflictRefusal(order, other.Stage, fmt.Errorf("conflicting claimed order %s", other.ID))
		}
	}
	now := time.Now().UTC()
	if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && !order.QueueBlockedAt.IsZero() && !m.taskBlockedLocked(order.TaskID) {
		order.QueueDeadline = order.QueueDeadline.Add(now.Sub(order.QueueBlockedAt))
		order.QueueBlockedAt = time.Time{}
		m.workOrders[id] = order
	}
	order = m.refreshWorkOrderLocked(ctx, order, now)
	if order.Stage == core.StageReview && m.reviewSeatAcceptedLocked(order) {
		return core.WorkOrder{}, ReviewVerdictRecordedRefusal(OpClaim, order, fmt.Errorf("accepted review seat %s is terminal and cannot be claimed", id))
	}
	// refreshWorkOrderLocked has returned a stored stale order to queued, so
	// no stale state reaches here (component-work-orders invariant 5).
	if order.State == core.WorkOrderTimedOut {
		return core.WorkOrder{}, ExecutionDeadlineRefusal(OpClaim, order, fmt.Errorf("%w: %s", ErrWorkOrderTimedOut, id))
	}
	if order.State == core.WorkOrderClaimed && order.LeaseExpiresAt.After(now) {
		return core.WorkOrder{}, WorkOrderAlreadyClaimed(order)
	}
	if order.State != core.WorkOrderQueued && order.State != core.WorkOrderClaimed {
		return core.WorkOrder{}, OrderNotClaimableRefusal(order, fmt.Errorf("work order %s is not claimable", id))
	}
	if !order.ClaimableAt(now) {
		if order.RetrySuppressed {
			return core.WorkOrder{}, ClaimStopRefusal(order, fmt.Errorf("work order %s automatic retry is suppressed; operator recovery is required", id))
		}
		return core.WorkOrder{}, RetryBackoffRefusal(order, fmt.Errorf("work order %s is in retry backoff until %s", id, order.NextRetryAt.Format(time.RFC3339Nano)))
	}
	if order.Stage == core.StageImplement || order.Stage == core.StageVerify {
		var blockingTaskIDs []string
		for dependencyID := range m.dependencies[order.TaskID] {
			if dependency, ok := m.tasks[dependencyID]; ok && dependency.State != core.TaskMerged {
				blockingTaskIDs = append(blockingTaskIDs, dependencyID)
			}
		}
		if len(blockingTaskIDs) > 0 {
			sort.Strings(blockingTaskIDs)
			return core.WorkOrder{}, DependenciesUnmergedRefusal(order, fmt.Errorf("task %s is blocked by unmerged dependencies: %s", order.TaskID, strings.Join(blockingTaskIDs, ", ")))
		}
	}
	if task := m.tasks[order.TaskID]; ReviewSeatTakesVerifiedPins(task, order) {
		// A review seat of a task whose verify stage is on takes the pins of
		// the sealed context its round names at its first claim, and keeps
		// them after. The claim's own snapshots are never read
		// (DEC-185(4); feature-stops-clear-themselves change 4).
		if ReviewSeatFirstPin(order) {
			vc, err := VerifiedReviewSeatContext(task, order, m.verificationRowsLocked(task.Workspace, order.TaskID, VerificationReviewPinTables))
			if err != nil {
				return core.WorkOrder{}, err
			}
			source, ok := m.workOrders[vc.WorkOrderID]
			if !ok {
				return core.WorkOrder{}, VerifiedReviewSeatSourceMissing(order)
			}
			requirements, governance, err := VerifiedReviewSeatPins(task, order, vc, source)
			if err != nil {
				return core.WorkOrder{}, err
			}
			order.ServedRequirementSnapshot, order.GovernanceSnapshot = requirements, governance
			m.persistGovernanceSnapshotLocked(&order)
		}
	} else if order.Stage == core.StageReview || order.Stage == core.StageVerify {
		repin := VerifyClaimRepinsAuthority(order, m.verificationRowsLocked(m.tasks[order.TaskID].Workspace, order.TaskID, VerificationRepinTables))
		if (order.ServedRequirementSnapshot == nil || repin) && claim.Requirements != nil {
			order.ServedRequirementSnapshot = append([]core.ServedRequirementContext{}, claim.Requirements...)
		}
		if claim.Governance != nil {
			PinClaimGovernance(&order, claim.Governance, repin)
		}
		m.persistGovernanceSnapshotLocked(&order)

	}
	if order.Stage == core.StageReview {
		for _, candidate := range m.workOrders {
			if candidate.ID != order.ID && candidate.TaskID == order.TaskID &&
				(candidate.Stage == core.StageImplement || (candidate.Stage == core.StageReview && candidate.ReviewRound == order.ReviewRound)) &&
				((claim.SessionID != "" && candidate.SessionID == claim.SessionID) || (claim.ClientToken != "" && candidate.ClientTokenHash == tokenHash(claim.ClientToken))) {
				return core.WorkOrder{}, ReviewNotIndependentRefusal(order, fmt.Errorf("self-review forbidden: review session independence requires a fresh session and client token"))
			}
		}
		for _, event := range m.events[order.TaskID] {
			if event.Kind != "work_order.claimed" {
				continue
			}
			var prior core.WorkOrder
			if json.Unmarshal(event.Payload, &prior) == nil && prior.ID != order.ID &&
				(prior.Stage == core.StageImplement || (prior.Stage == core.StageReview && prior.ReviewRound == order.ReviewRound)) &&
				claim.SessionID != "" && prior.SessionID == claim.SessionID {
				return core.WorkOrder{}, ReviewNotIndependentRefusal(order, fmt.Errorf("self-review forbidden: review session independence requires a session not used by another seat or the implementer"))
			}
		}
		if err := ReviewSeatModelRefusal(m.tasks[order.TaskID], order, claim.Model, claimOrders, now); err != nil {
			return core.WorkOrder{}, ReviewSeatModelClaimRefusal(order, claim.Model, err)
		}
		order.ModelEnforcement = "self-reported"
	}
	// A risk order is claimable only by a session independent of the task's
	// planning, implementation, and review (req-risk-based-review AC-12.1;
	// component-work-orders invariant 63). The refusal writes nothing.
	tokenHistoryGaps, err := m.riskClaimCheckLocked(ctx, order, claim)
	if err != nil {
		return core.WorkOrder{}, RiskNotIndependentRefusal(order, err)
	}
	if !order.ExecutionStartedAt.IsZero() && order.ExecutionDeadline.IsZero() && claim.ExecutionTimeout > 0 {
		order.ExecutionDeadline = order.ExecutionStartedAt.Add(claim.ExecutionTimeout)
		m.workOrders[id] = order
		order = m.refreshWorkOrderLocked(ctx, order, now)
		if order.State == core.WorkOrderTimedOut {
			return core.WorkOrder{}, ExecutionDeadlineRefusal(OpClaim, order, fmt.Errorf("%w: %s", ErrWorkOrderTimedOut, id))
		}
	}
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	if err := m.checkClaimWorkOrderTokenLocked(m.tasks[order.TaskID].Workspace, order, claim, now); err != nil {
		return core.WorkOrder{}, err
	}
	lease := claim.Lease
	if lease <= 0 {
		lease = core.DefaultWorkOrderClaimLease
	}
	next, transitionErr := core.TransitionWorkOrder(order.State, core.WorkOrderCmdClaim)
	if transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	order.State, order.ClaimantID, order.SessionID, order.AttemptID = next, claim.ClaimantID, claim.SessionID, core.NewWorkOrderAttemptID()
	order.Agent, order.Model, order.WorkerID, order.LeaseExpiresAt, order.UpdatedAt = claim.Agent, claim.Model, "", now.Add(lease), now
	// Only a Companion claim sets the claim attribution; a claim by a person
	// clears it (component-companions; component-work-orders).
	ApplyCompanionClaimAttribution(&order, claim)
	if claim.ClientToken != "" {
		order.ClientTokenHash = tokenHash(claim.ClientToken)
	}
	// This backend has no transaction to roll back, so the record is checked
	// before the claim's first write.
	prepared, err := PrepareClaimDelivery(order, claim.Delivery)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if prepared != nil {
		if err := ValidateClaimDelivery(order.ID, order.AttemptID, prepared.ClaimDelivery); err != nil {
			return core.WorkOrder{}, err
		}
		m.claimDeliveries[memoryClaimDeliveryKey{m.tasks[order.TaskID].Workspace, order.ID, order.AttemptID}] = prepared.ClaimDelivery.Clone()
	}
	if order.ExecutionStartedAt.IsZero() {
		order.ExecutionStartedAt = now
		if claim.ExecutionTimeout > 0 {
			order.ExecutionDeadline = now.Add(claim.ExecutionTimeout)
		}
		if job, index, exists := m.findJobLocked(order.JobID); exists {
			job.StartedAt = now
			job.State = core.JobRunning
			job.ModelTier = claim.Model
			m.jobs[job.TaskID][index] = job
		}
	}
	order.Claimable = false
	m.workOrders[id] = order
	m.bindClaimWorkOrderTokensLocked(m.tasks[order.TaskID].Workspace, order, claim, now)
	claimHash := ""
	if claim.ClientToken != "" {
		claimHash = tokenHash(claim.ClientToken)
	}
	m.recordClaimIdentityLocked(ctx, order, claimHash)
	// A risk order stands beside the serial stage, so its claim leaves the
	// task state as it is (component-work-orders invariant 62).
	if task := m.tasks[order.TaskID]; task.State == core.TaskQueued && order.Stage != core.StageRisk {
		from := task.State
		state, taskErr := core.TransitionTask(from, core.TaskOrderClaim)
		if taskErr != nil {
			return core.WorkOrder{}, taskErr
		}
		task.State = state
		task.GateKind = core.GateKindFor(state, core.TaskOrderClaim)
		m.tasks[task.ID] = task
		m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: order.JobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": from, "to": state, "command": core.TaskOrderClaim})})
	}
	// An implement claim advances each attached design to its current
	// confirmed version under the claim's hold, before the session reads the
	// order, as an implement queue entry does. It reads no pending proposal
	// and moves no pin backward (DEC-185(2); feature-stops-clear-themselves).
	if order.Stage == core.StageImplement {
		m.repinTaskDesignContextLocked(ctx, order.TaskID, now)
	}
	// A successful claim clears the order's claim-failure record in the same
	// write (component-work-orders, Claim admission).
	delete(m.claimFailures, order.ID)
	m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.claimed", Payload: WorkOrderEventPayload(order)})
	// An admitted risk claim records any earlier token history it could not
	// verify on the risk order's activity (req-risk-based-review AC-12.1).
	if event, incomplete := RiskTokenHistoryIncomplete(order, tokenHistoryGaps, now); incomplete {
		m.appendEventLocked(ctx, event)
	}
	order.PreparedDelivery = prepared
	return order, nil
}

func (m *memory) RedispatchWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, queueTimeout time.Duration) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	order, ok := m.workOrders[id]
	if !ok {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", id, ErrNotFound)
	}
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRedispatch)) {
		return core.WorkOrder{}, fmt.Errorf("work-order redispatch requires a valid taskops lease")
	}
	now := time.Now().UTC()
	projected := ProjectWorkOrderAt(order, now)
	if projected.State != core.WorkOrderStale {
		return core.WorkOrder{}, core.OrderNotStale(projected)
	}
	if !projected.ExecutionStartedAt.IsZero() {
		return core.WorkOrder{}, core.OrderPreviouslyClaimed(projected)
	}
	var taskOrders []core.WorkOrder
	for _, candidate := range m.workOrders {
		if candidate.TaskID == order.TaskID {
			taskOrders = append(taskOrders, candidate)
		}
	}
	if err := WorkOrderRecoveryRefusalFor(core.RecoveryOpRedispatch, m.tasks[order.TaskID], projected, taskOrders); err != nil {
		return core.WorkOrder{}, err
	}
	if err := WorkOrderPlanRevisionRefusalFor(core.RecoveryOpRedispatch, m.tasks[order.TaskID], m.events[order.TaskID], projected.ID); err != nil {
		return core.WorkOrder{}, err
	}
	order = m.refreshWorkOrderLocked(ctx, order, now)
	if queueTimeout <= 0 {
		return core.WorkOrder{}, fmt.Errorf("work-order queue timeout must be positive")
	}
	return m.redispatchOrderLocked(ctx, order, queueTimeout, now, false, config.RecoveryPolicy{}, "")
}

func (m *memory) reviewSeatAcceptedLocked(order core.WorkOrder) bool {
	for i := len(m.events[order.TaskID]) - 1; i >= 0; i-- {
		event := m.events[order.TaskID][i]
		if event.Kind != "review.accepted" {
			continue
		}
		var payload struct {
			WorkOrderID string `json:"review_work_order_id"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && payload.WorkOrderID == order.ID {
			return true
		}
	}
	return false
}

type recoveryWaitKey struct{}

// WithRecoveryWait makes a work-order recovery add waitForTaskID as a
// dependency of the order's task in the same transaction, with the recovery's
// direction as the reason (req-bounded-automatic-recovery REQ-2;
// component-task-lifecycle rule 6).
func WithRecoveryWait(ctx context.Context, waitForTaskID string) context.Context {
	return context.WithValue(ctx, recoveryWaitKey{}, waitForTaskID)
}

// RecoveryWaitRequested reports whether the recovery names a task to wait for.
func RecoveryWaitRequested(ctx context.Context) bool {
	_, ok := ctx.Value(recoveryWaitKey{}).(string)
	return ok
}

// Stable codes of a recovery that names a task to wait for (DEC-255). The
// recover route maps each one to its status.
const (
	RecoveryWaitTaskInvalidCode     = "recovery_wait_task_invalid"
	RecoveryWaitReasonMissingCode   = "recovery_wait_reason_missing"
	RecoveryWaitForbiddenCode       = "recovery_wait_forbidden"
	RecoveryWaitOrderNotFoundCode   = "recovery_wait_order_not_found"
	RecoveryWaitTaskNotFoundCode    = "recovery_wait_task_not_found"
	RecoveryWaitStageCode           = "recovery_wait_stage"
	RecoveryWaitSelfCode            = "recovery_wait_self"
	RecoveryWaitTaskClosedCode      = "recovery_wait_task_closed"
	RecoveryWaitTargetClosedCode    = "recovery_wait_target_closed"
	RecoveryWaitCycleCode           = "recovery_wait_cycle"
	RecoveryWaitRequestConflictCode = "recovery_wait_request_conflict"
	RecoveryWaitVerificationCode    = "recovery_wait_verification"
)

// recoveryWaitMessages state what happened for each code.
var recoveryWaitMessages = map[string]string{
	RecoveryWaitTaskInvalidCode:     "The recovery request does not name a task to wait for.",
	RecoveryWaitReasonMissingCode:   "A wait for another task needs a reason.",
	RecoveryWaitForbiddenCode:       "You need recover_work and operate_gates to make a task wait for another task.",
	RecoveryWaitOrderNotFoundCode:   "Conveyor cannot find this work order.",
	RecoveryWaitTaskNotFoundCode:    "Conveyor cannot find the task that you named.",
	RecoveryWaitStageCode:           core.WaitForTaskStageMessage,
	RecoveryWaitSelfCode:            "A task cannot wait for itself.",
	RecoveryWaitTaskClosedCode:      "This task is no longer open.",
	RecoveryWaitTargetClosedCode:    "The task you named is no longer open.",
	RecoveryWaitCycleCode:           "These tasks would wait for each other.",
	RecoveryWaitRequestConflictCode: "This request ID was used for a different request.",
	RecoveryWaitVerificationCode:    "Record verification results separately from waiting for a task.",
}

// RecoveryWaitRefusal refuses a recovery that names a task to wait for. taskID
// is the order's task, or empty when the request resolved none. Neither act
// happened (req-refusal-next-step REQ-1; DEC-255).
func RecoveryWaitRefusal(code, taskID string, cause error) error {
	message := recoveryWaitMessages[code]
	if cause == nil {
		cause = errors.New(code)
	}
	return Refuse(core.NewRefusal(cause, code, message,
		"Conveyor did not recover the work order or change its dependencies.", core.StatusStep(taskID, core.RefusalOperator)))
}

// RecoveryWait is a validated request to wait for a task.
type RecoveryWait struct {
	TargetID  string
	RequestID string
	// Reason is the recovery's normalized direction.
	Reason string
	Actor  Actor
}

// PrepareRecoveryWait reads the wait a recovery carries, or nil when it
// carries none. It refuses invalid input and a caller that is not a person
// before any read. Each backend checks the person's rights again under its
// lock with RecoveryWaitRoleAllows.
func PrepareRecoveryWait(ctx context.Context, requestID, direction string) (*RecoveryWait, error) {
	target, ok := ctx.Value(recoveryWaitKey{}).(string)
	if !ok {
		return nil, nil
	}
	wait := &RecoveryWait{TargetID: strings.TrimSpace(target), RequestID: strings.TrimSpace(requestID), Reason: strings.TrimSpace(direction), Actor: ActorFromContext(ctx)}
	if wait.TargetID == "" {
		return nil, RecoveryWaitRefusal(RecoveryWaitTaskInvalidCode, "", nil)
	}
	if wait.Reason == "" {
		return nil, RecoveryWaitRefusal(RecoveryWaitReasonMissingCode, "", nil)
	}
	workspace, scoped := WorkspaceFromContext(ctx)
	if !scoped || workspace == "" || wait.Actor.Role != core.ActorUser || wait.UserID() == "" {
		return nil, RecoveryWaitRefusal(RecoveryWaitForbiddenCode, "", nil)
	}
	return wait, nil
}

// UserID is the account of the person who asked, or empty for any other actor.
func (w RecoveryWait) UserID() string {
	id, person := strings.CutPrefix(w.Actor.ID, "user:")
	if !person {
		return ""
	}
	return id
}

type recoveryWaitWithheldKey struct{}

// WithRecoveryWaitRightWithheld takes one right away from the locked role
// check of a wait. No role holds only one of the two rights, so backend
// conformance fixtures prove each half of the check with it. It is an
// in-process test hook, never a request field, and it can only refuse.
func WithRecoveryWaitRightWithheld(ctx context.Context, right core.Capability) context.Context {
	return context.WithValue(ctx, recoveryWaitWithheldKey{}, right)
}

// RecoveryWaitRoleAllows reports whether role may recover an order and change
// a task's dependencies. A wait needs both rights (component-task-lifecycle
// rule 6).
func RecoveryWaitRoleAllows(ctx context.Context, role core.WorkspaceRole) bool {
	withheld, _ := ctx.Value(recoveryWaitWithheldKey{}).(core.Capability)
	for _, right := range []core.Capability{core.CapabilityRecoverWork, core.CapabilityOperateGates} {
		if right == withheld || !core.RoleAllows(role, right) {
			return false
		}
	}
	return true
}

// Dependency is the dependency addition that the wait performs on taskID.
func (w RecoveryWait) Dependency(taskID string) DependencyAdditionRequest {
	return DependencyAdditionRequest{TaskID: taskID, DependsOnTaskID: w.TargetID, Reason: w.Reason, RequestID: w.RequestID}
}

// RecoveryWaitReceipts are the two durable receipts of one request ID: the
// order's recovery and the workspace's dependency addition.
type RecoveryWaitReceipts struct {
	Recovered bool
	Addition  *DependencyAdditionRequest
	Actor     Actor
}

// Half reports that only one of the two receipts exists.
func (r RecoveryWaitReceipts) Half() bool { return r.Recovered != (r.Addition != nil) }

// Replay reports whether the request already happened as it is asked now. Both
// receipts must exist and match the task, target, reason and actor. One
// receipt alone, or a different input, is a conflict, because the request ID
// then belongs to another act (component-task-lifecycle rule 9).
func (w RecoveryWait) Replay(taskID string, receipts RecoveryWaitReceipts) (bool, error) {
	if !receipts.Recovered && receipts.Addition == nil {
		return false, nil
	}
	if receipts.Half() || *receipts.Addition != w.Dependency(taskID) || receipts.Actor.ID != w.Actor.ID || receipts.Actor.Role != w.Actor.Role {
		return false, RecoveryWaitRefusal(RecoveryWaitRequestConflictCode, taskID, ErrTaskDependencyConflict)
	}
	return true, nil
}

// Refusal checks a fresh wait against the order and the locked states of its
// task and of the named task. An absent state is a task that this workspace
// does not have.
func (w RecoveryWait) Refusal(ctx context.Context, order core.WorkOrder, states map[string]core.TaskState) error {
	target, found := states[w.TargetID]
	switch {
	case VerificationRecoveryFromContext(ctx) != nil:
		return RecoveryWaitRefusal(RecoveryWaitVerificationCode, order.TaskID, nil)
	case core.WaitForTaskStageRefusal(order.Stage) != "":
		return RecoveryWaitRefusal(RecoveryWaitStageCode, order.TaskID, nil)
	case w.TargetID == order.TaskID:
		return RecoveryWaitRefusal(RecoveryWaitSelfCode, order.TaskID, ErrTaskDependencyConflict)
	case !found:
		return RecoveryWaitRefusal(RecoveryWaitTaskNotFoundCode, order.TaskID, ErrNotFound)
	case core.TaskTerminal(states[order.TaskID]):
		return RecoveryWaitRefusal(RecoveryWaitTaskClosedCode, order.TaskID, ErrTaskTerminal)
	case core.TaskTerminal(target):
		return RecoveryWaitRefusal(RecoveryWaitTargetClosedCode, order.TaskID, ErrTaskTerminal)
	}
	return nil
}

// RecoveryWaitDependencyRefusal states a cycle that the shared dependency add
// refused in this request's words and keeps every other error.
func RecoveryWaitDependencyRefusal(taskID string, err error) error {
	if errors.Is(err, ErrTaskDependencyCycle) {
		return RecoveryWaitRefusal(RecoveryWaitCycleCode, taskID, err)
	}
	return err
}

// RecoveredAttemptOutcome is the outcome that a person's recovery leaves on
// the order. A retry once after an identical failure keeps the failed
// outcome, so the release that repeats the failure stops the order again at
// once. The failure detail stays on every recovery. A recovery that waits for
// a task, and any other recovery, starts a new comparison
// (req-bounded-automatic-recovery REQ-2; DEC-207).
func RecoveredAttemptOutcome(ctx context.Context, order core.WorkOrder) string {
	if order.RetrySuppressed && order.RetrySuppressionReason == core.IdenticalFailureSuppressionReason && !RecoveryWaitRequested(ctx) {
		return order.LastAttemptOutcome
	}
	return ""
}

// recoverWaitingLocked adds the dependency and recovers the order as one act.
// Both run on a staged copy, so a refusal or a failure of either publishes no
// edge, receipt, event, clock change or notice. The caller holds the store
// mutex.
func (m *memory) recoverWaitingLocked(ctx context.Context, lease taskops.TaskLease, id string, wait RecoveryWait, queueTimeout time.Duration, refreeze *RecoveryRefreeze) (core.WorkOrder, error) {
	workspace, _ := WorkspaceFromContext(ctx)
	member := memoryScopedKey{workspace: workspace, id: wait.UserID()}
	if !m.workspaceMembers[member] || !RecoveryWaitRoleAllows(ctx, m.workspaceMemberRoles[member]) {
		return core.WorkOrder{}, RecoveryWaitRefusal(RecoveryWaitForbiddenCode, "", nil)
	}
	order, ok := m.workOrders[id]
	if !ok || m.tasks[order.TaskID].Workspace != workspace {
		return core.WorkOrder{}, RecoveryWaitRefusal(RecoveryWaitOrderNotFoundCode, "", ErrNotFound)
	}
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRecover)) {
		return core.WorkOrder{}, fmt.Errorf("work-order recovery requires a valid taskops lease")
	}
	now := time.Now().UTC()
	var receipts RecoveryWaitReceipts
	_, receipts.Recovered = m.recoveries[workspace+"/"+id+"/"+wait.RequestID]
	if prior, exists := m.dependencyAdditions[workspace+"\x00"+wait.RequestID]; exists {
		receipts.Addition, receipts.Actor = &prior.Request, prior.Actor
	}
	if replay, err := wait.Replay(order.TaskID, receipts); err != nil || replay {
		return ProjectWorkOrderAt(order, now), err
	}
	states := map[string]core.TaskState{}
	for _, taskID := range []string{order.TaskID, wait.TargetID} {
		if task, exists := m.tasks[taskID]; exists && task.Workspace == workspace {
			states[taskID] = task.State
		}
	}
	if err := wait.Refusal(ctx, order, states); err != nil {
		return core.WorkOrder{}, err
	}
	projected := ProjectWorkOrderAt(order, now)
	if err := m.recoveryRefusalLocked(projected); err != nil {
		return core.WorkOrder{}, err
	}
	staged := m.stageTaskCreationLocked()
	staged.recoveries, staged.dependencyAdditions = maps.Clone(m.recoveries), maps.Clone(m.dependencyAdditions)
	// The staged events reach the caller's collector only once they commit.
	stagedCtx := context.WithValue(ctx, occurrenceCollectorKey{}, (*OccurrenceCollector)(nil))
	if _, err := staged.addTaskDependencyLocked(stagedCtx, wait.Dependency(order.TaskID), wait.Actor, now); err != nil {
		return core.WorkOrder{}, RecoveryWaitDependencyRefusal(order.TaskID, err)
	}
	if err := VerificationFault(ctx, "wait_recovery"); err != nil {
		return core.WorkOrder{}, err
	}
	order = staged.refreshWorkOrderLocked(stagedCtx, staged.workOrders[id], now)
	if order.QueueBlockedAt.IsZero() {
		order.QueueBlockedAt = now
	}
	recovered, err := staged.recoverOrderLocked(stagedCtx, order, wait.RequestID, wait.Reason, queueTimeout, now, refreeze, recoveryOperator, config.RecoveryPolicy{}, nil)
	if err != nil {
		return core.WorkOrder{}, err
	}
	recovered.Claimable = false
	staged.workOrders[id] = recovered
	committed := m.nextEventID
	m.publishTaskCreationLocked(staged)
	m.recoveries, m.dependencyAdditions = staged.recoveries, staged.dependencyAdditions
	for _, event := range m.events[recovered.TaskID] {
		if event.ID > committed {
			NoteCommittedTaskEvent(ctx, event)
		}
	}
	NoteMutationCommitted(ctx)
	return recovered, nil
}

// recoveryRefusalLocked is the recover command's refusal of a projected order:
// the stage guard, the plan revision guard and the state check.
func (m *memory) recoveryRefusalLocked(projected core.WorkOrder) error {
	var taskOrders []core.WorkOrder
	for _, candidate := range m.workOrders {
		if candidate.TaskID == projected.TaskID {
			taskOrders = append(taskOrders, candidate)
		}
	}
	if err := WorkOrderRecoveryRefusal(m.tasks[projected.TaskID], projected, taskOrders); err != nil {
		return err
	}
	if err := WorkOrderPlanRevisionRefusalFor(core.RecoveryOpRecover, m.tasks[projected.TaskID], m.events[projected.TaskID], projected.ID); err != nil {
		return err
	}
	if refusal := core.WorkOrderRecoverStateRefusalError(projected); refusal != nil {
		return Refuse(refusal)
	}
	return nil
}

func (m *memory) RecoverWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id, requestID, direction string, queueTimeout time.Duration, refreeze ...*RecoveryRefreeze) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	clean, sanitationErr := SanitizeVerificationRecovery(ctx, nil)
	if sanitationErr != nil {
		return core.WorkOrder{}, sanitationErr
	}
	ctx = clean
	m.mu.Lock()
	defer m.mu.Unlock()
	var err error
	direction, err = core.NormalizeWorkOrderOperatorDirection(direction)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if strings.TrimSpace(requestID) == "" {
		return core.WorkOrder{}, RecoveryRequestIDMissing()
	}
	if queueTimeout <= 0 {
		return core.WorkOrder{}, fmt.Errorf("work-order queue timeout must be positive")
	}
	var freeze *RecoveryRefreeze
	if len(refreeze) != 0 {
		freeze = refreeze[0]
	}
	if wait, waitErr := PrepareRecoveryWait(ctx, requestID, direction); waitErr != nil {
		return core.WorkOrder{}, waitErr
	} else if wait != nil {
		return m.recoverWaitingLocked(ctx, lease, id, *wait, queueTimeout, freeze)
	}
	workspace, _ := WorkspaceFromContext(ctx)
	var verificationRows []VerificationRow
	var verificationEvents []core.Event
	key := workspace + "/" + id + "/" + requestID
	order, ok := m.workOrders[id]
	if !ok {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", id, ErrNotFound)
	}
	if workspace != "" && m.tasks[order.TaskID].Workspace != workspace {
		return core.WorkOrder{}, fmt.Errorf("work order %s: %w", id, ErrNotFound)
	}
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRecover)) {
		return core.WorkOrder{}, fmt.Errorf("work-order recovery requires a valid taskops lease")
	}
	now := time.Now().UTC()
	projected := order
	if VerificationRecoveryFromContext(ctx) != nil {
		actor := ActorFromContext(ctx)
		member := memoryScopedKey{workspace: workspace, id: strings.TrimPrefix(actor.ID, "user:")}
		if actor.Role != core.ActorUser || !m.workspaceMembers[member] || !core.RoleAllows(m.workspaceMemberRoles[member], core.CapabilityOperateGates) {
			return core.WorkOrder{}, ErrVerificationAccess
		}
		var taskOrders []core.WorkOrder
		for _, candidate := range m.workOrders {
			if candidate.TaskID == order.TaskID {
				taskOrders = append(taskOrders, candidate)
			}
		}
		if err = WorkOrderRecoveryRefusal(m.tasks[order.TaskID], projected, taskOrders); err != nil {
			return core.WorkOrder{}, err
		}
		if err = WorkOrderPlanRevisionRefusalFor(core.RecoveryOpRecover, m.tasks[order.TaskID], m.events[order.TaskID], projected.ID); err != nil {
			return core.WorkOrder{}, err
		}
		verificationRows, verificationEvents, err = PrepareVerificationRecovery(ctx, m.tasks[order.TaskID], order, m.verificationRowsLocked(workspace, order.TaskID, VerificationRecoveryTables), requestID, now)
		if err != nil {
			return core.WorkOrder{}, err
		}
		if err = VerificationFault(ctx, "recovery"); err != nil {
			return core.WorkOrder{}, err
		}
	} else {
		projected = ProjectWorkOrderAt(order, now)
	}
	if _, exists := m.recoveries[key]; exists {
		return order, nil
	}
	if err = m.recoveryRefusalLocked(projected); err != nil {
		return core.WorkOrder{}, err
	}

	if VerificationRecoveryFromContext(ctx) == nil {
		order = m.refreshWorkOrderLocked(ctx, order, now)
	}
	for _, row := range verificationRows {
		m.verificationRows[workspace+"\x00"+row.Table+"\x00"+row.ID] = row
	}
	for _, event := range verificationEvents {
		m.appendEventLocked(ctx, event)
	}
	return m.recoverOrderLocked(ctx, order, requestID, direction, queueTimeout, now, freeze, recoveryOperator, config.RecoveryPolicy{}, nil)
}

func (m *memory) repinTaskDesignContextLocked(ctx context.Context, taskID string, at time.Time) {
	task, ok := m.tasks[taskID]
	if !ok {
		return
	}
	_, pinned := ActiveTaskContextReferences(m.events[taskID])
	confirmed := make(map[string]int, len(pinned))
	for id := range pinned {
		if document, exists := m.systemDesigns[memoryScopedKey{workspace: task.Workspace, id: id}]; exists {
			confirmed[id] = document.CurrentVersion
		}
	}
	for _, design := range AdvancedTaskContextDesignPins(pinned, confirmed) {
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextDesignAdded, At: at,
			Payload: core.JSONPayload(map[string]any{"id": design.ID, "version": design.Version})})
	}
}

func (m *memory) refreshWorkOrderLocked(ctx context.Context, order core.WorkOrder, now time.Time) core.WorkOrder {
	if (order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed) &&
		!order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now) {
		next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdTimeout)
		if err != nil {
			return order
		}
		attemptID := ""
		if order.State == core.WorkOrderClaimed {
			attemptID = order.AttemptID
			order.LastAttemptID = attemptID
			clearClaimOwnership(&order)
		}
		order.State, order.Claimable = next, false
		order.LeaseExpiresAt = time.Time{}
		order.UpdatedAt = now
		m.workOrders[order.ID] = order
		if job, index, exists := m.findJobLocked(order.JobID); exists {
			job.State, job.EndedAt = core.JobFailed, order.ExecutionDeadline
			m.jobs[job.TaskID][index] = job
		}
		eventOrder := order
		eventOrder.AttemptID = attemptID
		m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.timed_out", Payload: WorkOrderEventPayload(eventOrder), At: now})
		return order
	}
	if order.State == core.WorkOrderClaimed && !order.LeaseExpiresAt.After(now) {
		next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdExpire)
		if err != nil {
			return order
		}
		attemptID := order.AttemptID
		taskRunClaim := core.IsTaskRunClaimantID(order.ClaimantID)
		reenterQueueAtLeaseExpiry(&order)
		order.LastAttemptID = attemptID
		clearActiveAttempt(&order)
		order.ClearExecutionPins()
		order.State, order.Claimable = next, taskRunClaim
		order.LastAttemptOutcome = core.WorkOrderOutcomeExpired
		order.NextRetryAt = time.Time{}
		order.RetrySuppressed = !taskRunClaim
		order.UpdatedAt = now
		m.workOrders[order.ID] = order
		if job, index, exists := m.findJobLocked(order.JobID); exists {
			job.State, job.StartedAt, job.EndedAt = core.JobPending, time.Time{}, time.Time{}
			m.jobs[job.TaskID][index] = job
		}
		m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.expired", Payload: core.JSONPayload(map[string]any{"attempt_id": attemptID, "outcome": order.LastAttemptOutcome, "release_cause": core.WorkOrderReleaseCauseLeaseLoss, "retry_suppressed": order.RetrySuppressed}), At: now})
	}
	if order.State == core.WorkOrderStale {
		// A stored stale order from the retired queue clock returns to queued
		// in its queue position with one work_order.redispatched and no
		// recovery counted (component-work-orders invariant 5).
		if _, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRedispatch); err != nil {
			return order
		}
		order = NormalizeLegacyStaleWorkOrder(order, now)
		order.UpdatedAt = now
		m.workOrders[order.ID] = order
		m.appendEventLocked(ctx, LegacyStaleNormalizedEvent(order, now))
		return order
	}
	order.Claimable = order.ClaimableAt(now)
	return order
}

func tokenHash(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }

func (m *memory) UpdateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return err
	}
	return m.updateWorkOrderCommandLocked(ctx, lease, order, commands...)
}

func (m *memory) updateWorkOrderCommandLocked(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) error {
	return m.updateWorkOrderSubmissionLocked(ctx, lease, order, SubmissionReviewSeats{}, nil, "", commands...)
}

// updateWorkOrderSubmissionLocked is the work-order update; only
// SubmitImplementationCommand passes review seats (feature-review-seat-minimum
// RS-4), and every other caller passes none.
func (m *memory) updateWorkOrderSubmissionLocked(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, seats SubmissionReviewSeats, governance *core.SubmissionGovernanceResult, notes string, commands ...core.WorkOrderCommand) error {
	current, ok := m.workOrders[order.ID]
	if !ok {
		return fmt.Errorf("work order %s: %w", order.ID, ErrNotFound)
	}
	current = m.refreshWorkOrderLocked(ctx, current, time.Now().UTC())
	if current.State == core.WorkOrderTimedOut {
		return fmt.Errorf("%w: %s", ErrWorkOrderTimedOut, order.ID)
	}
	if current.State == core.WorkOrderStale {
		return fmt.Errorf("%w: %s", ErrWorkOrderStale, order.ID)
	}
	if current.State == core.WorkOrderCancelled {
		return fmt.Errorf("%w: %s", ErrWorkOrderCancelled, order.ID)
	}
	if updateRequiresClaim(order.State, current.State) &&
		(current.State != core.WorkOrderClaimed || current.SessionID == "" || current.SessionID != order.SessionID) {
		return fmt.Errorf("work order %s is not claimed by this session", order.ID)
	}
	// A progress report, usage report, or submission is judged against the
	// order locked here, so a call admitted for a claim that was released and
	// reclaimed under the same owner and session before this lock never writes
	// the replacement claim (component-mcp-protocol v48 invariant 8).
	// A bound claim act (progress, usage) is judged in every state, the
	// submitted state included, where updateRequiresClaim is false.
	if binding, bound := ClaimBindingFromContext(ctx); bound {
		if err := ClaimBindingRefusal(ctx, binding, current); err != nil {
			return err
		}
	} else if updateRequiresClaim(order.State, current.State) {
		if err := ClaimCallerRefusal(ctx, current); err != nil {
			return err
		}
	}
	command := taskops.WorkOrderMetadataCommand
	if len(commands) == 1 {
		command = commands[0]
	} else if current.State != order.State {
		if inferred, inferredOK := InferWorkOrderUpdateCommand(current, order); inferredOK {
			command = inferred
		}
	}
	if !lease.ValidForCommand(order.TaskID, string(command)) {
		return fmt.Errorf("work-order update requires a valid taskops lease")
	}
	if current.State != order.State {
		if len(commands) == 0 {
			if inferred, ok := InferWorkOrderUpdateCommand(current, order); ok {
				commands = []core.WorkOrderCommand{inferred}
			}
		}
		if len(commands) != 1 {
			return fmt.Errorf("work order %s state change requires exactly one lifecycle command", order.ID)
		}
		to, err := core.TransitionWorkOrder(current.State, commands[0])
		if err != nil {
			return err
		}
		if to != order.State {
			return &core.ErrInvalidTransition{Space: core.WorkOrderLifecycle, From: string(current.State), Command: string(commands[0]), Allowed: core.WorkOrderTransitionAlternatives(current.State)}
		}
	}
	if order.State == core.WorkOrderCompleted {
		order.OperatorDirection = ""
	}
	if command == core.WorkOrderCmdSubmitForReview && order.Stage == core.StageImplement && order.HeadSHA != "" {
		task := m.tasks[order.TaskID]
		task.ReviewedHeadSHA = order.HeadSHA
		m.supersedeVerificationLocked(ctx, task.ID, order.HeadSHA)
		m.tasks[order.TaskID] = task
	}
	order = KeepReportedFields(command, order, current)
	// The declared review seat count has no ordinary update writer
	// (feature-review-seat-minimum RS-2); the stored value is kept, and only
	// the implementation submission writes an admitted declaration (RS-4).
	order.DeclaredReviewSeats = copySeatCount(current.DeclaredReviewSeats)
	if seats.Declared != nil {
		order.DeclaredReviewSeats = copySeatCount(seats.Declared)
	}
	order.UpdatedAt = time.Now().UTC()
	if KeepsWorkOrderUpdatedAt(command, current.State) {
		order.UpdatedAt = current.UpdatedAt
	}
	m.workOrders[order.ID] = order
	m.appendEventLocked(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", Payload: SubmissionWorkOrderEventPayload(order, seats, governance, notes)})
	if current.State != core.WorkOrderCompleted && order.State == core.WorkOrderCompleted {
		m.retireWorkOrderSiblingsLocked(ctx, order, "stage completed", order.UpdatedAt, false)
	}
	return nil
}

func updateRequiresClaim(next, current core.WorkOrderState) bool {
	if next == core.WorkOrderClaimed {
		return true
	}
	return current != next && (next == core.WorkOrderSubmitted || next == core.WorkOrderCompleted)
}

// KeepsWorkOrderUpdatedAt reports a metadata update of an order whose session
// already submitted it, which is telemetry arriving late. updated_at then
// stays the time of the last lifecycle change, because lifecycle reads order
// by it: await_review takes only a verdict recorded at or after it, and a
// review round takes the sealed context of the completed verify order updated
// last. A usage report must move neither (DEC-1; req-usage-telemetry REQ-1).
func KeepsWorkOrderUpdatedAt(command core.WorkOrderCommand, current core.WorkOrderState) bool {
	return command == taskops.WorkOrderMetadataCommand && (current == core.WorkOrderSubmitted || current == core.WorkOrderCompleted)
}

// InferWorkOrderUpdateCommand preserves the legacy whole-record update API
// while routing every actual state change through a named lifecycle command
// (component-persistence).
func InferWorkOrderUpdateCommand(current, next core.WorkOrder) (core.WorkOrderCommand, bool) {
	switch {
	case current.State == core.WorkOrderQueued && next.State == core.WorkOrderClaimed:
		return core.WorkOrderCmdClaim, true
	case current.State == core.WorkOrderClaimed && next.State == core.WorkOrderSubmitted:
		return core.WorkOrderCmdSubmitForReview, true
	case current.State == core.WorkOrderClaimed && next.State == core.WorkOrderCompleted && next.Stage == core.StageSpec:
		return core.WorkOrderCmdSubmitSpec, true
	case current.State == core.WorkOrderClaimed && next.State == core.WorkOrderCompleted && next.Stage == core.StageVerify:
		return core.WorkOrderCmdSubmitVerification, true
	case current.State == core.WorkOrderClaimed && next.State == core.WorkOrderCompleted && next.Stage == core.StageReview:
		return core.WorkOrderCmdSubmitReviewVerdict, true
	case current.State == core.WorkOrderSubmitted && next.State == core.WorkOrderCompleted:
		return core.WorkOrderCmdReviewTerminal, true
	case current.State == core.WorkOrderSubmitted && next.State == core.WorkOrderClaimed:
		return core.WorkOrderCmdReviewRevise, true
	default:
		return "", false
	}
}

func (m *memory) CreateSpecVersion(ctx context.Context, spec core.SpecVersion) (core.SpecVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.SpecVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createSpecVersionLocked(ctx, spec)
}

// createSpecVersionLocked records spec as the task's next plan version under
// m.mu. A lifecycle command that carries a plan version calls it inside its
// own critical section (taskops.Command.PlanVersion).
func (m *memory) createSpecVersionLocked(ctx context.Context, spec core.SpecVersion) (core.SpecVersion, error) {
	if _, ok := m.tasks[spec.TaskID]; !ok {
		return core.SpecVersion{}, fmt.Errorf("task %s: %w", spec.TaskID, ErrNotFound)
	}
	if err := PrepareSpecVersionOrigin(&spec); err != nil {
		return core.SpecVersion{}, err
	}
	spec.Version = len(m.specs[spec.TaskID]) + 1
	// Approval is a separate exact-version gate; callers cannot smuggle an
	// approved artifact through creation. This matches the Postgres contract.
	spec.Approved = false
	spec.ApprovedAt = time.Time{}
	if spec.CreatedAt.IsZero() {
		spec.CreatedAt = time.Now().UTC()
	}
	stored := copySpecVersion(spec)
	spec = copySpecVersion(spec)
	m.specs[spec.TaskID] = append(m.specs[spec.TaskID], stored)
	m.appendEventLocked(ctx, core.Event{TaskID: spec.TaskID, Kind: "spec.version_created", Payload: core.JSONPayload(map[string]any{"version": spec.Version, "acceptance_count": spec.AcceptanceCount})})
	return spec, nil
}

func (m *memory) GetLatestSpecVersion(_ context.Context, taskID string) (core.SpecVersion, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	versions := m.specs[taskID]
	if len(versions) == 0 {
		return core.SpecVersion{}, false, nil
	}
	return copySpecVersion(versions[len(versions)-1]), true, nil
}

func (m *memory) GetSpecVersion(ctx context.Context, taskID string, version int) (core.SpecVersion, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if selected, scoped := WorkspaceFromContext(ctx); scoped {
		task, ok := m.tasks[taskID]
		if !ok || task.Workspace != selected {
			return core.SpecVersion{}, false, nil
		}
	}
	for _, spec := range m.specs[taskID] {
		if spec.Version == version {
			return copySpecVersion(spec), true, nil
		}
	}
	return core.SpecVersion{}, false, nil
}

// GetApprovedSpecVersion returns the newest approved spec version, which is
// the one that governs: approval only ever lands on the newest
// version, so a later unapproved draft is a proposal that has materialized
// nothing and must not displace the blueprint currently in delivery.
func (m *memory) GetApprovedSpecVersion(_ context.Context, taskID string) (core.SpecVersion, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	versions := m.specs[taskID]
	for index := len(versions) - 1; index >= 0; index-- {
		if versions[index].Approved {
			return copySpecVersion(versions[index]), true, nil
		}
	}
	return core.SpecVersion{}, false, nil
}

// copySpecVersion keeps a caller from mutating a stored planned seat count or
// base commit.
func copySpecVersion(spec core.SpecVersion) core.SpecVersion {
	spec.ReviewSeats = copySeatCount(spec.ReviewSeats)
	if spec.BaseCommit != nil {
		commit := *spec.BaseCommit
		spec.BaseCommit = &commit
	}
	return spec
}

func (m *memory) ApproveSpecVersion(ctx context.Context, taskID string, version int) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.approveSpecVersionLocked(ctx, taskID, version)
}

func (m *memory) AutoApproveSpecVersionIfUnapproved(ctx context.Context, taskID string, version int, payload map[string]any) (bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return false, fmt.Errorf("task %s not found", taskID)
	}
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval {
		return false, nil
	}
	versions := m.specs[taskID]
	if len(versions) == 0 || versions[len(versions)-1].Version != version || versions[len(versions)-1].Approved {
		return false, nil
	}
	if err := m.planApprovalRiskRefusalLocked(ctx, taskID, version); err != nil {
		return false, err
	}
	if !PlanAutoApproveAllowed(task, version, m.riskRatingsLocked(ctx, task)) {
		return false, nil
	}
	now := time.Now().UTC()
	versions[len(versions)-1].Approved = true
	versions[len(versions)-1].ApprovedAt = now
	m.specs[taskID] = versions
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})})
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "plan.auto_approved", Payload: core.JSONPayload(payload)})
	m.finishSpecApprovalLocked(ctx, taskID, now)
	return true, nil
}

// approveSpecVersionLocked approves the latest plan version under m.mu.
func (m *memory) approveSpecVersionLocked(ctx context.Context, taskID string, version int) error {
	versions := m.specs[taskID]
	if len(versions) == 0 || versions[len(versions)-1].Version != version {
		return fmt.Errorf("spec version %d for task %s not found or superseded", version, taskID)
	}
	// Under enforce the approval waits for the version's open risk order and
	// changes nothing (req-risk-based-review AC-4.8; req-task-plan-state
	// AC-1.3). No plan text is read: a plan states no tier (component-risk-review invariant 8).
	if err := m.planApprovalRiskRefusalLocked(ctx, taskID, version); err != nil {
		return err
	}
	versions[len(versions)-1].Approved = true
	versions[len(versions)-1].ApprovedAt = time.Now().UTC()
	m.specs[taskID] = versions
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})})
	m.finishSpecApprovalLocked(ctx, taskID, versions[len(versions)-1].ApprovedAt)
	return nil
}

// finishSpecApprovalLocked applies what every plan approval does after its
// version is approved, under m.mu.
func (m *memory) finishSpecApprovalLocked(ctx context.Context, taskID string, at time.Time) {
	// An approval can make a risk agent rating of this version count, so a
	// tier that reaches high cancels the open risk orders in the same act
	// (req-risk-based-review AC-4.3, AC-12.3).
	if task, ok := m.tasks[taskID]; ok {
		m.cancelRiskOrdersIfHighLocked(ctx, task, at)
	}
	// A person's plan approval sets planning completed in the transaction
	// that records it (component-task-lifecycle invariant 54;
	// component-plan-state invariant 3; req-task-plan-state AC-1.3).
	if task, ok := m.tasks[taskID]; ok {
		if move := PlanStateMoveEvent(taskID, task.PlanState, core.PlanCompleted, core.PlanCausePlanApproved); move != nil {
			task.PlanState = core.PlanCompleted
			m.tasks[taskID] = task
			m.appendEventLocked(ctx, *move)
		}
	}
}

func (m *memory) firstOrderDirectionLocked(taskID, current string) string {
	for _, order := range m.workOrders {
		if order.TaskID == taskID {
			return current
		}
	}
	if direction := m.tasks[taskID].IntakeOperatorDirection; direction != "" {
		return direction
	}
	return current
}

// reviewRoundRiskHoldLocked refuses a round of head with
// ErrReviewRoundHeldByRiskOrder while an enforcing task's risk order for that
// head is open. It reads no risk order for any other task
// (component-risk-review invariant 13).
func (m *memory) reviewRoundRiskHoldLocked(ctx context.Context, task core.Task, head string) error {
	if !RiskRoundHoldApplies(task) {
		return nil
	}
	workspace, _ := WorkspaceFromContext(ctx)
	if held, ok := ReviewRoundRiskHold(task, m.taskRiskOrdersLocked(workspace, task.ID), head); ok {
		return ReviewRoundHeldError(held)
	}
	return nil
}
