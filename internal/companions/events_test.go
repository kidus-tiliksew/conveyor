package companions

import (
	"errors"
	"fmt"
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
	emitter := &Emitter{Store: f.st, Enqueue: q.enqueue, Logf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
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

// TestEmitReadFailuresEnqueueNothing injects a backend error into each read
// and write the emitter makes after the triggering commit: the event append,
// the webhook target read, and the signing secret read. Each failure is
// logged, enqueues nothing for the failed step, and leaves no partial job.
func TestEmitReadFailuresEnqueueNothing(t *testing.T) {
	f := newFixture(t)
	f.create(t, "Targets", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}, WebhookURL: "https://hooks.example.test/t"})
	for index, fail := range []string{"append", "targets", "secret"} {
		q := &recordingQueue{}
		var lines []string
		emitter := &Emitter{Store: &failingStore{CompanionStore: f.st, fail: fail}, Enqueue: q.enqueue, Logf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
		recorded := emitter.Emit(f.opCtx, "alpha", store.CompanionEventInput{EventID: "gate.resolved:task-f:" + strings.Repeat("9", index+1), EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-f"}})
		if len(q.all()) != 0 || len(lines) == 0 {
			t.Fatalf("%s failure enqueued %d jobs and logged %d lines", fail, len(q.all()), len(lines))
		}
		if fail == "append" && recorded {
			t.Fatal("a failed append reported a recorded event")
		}
		if strings.Contains(strings.Join(lines, "\n"), errBackend.Error()) {
			t.Fatalf("%s failure logged the error text: %q", fail, lines)
		}
	}
}
