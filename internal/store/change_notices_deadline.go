package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Stored deadlines and the deadline notices that announce them
// (component-persistence, Deadlines; DEC-99(4); req-quiet-idle-runtime
// AC-2.4). The deadline alarm of component-durable-queue sleeps until the
// earliest stored deadline and wakes early on a deadline notice.

// DeadlineReader reads the earliest stored deadline of the context's
// workspace.
type DeadlineReader interface {
	// NextDeadline returns the earliest deadline strictly after after, and
	// false when there is none. It writes nothing.
	NextDeadline(ctx context.Context, after time.Time) (time.Time, bool, error)
}

// WorkOrderDeadlines are the deadlines a work order's state records: the
// lease of a claimed order, the execution deadline of a queued or claimed
// order, and the automatic-recovery time of a queued, claimed, or timed-out
// order. A queued order has no queue deadline, and a stored stale order waits
// for the next fire (component-work-orders invariant 5). NextDeadline reads
// the same set in every backend.
func WorkOrderDeadlines(order core.WorkOrder) []time.Time {
	var deadlines []time.Time
	consider := func(at time.Time) {
		if !at.IsZero() {
			deadlines = append(deadlines, at)
		}
	}
	switch order.State {
	case core.WorkOrderClaimed:
		consider(order.LeaseExpiresAt)
		consider(order.ExecutionDeadline)
		consider(order.NextAutomaticRecoveryAt)
	case core.WorkOrderQueued:
		consider(order.ExecutionDeadline)
		consider(order.NextAutomaticRecoveryAt)
	case core.WorkOrderTimedOut:
		consider(order.NextAutomaticRecoveryAt)
	}
	return deadlines
}

