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
	JobID   string
	ActorID string
	Role    core.ActorRole
}

// OccurrenceCollector holds the task events that the writes under one context
// appended. It is the writer-scoped result of feature-email-and-operator-
// notifications (hook row): no existing exported lifecycle signature changes,
// and no global listener or read-side trigger exists. The caller reads it
// only after the write returned success, so a refused write exposes nothing
// to a hook. A backend that retries a transaction can record the events of
// the rolled-back try as well; a reader matches the committed event a later
// read names by its ID, which a rolled-back try never stored.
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
	// A history correction is a technical record of an old fault, never news
	// for a person or a connected agent.
	if event.Kind == TaskHistoryCorrected {
		return
	}
	committed := CommittedTaskEvent{
		TaskID: event.TaskID, ID: event.ID, Kind: event.Kind, JobID: event.JobID, ActorID: event.ActorID, Role: event.ActorRole,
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

// Find returns the recorded event of a task with exactly that ID. A hook
// uses it to tell whether the event that opened a live occurrence is one
// this write committed.
func (c *OccurrenceCollector) Find(taskID string, id int64) (CommittedTaskEvent, bool) {
	for _, event := range c.Events() {
		if event.TaskID == taskID && event.ID == id {
			return event, true
		}
	}
	return CommittedTaskEvent{}, false
}
