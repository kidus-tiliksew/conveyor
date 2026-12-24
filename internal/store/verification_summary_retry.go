package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Task events of a verification summary's delivery. Each is written in the
// transaction that changes the delivery row, so a page that caches its answer
// by task events notices every stop and every end of a stop.
const (
	// VerificationDeliveryPlannedEvent records a new summary to deliver, which
	// replaces the pull request's earlier one.
	VerificationDeliveryPlannedEvent = "verification.delivery_planned"
	// VerificationDeliveryFailedEvent records the end of a round of attempts.
	// With next_attempt_at Conveyor starts one more round then. Without it the
	// delivery stopped, and only a person starts another round.
	VerificationDeliveryFailedEvent = "verification.delivery_failed"
	// VerificationDeliveryRetryEvent records a new round, automatic or by a
	// person.
	VerificationDeliveryRetryEvent = "verification.delivery_retry"
	// VerificationDeliveryPublishedEvent records a summary that the read-back
	// confirmed on the pull request.
	VerificationDeliveryPublishedEvent = "verification.delivery_published"
)

// VerificationDeliveryRule is what decides whether a failed delivery gets its
// automatic round: the workspace's recovery policy and the task's state.
type VerificationDeliveryRule struct {
	Policy    config.RecoveryPolicy
	TaskState core.TaskState
}

// AutomaticRoundDue reports whether the delivery may use its one automatic
// round of the recovery window at now.
func (r VerificationDeliveryRule) AutomaticRoundDue(d core.VerificationDelivery, now time.Time) bool {
	return AutomaticPublicationDue(r.Policy, r.TaskState, d.State == "failed", d.AutomaticReenqueueAt, now)
}

// automaticRounds is how many automatic rounds the delivery used in the recovery
// window that is open at now: one, or none when it never had one or its window
// ended.
func (r VerificationDeliveryRule) automaticRounds(d core.VerificationDelivery, now time.Time) int {
	if d.AutomaticReenqueueAt.IsZero() || r.Policy.Window <= 0 || !d.AutomaticReenqueueAt.After(now.Add(-r.Policy.Window)) {
		return 0
	}
	return 1
}

// VerificationDeliverySnapshotCurrent reports whether latest is still the row a
// delivery job last saw. The total attempt count tells two attempts of one
// generation apart, so a job the queue already replaced cannot save over its
// successor.
func VerificationDeliverySnapshotCurrent(seen, latest core.VerificationDelivery) bool {
	return latest.ID == seen.ID && latest.Generation == seen.Generation && latest.State == seen.State && latest.Attempts == seen.Attempts
}

// VerificationDeliverySaveRecords reports whether a delivery job's save writes a
// task event. A backend locks the task's row before the pull request's lock for
// these saves, because the event updates that row and an evidence write takes
// the two in that order.
func VerificationDeliverySaveRecords(command string) bool {
	return command == "fail" || command == "publish"
}

// SaveVerificationDelivery applies one save of a delivery job to the row it
// last saw. A failed round keeps the retry time the job proposes only when the
// rule allows the automatic round now, so no retry time is left behind that
// nothing would act on. The event is nil for a save that records none.
func SaveVerificationDelivery(seen core.VerificationDelivery, command string, next core.VerificationDelivery, rule func() (VerificationDeliveryRule, error), now time.Time) (core.VerificationDelivery, *core.Event, error) {
	updated, err := AdvanceVerificationDelivery(seen, command, next, now)
	if err != nil {
		return seen, nil, err
	}
	switch command {
	case "publish":
		event := verificationDeliveryEvent(VerificationDeliveryPublishedEvent, updated, now)
		return updated, &event, nil
	case "fail":
		if updated.ErrorClass == "head_mismatch" {
			updated.NextAttemptAt = nil
			return updated, nil, nil
		}
		allowed, err := rule()
		if err != nil {
			return seen, nil, err
		}
		if !allowed.AutomaticRoundDue(updated, now) {
			updated.NextAttemptAt = nil
		}
		event := verificationDeliveryFailedEvent(updated, allowed, now)
		return updated, &event, nil
	}
	return updated, nil, nil
}

type verificationDeliveryEventPayload struct {
	DeliveryID        string `json:"delivery_id"`
	PRKey             string `json:"pr_key"`
	Repository        string `json:"repository"`
	PullRequestNumber int    `json:"pull_request_number"`
	Generation        int    `json:"generation"`
	ErrorClass        string `json:"error_class,omitempty"`
	// AppPermission and WorkspaceID are set on a failed round that ended for
	// missing App access. With Repository they are what a reader of the ledger
	// needs to state the failure as the row does.
	AppPermission bool   `json:"app_permission,omitempty"`
	WorkspaceID   string `json:"workspace_id,omitempty"`
	// AutomaticRounds is how many automatic rounds the open recovery window
	// had when the round failed: none or one.
	AutomaticRounds int        `json:"automatic_rounds"`
	NextAttemptAt   *time.Time `json:"next_attempt_at,omitempty"`
	Automatic       *bool      `json:"automatic,omitempty"`
	RequestID       string     `json:"request_id,omitempty"`
	WindowStartedAt *time.Time `json:"window_started_at,omitempty"`
}