// WorkOrderDeadline is the earliest of WorkOrderDeadlines.
func WorkOrderDeadline(order core.WorkOrder) (time.Time, bool) {
	var earliest time.Time
	for _, at := range WorkOrderDeadlines(order) {
		if earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	return earliest, !earliest.IsZero()
}

// PublicationReenqueueDeadline is a failed review or GitHub issue
// publication's next automatic re-enqueue: one recovery window after the
// last one (feature-bounded-automatic-recovery AR-5). A row never
// re-enqueued is due at once and has no stored time.
func PublicationReenqueueDeadline(failed bool, reenqueuedAt time.Time, bound int, window time.Duration) (time.Time, bool) {
	if !failed || reenqueuedAt.IsZero() || bound == 0 || window <= 0 {
		return time.Time{}, false
	}
	return reenqueuedAt.Add(window), true
}

// deadlineFields reads the deadline fields of an event payload that carries
// them without a work-order state, such as work_order.lease_renewed.
type deadlineFields struct {
	LeaseExpiresAt          *time.Time `json:"lease_expires_at"`
	QueueDeadline           *time.Time `json:"queue_deadline"`
	ExecutionDeadline       *time.Time `json:"execution_deadline"`
	NextAutomaticRecoveryAt *time.Time `json:"next_automatic_recovery_at"`
	Automatic               bool       `json:"automatic"`
}

// EventDeadlineNotice maps an inserted event to the deadline notice it
// raises. Every write that records a work-order deadline appends a
// work_order.* event in its transaction, so the event insert is the one
// place each backend raises deadline notices:
//
//   - a work_order.* event whose payload is a work order raises the order's
//     earliest deadline, or the event time when the order entered a
//     recoverable stop with no automatic-recovery time, because the next
//     order clock run schedules its recovery;
//   - a work_order.* event that carries deadline fields without a state
//     raises the earliest of them, except the next recovery time that a
//     mechanical recovery records for a reader;
//   - a review or GitHub issue publication failure, a workspace
//     configuration update, a requirement, System Design, or decision
//     confirmation, and a decision dismissal raise the event time, so the
//     alarm fires at once. A factory decision's activation or lapse counts as
//     its confirmation or dismissal. A dismissal can remove the last proposal that held
//     an answered stop (component-durable-queue rule 7);
//   - a merge.check_pending event raises the deadline its payload records
//     (req-quiet-idle-runtime AC-2.4), a failed read's included;
//   - a verification summary's failed round raises the time of its automatic
//     round. A stopped one raises none;
//   - a queued automatic fix, a report that came back after its fix, and a task
//     that closed raise the event time, so the clock files or counts the
//     automatic fix at once.
//
// The time is in-process only; a peer receives the notice without it.
func EventDeadlineNotice(workspace, kind string, payload json.RawMessage, at time.Time) (changes.Notice, bool) {
	notice := func(when time.Time) (changes.Notice, bool) {
		if when.IsZero() {
			when = time.Now().UTC()
		}
		return changes.Notice{Workspace: workspace, Kind: changes.Deadline, At: when}, true
	}
	switch kind {
	case "review.publication_failed", "github_issue.publication_failed",
		"config.updated", "requirement.version_confirmed", "system_design.version_confirmed",
		"decision.confirmed", "decision.dismissed", DecisionActivatedEvent, DecisionLapsedEvent:
		return notice(at)
	case FeedbackReportAutoFixQueuedEvent, FeedbackReportCameBackEvent:
		// The next order clock run files the queued fix, or counts the fix that
		// did not stop the error.
		return notice(at)
	case "task.state_changed":
		// A task that closed can be an automatic fix that failed.
		var moved struct {
			To core.TaskState `json:"to"`
		}
		if json.Unmarshal(payload, &moved) != nil || moved.To != core.TaskClosed {
			return changes.Notice{}, false
		}
		return notice(at)
	case "verification." + VerificationStageChunk:
		// A staged chunk's upload expires VerificationUploadLifetime after its
		// first chunk; the first chunk's event raises that time, and
		// NextDeadline returns each staging chunk's exact expiry.
		if at.IsZero() {
			at = time.Now().UTC()
		}
		return notice(at.Add(VerificationUploadLifetime))
	case VerificationDeliveryFailedEvent:
		var failed struct {
			NextAttemptAt time.Time `json:"next_attempt_at"`
		}
		if json.Unmarshal(payload, &failed) != nil || failed.NextAttemptAt.IsZero() {
			return changes.Notice{}, false
		}
		return notice(failed.NextAttemptAt)
	case EventCheckPending:
		var recorded struct {
			Deadline time.Time `json:"deadline"`
		}
		if json.Unmarshal(payload, &recorded) != nil || recorded.Deadline.IsZero() {
			return changes.Notice{}, false
		}
		return notice(recorded.Deadline)
	}
	if strings.HasPrefix(kind, "work_order.") && claimMayHaveEnded(kind, payload) {
		// A verify order that lost its claim may leave a running or pending
		// verification attempt, and an implement order that lost its claim may
		// leave evidence staging; the next fire reconciles the claim loss
		// (component-durable-queue, The deadline alarm).
		return notice(at)
	}
	if !strings.HasPrefix(kind, "work_order.") || len(payload) == 0 {
		return changes.Notice{}, false
	}
	var order core.WorkOrder
	if err := json.Unmarshal(payload, &order); err == nil && order.State != "" {
		if order.NextAutomaticRecoveryAt.IsZero() && RecoverableStop(order, at) && order.State != core.WorkOrderClaimed {
			return notice(at)
		}
		if deadline, ok := WorkOrderDeadline(order); ok {
			return notice(deadline)
		}
		return changes.Notice{}, false
	}
	var fields deadlineFields
	if err := json.Unmarshal(payload, &fields); err != nil {
		return changes.Notice{}, false
	}
	if kind == "work_order.recovered" && fields.Automatic {
		// A mechanical recovery records when the clock could act again if the
		// order stopped at once. The order runs now and has no such deadline.
		fields.NextAutomaticRecoveryAt = nil
	}
	var earliest time.Time
	// queue_deadline is inert compatibility data and raises no notice
	// (component-work-orders invariant 5).
	for _, at := range []*time.Time{fields.LeaseExpiresAt, fields.ExecutionDeadline, fields.NextAutomaticRecoveryAt} {
		if at != nil && !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
			earliest = *at
		}
	}
	if earliest.IsZero() {
		return changes.Notice{}, false
	}
	return notice(earliest)
}

// claimEndingWorkOrderKinds are the work-order events that can end a claim:
// release, expiry, cancellation, preemption, staleness, timeout,
// retirement, stall, child failure, and redispatch.
var claimEndingWorkOrderKinds = map[string]bool{
	"work_order.released": true, "work_order.expired": true, "work_order.cancelled": true,
	"work_order.preempted": true, "work_order.stale": true, "work_order.timed_out": true,
	"work_order.retired": true, "work_order.stalled": true, "work_order.child_failed": true,
	"work_order.redispatched": true,
}

