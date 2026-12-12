package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

var allCompanionEventTypes = store.CompanionEventTypes()

func runCompanionConcurrentEventAppendAndRead(t *testing.T, f companionFixture) {
	st := f.Backend
	reader := f.create(t, "Reader", store.CompanionConnectionInput{SubscribedEventTypes: allCompanionEventTypes})
	const writers, perWriter = 4, 12
	total := writers * perWriter
	var wg sync.WaitGroup
	errs := make(chan error, total+1)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWriter {
				eventType := allCompanionEventTypes[(w+i)%len(allCompanionEventTypes)]
				if _, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventType: eventType, Payload: store.CompanionEventPayload{TaskID: fmt.Sprintf("task-%d-%d", w, i)}}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	// A concurrent reader follows the feed. Every page continues the
	// previous one with the next cursor, so a lower cursor never appears after
	// a higher one (req-companion-connections AC-4.3).
	done := make(chan struct{})
	seen := 0
	var last int64
	go func() {
		defer close(done)
		cursor := ""
		deadline := time.Now().Add(time.Minute)
		for seen < total && time.Now().Before(deadline) {
			page, err := st.ListCompanionEvents(f.Context, f.Workspace, reader.ID, cursor, 7)
			if err != nil {
				errs <- err
				return
			}
			for _, event := range page.Events {
				if event.Seq != last+1 {
					errs <- fmt.Errorf("the feed returned cursor %d after %d", event.Seq, last)
					return
				}
				last = event.Seq
				seen++
			}
			cursor = page.NextCursor
		}
	}()
	wg.Wait()
	<-done
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if seen != total || last != int64(total) {
		t.Fatalf("the reader saw %d events up to cursor %d, want %d", seen, last, total)
	}
	page, err := st.ListCompanionEvents(f.Context, f.Workspace, reader.ID, "", store.CompanionEventMaxLimit)
	requireOK(t, err)
	tasks := map[string]bool{}
	for i, event := range page.Events {
		if event.Seq != int64(i+1) || event.WorkspaceID != f.Workspace || event.EventID == "" || tasks[event.Payload.TaskID] {
			t.Fatalf("event %d = %+v", i, event)
		}
		tasks[event.Payload.TaskID] = true
	}
	if len(page.Events) != total || page.NextCursor != strconv.Itoa(total) {
		t.Fatalf("the full page holds %d events, next %q", len(page.Events), page.NextCursor)
	}
	// A repeated event_id returns the stored event and allocates nothing.
	first, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventID: "evt_retry", EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-retry"}})
	requireOK(t, err)
	retried, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventID: "evt_retry", EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-retry"}})
	requireOK(t, err)
	if first.Seq != int64(total+1) || retried.Seq != first.Seq || retried.EventID != "evt_retry" || retried.Payload.TaskID != "task-retry" {
		t.Fatalf("first = %+v, retried = %+v", first, retried)
	}
	next, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventType: store.CompanionEventGateResolved})
	requireOK(t, err)
	if next.Seq != first.Seq+1 {
		t.Fatalf("the event after a retry took cursor %d, want %d", next.Seq, first.Seq+1)
	}
	// Each workspace counts its own cursor.
	other := f.otherWorkspace(t, "events")
	otherEvent, err := st.AppendCompanionEvent(f.ctx, other, store.CompanionEventInput{EventID: "evt_retry", EventType: store.CompanionEventGateResolved})
	requireOK(t, err)
	if otherEvent.Seq != 1 || otherEvent.WorkspaceID != other {
		t.Fatalf("another workspace's first event = %+v", otherEvent)
	}
	if _, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventType: "task.created"}); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("an unknown event type err=%v", err)
	}
	// An append, like every mutation, needs a complete actor.
	if _, err := st.AppendCompanionEvent(store.WithWorkspace(context.Background(), f.Workspace), f.Workspace, store.CompanionEventInput{EventType: store.CompanionEventGateResolved}); !errors.Is(err, store.ErrMissingActor) {
		t.Fatalf("an actorless append err=%v", err)
	}
}