func verificationDeliveryPayload(d core.VerificationDelivery) verificationDeliveryEventPayload {
	return verificationDeliveryEventPayload{DeliveryID: d.ID, PRKey: VerificationDeliveryKey(d.Repository, d.PullRequestNumber), Repository: d.Repository, PullRequestNumber: d.PullRequestNumber, Generation: d.Generation, ErrorClass: d.ErrorClass, NextAttemptAt: d.NextAttemptAt}
}

func verificationDeliveryEvent(kind string, d core.VerificationDelivery, now time.Time) core.Event {
	return core.Event{TaskID: d.TaskID, Kind: kind, At: now, Payload: core.JSONPayload(verificationDeliveryPayload(d))}
}

func verificationDeliveryFailedEvent(d core.VerificationDelivery, rule VerificationDeliveryRule, now time.Time) core.Event {
	payload := verificationDeliveryPayload(d)
	payload.AutomaticRounds = rule.automaticRounds(d, now)
	if d.AppPermission {
		payload.AppPermission, payload.WorkspaceID = true, d.WorkspaceID
	}
	return core.Event{TaskID: d.TaskID, Kind: VerificationDeliveryFailedEvent, At: now, Payload: core.JSONPayload(payload)}
}

// VerificationDeliveryPlannedEvents returns one event for each new summary that
// planning left to deliver.
func VerificationDeliveryPlannedEvents(updates []core.VerificationDelivery) []core.Event {
	var events []core.Event
	for _, d := range updates {
		if d.State == "pending" {
			events = append(events, verificationDeliveryEvent(VerificationDeliveryPlannedEvent, d, d.UpdatedAt))
		}
	}
	return events
}

// verificationDeliveryReconcileEvent is the event of a row change the reconcile
// pass made: an automatic round or a stop. A superseded row and a dropped retry
// time of a moved head record none.
func verificationDeliveryReconcileEvent(read, next core.VerificationDelivery, rule VerificationDeliveryRule, now time.Time) *core.Event {
	switch {
	case read.State == "failed" && next.State == "pending":
		payload := verificationDeliveryPayload(next)
		automatic, window := true, next.AutomaticReenqueueAt
		payload.Automatic, payload.WindowStartedAt, payload.AutomaticRounds = &automatic, &window, 1
		payload.RequestID = "auto-publication/verification/" + next.ID + "/" + strconv.FormatInt(window.UnixMicro(), 10)
		return &core.Event{TaskID: next.TaskID, Kind: VerificationDeliveryRetryEvent, At: now, Payload: core.JSONPayload(payload)}
	case next.State == "failed" && next.ErrorClass != "head_mismatch":
		event := verificationDeliveryFailedEvent(next, rule, now)
		return &event
	}
	return nil
}

// Refusal codes of a person's retry.
const (
	VerificationDeliveryNotFailedCode = "verification_delivery_not_failed"
	VerificationDeliveryBusyCode      = "verification_delivery_busy"
)

var errVerificationDeliveryNotFailed = errors.New("no current verification delivery failed")

// VerificationDeliveryNotFailed refuses a retry of a task that has no failed
// summary.
func VerificationDeliveryNotFailed(taskID string) error {
	return core.NewRefusal(errVerificationDeliveryNotFailed, VerificationDeliveryNotFailedCode,
		"No current verification summary failed.", "Conveyor changed nothing.", TaskStatusStep(taskID))
}

// VerificationDeliveryRetryBusy refuses a retry while the queue still finishes
// the job of the round that failed.
func VerificationDeliveryRetryBusy(taskID string) error {
	step := TaskStatusStep(taskID)
	step.Text = "Wait for it to finish, then read the task status."
	return core.NewRefusal(ErrVerificationDeliveryBusy, VerificationDeliveryBusyCode,
		"Conveyor is finishing a summary job.", "Conveyor changed nothing.", step)
}

// RetryVerificationDeliveries runs a person's retry of the task's failed
// summaries as a task operation.
func RetryVerificationDeliveries(ctx context.Context, st Store, taskID, requestID string) ([]string, error) {
	deliveries, ok := st.(VerificationDeliveryStore)
	if !ok {
		return nil, ErrVerificationInvalid
	}
	return taskops.ExecuteWorkOrder(ctx, st, taskID, PublicationRetryCommand, func(lease taskops.TaskLease) ([]string, error) {
		return deliveries.RetryVerificationDeliveriesCommand(ctx, lease, taskID, requestID)
	})
}

// ValidateVerificationDeliveryRetry checks what every backend needs before it
// reads anything: a signed-in person, a workspace, the task's lease and a
// request ID.
func ValidateVerificationDeliveryRetry(ctx context.Context, lease taskops.TaskLease, taskID, requestID string) error {
	actor, err := RequireActor(ctx)
	if err != nil {
		return err
	}
	if ws, ok := WorkspaceFromContext(ctx); !ok || ws == "" {
		return ErrWorkspaceRequired
	}
	if !lease.ValidForCommand(taskID, string(PublicationRetryCommand)) {
		return fmt.Errorf("verification delivery retry requires a valid taskops lease")
	}
	if actor.Role != core.ActorHuman {
		return fmt.Errorf("verification delivery retry requires a person")
	}
	if strings.TrimSpace(requestID) == "" {
		return fmt.Errorf("verification delivery retry requires a request ID")
	}
	return nil
}

