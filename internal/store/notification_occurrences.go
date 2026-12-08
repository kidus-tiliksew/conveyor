package store

import (
	"context"
	"sync"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// CommittedTaskEvent is one task event that a write appended, with the ID its
// backend assigned. A notification hook reads it from the write's own
// OccurrenceCollector after the write returns, so the occurrence it reports
// carries a committed identifier of the write that opened it, never a later
// "latest event" read (component-operator-notifications invariants 13 and 14).
type CommittedTaskEvent struct {
	TaskID  string
	ID      int64
	Kind    string
	ActorID string
	Role    core.ActorRole
}

// OccurrenceCollector holds the task events that the writes under one context
// appended. It is the writer-scoped result of feature-email-and-operator-
// notifications (hook row): no existing exported lifecycle signature changes,
// and no global listener or read-side trigger exists. The caller reads it
// only after the write returned success, so a refused write exposes nothing
// to a hook. A backend that retries a transaction can record the events of
// the rolled-back try as well; a reader takes the newest event of a task,
// which belongs to the try that committed.
type OccurrenceCollector struct {
	mu     sync.Mutex
	events []CommittedTaskEvent
	// parent is the collector of an enclosing write, which also receives
	// every event, so a write inside another write is part of both results.
	parent *OccurrenceCollector
}

type occurrenceCollectorKey struct{}

// WithOccurrenceCollector returns a context whose task event writes record
// into a new collector, and that collector.
func WithOccurrenceCollector(ctx context.Context) (context.Context, *OccurrenceCollector) {
	parent, _ := ctx.Value(occurrenceCollectorKey{}).(*OccurrenceCollector)
	collector := &OccurrenceCollector{parent: parent}
	return context.WithValue(ctx, occurrenceCollectorKey{}, collector), collector
}

// NoteCommittedTaskEvent records an appended task event in the context's
// collector. Without a collector it does nothing. Each backend's shared task
// event writer calls it after the insert that assigned the ID.
func NoteCommittedTaskEvent(ctx context.Context, event core.Event) {
	collector, _ := ctx.Value(occurrenceCollectorKey{}).(*OccurrenceCollector)
	if event.TaskID == "" || event.ID == 0 {
		return
	}
	committed := CommittedTaskEvent{
		TaskID: event.TaskID, ID: event.ID, Kind: event.Kind, ActorID: event.ActorID, Role: event.ActorRole,
	}
	for ; collector != nil; collector = collector.parent {
		collector.mu.Lock()
		collector.events = append(collector.events, committed)
		collector.mu.Unlock()
	}
}

// Events returns a copy of the recorded events in append order.
func (c *OccurrenceCollector) Events() []CommittedTaskEvent {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]CommittedTaskEvent(nil), c.events...)
}

// Latest returns the newest recorded event of a task, by ID.
func (c *OccurrenceCollector) Latest(taskID string) (CommittedTaskEvent, bool) {
	var latest CommittedTaskEvent
	found := false
	for _, event := range c.Events() {
		if event.TaskID == taskID && (!found || event.ID > latest.ID) {
			latest, found = event, true
		}
	}
	return latest, found
}