func runCompanionCursorFilteringAndBounds(t *testing.T, f companionFixture) {
	st := f.Backend
	gates := f.create(t, "Gates", store.CompanionConnectionInput{SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	silent := f.create(t, "Silent", store.CompanionConnectionInput{})
	// An empty feed starts at cursor 0 and refuses any later cursor.
	page, err := st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, "", 0)
	requireOK(t, err)
	if len(page.Events) != 0 || page.NextCursor != "0" {
		t.Fatalf("an empty feed = %+v", page)
	}
	if _, err := st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, "1", 0); !errors.Is(err, store.ErrCompanionInvalidCursor) {
		t.Fatalf("a future cursor on an empty feed err=%v", err)
	}
	occurred := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	var gateSeqs []int64
	for i := range 6 {
		eventType := store.CompanionEventForumThreadCreated
		payload := store.CompanionEventPayload{SubforumID: "sub-1", ThreadID: fmt.Sprintf("thread-%d", i), MentionedHandles: []string{"reviewer"}, ActorType: "user"}
		if i%2 == 1 {
			eventType = store.CompanionEventGateResolved
			payload = store.CompanionEventPayload{TaskID: fmt.Sprintf("task-%d", i), WorkOrderID: fmt.Sprintf("task-%d-implement-1", i), Stage: "implement", ActorType: "user"}
		}
		event, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventType: eventType, OccurredAt: occurred, Payload: payload})
		requireOK(t, err)
		if eventType == store.CompanionEventGateResolved {
			gateSeqs = append(gateSeqs, event.Seq)
		}
	}
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, "", 0)
	requireOK(t, err)
	if len(page.Events) != 3 || page.NextCursor != strconv.FormatInt(gateSeqs[2], 10) {
		t.Fatalf("the filtered feed = %+v", page)
	}
	for i, event := range page.Events {
		if event.Seq != gateSeqs[i] || event.EventType != store.CompanionEventGateResolved || !event.OccurredAt.Equal(occurred) || event.Payload.Stage != "implement" || event.Payload.WorkOrderID == "" {
			t.Fatalf("filtered event %d = %+v", i, event)
		}
		raw, err := json.Marshal(event)
		requireOK(t, err)
		var keys map[string]json.RawMessage
		requireOK(t, json.Unmarshal(raw, &keys))
		for key := range keys {
			switch key {
			case "event_id", "seq", "event_type", "workspace_id", "occurred_at", "payload":
			default:
				t.Fatalf("an event serializes key %q", key)
			}
		}
	}
	// Strictly after the cursor.
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, strconv.FormatInt(gateSeqs[0], 10), 0)
	requireOK(t, err)
	if len(page.Events) != 2 || page.Events[0].Seq != gateSeqs[1] {
		t.Fatalf("the page after %d = %+v", gateSeqs[0], page)
	}
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, strconv.FormatInt(gateSeqs[0], 10), 1)
	requireOK(t, err)
	if len(page.Events) != 1 || page.NextCursor != strconv.FormatInt(gateSeqs[1], 10) {
		t.Fatalf("a one-event page = %+v", page)
	}
	// At the high-water mark the page is empty and the cursor stays.
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, "6", 0)
	requireOK(t, err)
	if len(page.Events) != 0 || page.NextCursor != "6" {
		t.Fatalf("the page at the high-water mark = %+v", page)
	}
	for _, bad := range []string{"7", "-1", "abc", "01", "1.5", "99999999999999999999"} {
		if _, err := st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, bad, 0); !errors.Is(err, store.ErrCompanionInvalidCursor) {
			t.Fatalf("cursor %q err=%v, want ErrCompanionInvalidCursor", bad, err)
		}
	}
	// A connection that subscribes to nothing reads nothing.
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, silent.ID, "", 0)
	requireOK(t, err)
	if len(page.Events) != 0 || page.NextCursor != "0" {
		t.Fatalf("an unsubscribed feed = %+v", page)
	}
	if _, err := st.ListCompanionEvents(f.Context, f.Workspace, "cmp_ffffffffffffffffffffffff", "", 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown connection err=%v", err)
	}
	// The default page holds 50 events and the cap is 200.
	for i := range store.CompanionEventMaxLimit + 5 {
		_, err := st.AppendCompanionEvent(f.ctx, f.Workspace, store.CompanionEventInput{EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: fmt.Sprintf("bulk-%d", i)}})
		requireOK(t, err)
	}
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, "", 0)
	requireOK(t, err)
	if len(page.Events) != store.CompanionEventDefaultLimit {
		t.Fatalf("the default page holds %d events", len(page.Events))
	}
	page, err = st.ListCompanionEvents(f.Context, f.Workspace, gates.ID, "", 10_000)
	requireOK(t, err)
	if len(page.Events) != store.CompanionEventMaxLimit {
		t.Fatalf("a capped page holds %d events", len(page.Events))
	}
}