// VerificationDeliveryRetryReceipt returns the delivery IDs that person's
// request already retried, in pull-request order. The audit events are the
// receipt, so a repeated request gets the first answer even after the retried
// round failed again.
func VerificationDeliveryRetryReceipt(events []core.Event, actorID, requestID string) ([]string, bool) {
	type retried struct{ key, id string }
	var found []retried
	for _, event := range events {
		if event.Kind != VerificationDeliveryRetryEvent || event.ActorID != actorID {
			continue
		}
		var payload verificationDeliveryEventPayload
		if json.Unmarshal(event.Payload, &payload) != nil || payload.Automatic == nil || *payload.Automatic || payload.RequestID != requestID {
			continue
		}
		found = append(found, retried{payload.PRKey, payload.DeliveryID})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].key < found[j].key })
	ids := make([]string, len(found))
	for i, f := range found {
		ids[i] = f.id
	}
	return ids, len(ids) > 0
}

// PersonVerificationDeliveryRetry starts a new round of one failed delivery for
// the person who asked. It clears the automatic round's stamp, so the new round
// has its own window. The event names the signed-in caller through the context.
func PersonVerificationDeliveryRetry(d core.VerificationDelivery, requestID string, now time.Time) (core.VerificationDelivery, core.Event, error) {
	updated, err := AdvanceVerificationDelivery(d, "retry", d, now)
	if err != nil {
		return d, core.Event{}, err
	}
	updated.AutomaticReenqueueAt = time.Time{}
	payload := verificationDeliveryPayload(updated)
	automatic := false
	payload.Automatic, payload.RequestID = &automatic, requestID
	return updated, core.Event{TaskID: updated.TaskID, Kind: VerificationDeliveryRetryEvent, At: now, Payload: core.JSONPayload(payload)}, nil
}

// RetryVerificationDeliveriesCommand is the volatile backend's retry. The mutex
// is the task operation and every pull request lock at once. Nothing here can
// roll back, so every stream and every write is checked before the first job is
// added, and only a holder of this mutex starts a delivery job.
func (m *volatileMemory) RetryVerificationDeliveriesCommand(ctx context.Context, lease taskops.TaskLease, taskID, requestID string) ([]string, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, err
	}
	if err := ValidateVerificationDeliveryRetry(ctx, lease, taskID, requestID); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ws, _ := WorkspaceFromContext(ctx)
	task, ok := m.tasks[taskID]
	if !ok || task.Workspace != ws {
		return nil, fmt.Errorf("%w: task %s not found", ErrNotFound, taskID)
	}
	if ids, replayed := VerificationDeliveryRetryReceipt(m.events[taskID], ActorFromContext(ctx).ID, requestID); replayed {
		return ids, nil
	}
	byKey := map[string][]core.VerificationDelivery{}
	for _, d := range m.verificationDeliveries {
		if d.WorkspaceID == ws && d.TaskID == taskID {
			key := VerificationDeliveryKey(d.Repository, d.PullRequestNumber)
			byKey[key] = append(byKey[key], d)
		}
	}
	now := VerificationDeliveryNow(ctx)
	var updates []core.VerificationDelivery
	var events []core.Event
	for _, key := range sortedVerificationDeliveryKeys(byKey) {
		latest, found := VerificationDeliveryLatest(byKey[key])
		if !found || latest.State != "failed" {
			continue
		}
		updated, event, err := PersonVerificationDeliveryRetry(latest, requestID, now)
		if err != nil {
			return nil, err
		}
		a := VerificationDeliveryArgs(updated)
		unfinished, err := logqueue.StreamUnfinished(ctx, m.log, ws, logqueue.StreamFor(a.Kind(), a.UniqueKey()))
		if err != nil {
			return nil, err
		}
		if unfinished {
			return nil, VerificationDeliveryRetryBusy(taskID)
		}
		updates, events = append(updates, updated), append(events, event)
	}
	if len(updates) == 0 {
		return nil, VerificationDeliveryNotFailed(taskID)
	}
	ids := make([]string, 0, len(updates))
	for _, d := range updates {
		a := VerificationDeliveryArgs(d)
		inserted, err := logqueue.Enqueue(ctx, m.log, ws, a.Kind(), a.UniqueKey(), a, 5, now)
		if err != nil {
			return nil, err
		}
		if !inserted {
			return nil, VerificationDeliveryRetryBusy(taskID)
		}
		ids = append(ids, d.ID)
	}
	m.putDeliveriesLocked(updates)
	for _, event := range events {
		m.appendEventLocked(ctx, event)
	}
	return ids, nil
}

func sortedVerificationDeliveryKeys(byKey map[string][]core.VerificationDelivery) []string {
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
