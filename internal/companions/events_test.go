package companions

import (
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestEmitAdvisoryFailures proves that an enqueue failure leaves the event
// in the feed as the catch-up source and that no failure panics or blocks.
func TestEmitAdvisoryFailures(t *testing.T) {
	f := newFixture(t)
	r := newReceiver(t)
	connection := f.create(t, "Feed", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}, WebhookURL: r.server.URL})
	var lines []string
	q := &recordingQueue{fail: errors.New("queue unavailable at https://secret.example/path")}
	emitter := &Emitter{Store: f.st, Enqueue: q.enqueue, Logf: func(format string, args ...any) { lines = append(lines, format) }}
	if !emitter.Emit(f.opCtx, "alpha", store.CompanionEventInput{EventID: "gate.resolved:task-2:9", EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-2"}}) {
		t.Fatal("the event was not recorded")
	}
	page, err := f.st.ListCompanionEvents(f.opCtx, "alpha", connection.ID, "", 10)
	if err != nil || len(page.Events) != 1 || page.Events[0].EventID != "gate.resolved:task-2:9" {
		t.Fatalf("feed = %+v err=%v", page, err)
	}
	if len(lines) != 1 || strings.Contains(strings.Join(lines, "\n"), "secret.example") {
		t.Fatalf("log lines = %q", lines)
	}
	// An event the store refuses is logged and records nothing.
	if emitter.Emit(f.opCtx, "alpha", store.CompanionEventInput{EventType: "not.a.type"}) {
		t.Fatal("an invalid event was recorded")
	}
}
