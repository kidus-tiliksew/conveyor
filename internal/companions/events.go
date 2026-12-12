// Package companions is the Companion connection service: the operator and
// companion REST operations over store.CompanionStore, bearer token
// authentication, the IDs-only wakeup event emitter, the signed
// companion_webhook_delivery job, and the post-commit hooks that record
// work_order.claimable and gate.resolved (component-companions v2;
// req-companion-connections REQ-1 to REQ-4; DEC-165; DEC-166). It depends on
// store, core, and queue, never on dispatch.
package companions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// EventActor is the system actor that records Companion wakeup events: the
// store requires a complete actor on every append.
const EventActor = "companion-events"

// Enqueuer appends one durable job. The daemon binds it to logqueue.Enqueue
// on the store's event log; tests record the calls.
type Enqueuer func(ctx context.Context, workspaceID string, args queue.CompanionWebhookDeliveryArgs) error

// LogEnqueuer binds an Enqueuer to the durable event log.
func LogEnqueuer(eventLog eventlog.Store, now func() time.Time) Enqueuer {
	return func(ctx context.Context, workspaceID string, args queue.CompanionWebhookDeliveryArgs) error {
		_, err := logqueue.Enqueue(ctx, eventLog, workspaceID, args.Kind(), args.UniqueKey(), args, queue.CompanionWebhookMaxAttempts, now().UTC())
		return err
	}
}

// Emitter records Companion wakeup events and enqueues one signed delivery
// job per subscribed connection with a webhook URL. Every step is advisory:
// it runs after the triggering write committed, and a failure goes to a
// redacted log line with workspace, event, and companion IDs and never
// changes the committed write. The persisted feed is the catch-up source
// when an enqueue alone fails (component-companions invariant 8). No
// periodic scan repairs a failed event write.
type Emitter struct {
	Store   store.CompanionStore
	Enqueue Enqueuer
	Now     func() time.Time
	Logf    func(string, ...any)
}

func (e *Emitter) now() time.Time {
	if e != nil && e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Emitter) logf(format string, args ...any) {
	if e != nil && e.Logf != nil {
		e.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// WireEvent is the E schema that the feed returns and every webhook body
// carries: identifiers and routing metadata only (component-companions
// invariant 7).
type WireEvent struct {
	EventID     string                      `json:"event_id"`
	Seq         int64                       `json:"seq"`
	EventType   string                      `json:"event_type"`
	WorkspaceID string                      `json:"workspace_id"`
	OccurredAt  string                      `json:"occurred_at"`
	Payload     store.CompanionEventPayload `json:"payload"`
}

// WireEventOf converts a stored event to the E schema with an RFC3339 UTC
// timestamp.
func WireEventOf(event store.CompanionEvent) WireEvent {
	payload := event.Payload
	return WireEvent{EventID: event.EventID, Seq: event.Seq, EventType: event.EventType, WorkspaceID: event.WorkspaceID, OccurredAt: event.OccurredAt.UTC().Format(time.RFC3339Nano), Payload: payload}
}

// AdvisoryBudget bounds the post-commit work of one emission: the reads,
// the event append, and the enqueues. It is independent of the triggering
// request's cancellation.
const AdvisoryBudget = 30 * time.Second

// AdvisoryContext detaches ctx from its caller's cancellation and bounds it
// by AdvisoryBudget.
func AdvisoryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), AdvisoryBudget)
}

// Emit records one wakeup event and enqueues its deliveries. A repeated
// EventID is the same source occurrence: the store returns the stored event,
// and Emit enqueues nothing again. It reports whether it recorded a new
// event; callers use the result only in tests.
func (e *Emitter) Emit(ctx context.Context, workspaceID string, input store.CompanionEventInput) bool {
	if e == nil || e.Store == nil || workspaceID == "" {
		return false
	}
	ctx, cancel := AdvisoryContext(ctx)
	defer cancel()
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor(EventActor)), workspaceID)
	at := store.CompanionTime(e.now())
	input.OccurredAt = at
	event, err := e.Store.AppendCompanionEvent(ctx, workspaceID, input)
	if err != nil {
		e.logf("companion event not recorded: workspace=%s event_id=%s event_type=%s error_class=%s", workspaceID, input.EventID, input.EventType, errorClass(err))
		return false
	}
	if !event.OccurredAt.Equal(at) {
		// The store returned an event an earlier emission recorded.
		return false
	}
	e.deliver(ctx, workspaceID, event)
	return true
}

// deliver enqueues one signed job per webhook target of the event.
func (e *Emitter) deliver(ctx context.Context, workspaceID string, event store.CompanionEvent) {
	if e.Enqueue == nil {
		return
	}
	targets, err := e.Store.ListCompanionWebhookTargets(ctx, workspaceID, event.EventType)
	if err != nil {
		e.logf("companion webhook targets not read: workspace=%s event_id=%s error_class=%s", workspaceID, event.EventID, errorClass(err))
		return
	}
	body, err := json.Marshal(WireEventOf(event))
	if err != nil {
		e.logf("companion webhook body not built: workspace=%s event_id=%s", workspaceID, event.EventID)
		return
	}
	timestamp := e.now().Format(time.RFC3339)
	for _, target := range targets {
		secret, err := e.Store.GetCompanionWebhookSecretForUse(ctx, workspaceID, target.ID)
		if err != nil {
			e.logf("companion webhook not enqueued: workspace=%s event_id=%s companion_id=%s error_class=%s", workspaceID, event.EventID, target.ID, errorClass(err))
			continue
		}
		args := queue.CompanionWebhookDeliveryArgs{
			WorkspaceID: workspaceID, CompanionID: target.ID, DeliveryID: DeliveryID(event.EventID, target.ID),
			EventID: event.EventID, EventType: event.EventType, Timestamp: timestamp,
			Signature: Signature(secret, timestamp, body), Body: body,
		}
		if err := e.Enqueue(ctx, workspaceID, args); err != nil {
			e.logf("companion webhook not enqueued: workspace=%s event_id=%s companion_id=%s error_class=%s", workspaceID, event.EventID, target.ID, errorClass(err))
		}
	}
}

// DeliveryID is the stable delivery ID of one event for one connection, so
// a receiver can deduplicate retries and a repeated enqueue collapses into
// the active job.
func DeliveryID(eventID, companionID string) string {
	sum := sha256.Sum256([]byte(eventID + "\x00" + companionID))
	return "dlv_" + hex.EncodeToString(sum[:16])
}

// Signature is sha256=<lowercase hex HMAC-SHA256> keyed with the signing
// secret over the timestamp, one '.' byte, and the body bytes
// (component-companions, Public surfaces).
func Signature(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte{'.'})
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// errorClass names the class of a failure for a log line without its text,
// which can hold a URL, an address, or a backend message.
func errorClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, store.ErrCompanionUnauthorized):
		return "unauthorized"
	case errors.Is(err, store.ErrCompanionSigningKeyUnavailable):
		return "signing_key_unavailable"
	case errors.Is(err, store.ErrCompanionValidation):
		return "validation"
	case errors.Is(err, store.ErrNotFound):
		return "not_found"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	}
	return fmt.Sprintf("%T", err)
}