// claimMayHaveEnded reports whether a work-order event may leave a
// verification attempt or evidence staging without its claim: its payload is
// a verify or implement order that has had an attempt and is no longer
// claimed, whatever the event kind, or it is a claim-ending event whose
// payload names no stage, as the verification supersession cancel does. A
// submitted implement order keeps its attempt ID and has no last one.
func claimMayHaveEnded(kind string, payload json.RawMessage) bool {
	var order struct {
		Stage         core.Stage          `json:"stage"`
		State         core.WorkOrderState `json:"state"`
		AttemptID     string              `json:"attempt_id"`
		LastAttemptID string              `json:"last_attempt_id"`
	}
	if len(payload) != 0 && json.Unmarshal(payload, &order) != nil {
		return claimEndingWorkOrderKinds[kind]
	}
	if order.Stage == "" {
		return claimEndingWorkOrderKinds[kind]
	}
	if order.State == "" || order.State == core.WorkOrderClaimed {
		return false
	}
	switch order.Stage {
	case core.StageVerify:
		return order.LastAttemptID != ""
	case core.StageImplement:
		return order.LastAttemptID != "" || order.AttemptID != ""
	}
	return false
}

// DependencyResumeDeadlineNotice is raised when a dependency unblock makes
// paused orders claimable again, which appends no event
// (component-task-lifecycle, Dependency commands).
func DependencyResumeDeadlineNotice(workspace string, at time.Time) changes.Notice {
	return changes.Notice{Workspace: workspace, Kind: changes.Deadline, At: at}
}

// raiseEventDeadlineLocked raises the deadline notice of an event the
// volatile backend appended. The caller holds the mutex.
func (m *memory) raiseEventDeadlineLocked(workspace string, event core.Event) {
	if n, ok := EventDeadlineNotice(workspace, event.Kind, event.Payload, event.At); ok {
		m.raiseLocked(n)
	}
}

// NextDeadline is the volatile backend's DeadlineReader.
func (m *memory) NextDeadline(ctx context.Context, after time.Time) (time.Time, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	selected, _ := WorkspaceFromContext(ctx)
	var earliest time.Time
	consider := func(at time.Time, ok bool) {
		if ok && at.After(after) && (earliest.IsZero() || at.Before(earliest)) {
			earliest = at
		}
	}
	inWorkspace := func(taskID string) (core.Task, bool) {
		task, ok := m.tasks[taskID]
		return task, ok && (selected == "" || task.Workspace == selected)
	}
	for taskID := range m.tasks {
		// A deadline on a task at another state or behind the merge gate is one
		// a fire couldn't apply (component-durable-queue invariants 30, 34).
		if task, ok := inWorkspace(taskID); ok && task.State == core.TaskApproved && !task.MergeApproval && task.CheckStatusDeadline != nil {
			consider(*task.CheckStatusDeadline, true)
		}
	}
	for _, order := range m.workOrders {
		if _, ok := inWorkspace(order.TaskID); ok {
			for _, at := range WorkOrderDeadlines(order) {
				consider(at, true)
			}
		}
	}
	for taskID, lifecycle := range m.github {
		if task, ok := inWorkspace(taskID); ok {
			policy, _ := m.recoveryPolicyLocked(task.Workspace)
			consider(PublicationReenqueueDeadline(lifecycle.State == core.GitHubPublicationFailed, lifecycle.AutomaticReenqueueAt, policy.AutomaticRecoveries, policy.Window))
		}
	}
	for _, publication := range m.publications {
		if task, ok := inWorkspace(publication.TaskID); ok {
			policy, _ := m.recoveryPolicyLocked(task.Workspace)
			consider(PublicationReenqueueDeadline(publication.State == core.ReviewPublicationFailed, publication.AutomaticReenqueueAt, policy.AutomaticRecoveries, policy.Window))
		}
	}
	for _, delivery := range m.verificationDeliveries {
		if (selected != "" && delivery.WorkspaceID != selected) || delivery.State != "failed" || delivery.NextAttemptAt == nil {
			continue
		}
		consider(*delivery.NextAttemptAt, true)
	}
	for _, row := range m.verificationRows {
		if row.Table != "verification_upload_chunks" || row.State != "staging" || row.ExpiresAt == nil {
			continue
		}
		if _, ok := inWorkspace(row.TaskID); ok {
			consider(*row.ExpiresAt, true)
		}
	}
	for key, upload := range m.implementerUploads {
		if selected == "" || key.workspace == selected {
			consider(upload.expiresAt, true)
		}
	}
	return earliest, !earliest.IsZero(), nil
}
