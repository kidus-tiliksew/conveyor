package store

import (
	"context"
	"slices"
	"time"
)

// AppendCompanionEvent implements CompanionStore. The memory mutex allocates
// the next workspace cursor and publishes the event in one hold, so no reader
// sees a later cursor before an earlier one. A repeated event_id returns the
// stored event and allocates nothing (req-companion-connections AC-4.1).
func (m *volatileMemory) AppendCompanionEvent(ctx context.Context, workspaceID string, event CompanionEventInput) (CompanionEvent, error) {
	if _, err := RequireActor(ctx); err != nil {
		return CompanionEvent{}, err
	}
	workspaceID, err := NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return CompanionEvent{}, err
	}
	event, _, err = NormalizeCompanionEvent(event, time.Now())
	if err != nil {
		return CompanionEvent{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if seq, ok := m.companions.eventIDs[memoryScopedKey{workspace: workspaceID, id: event.EventID}]; ok {
		return cloneCompanionEvent(m.companions.events[workspaceID][seq-1]), nil
	}
	seq := m.companions.eventSeq[workspaceID] + 1
	recorded := CompanionEvent{EventID: event.EventID, Seq: seq, EventType: event.EventType, WorkspaceID: workspaceID, OccurredAt: event.OccurredAt, Payload: event.Payload}
	m.companions.events[workspaceID] = append(m.companions.events[workspaceID], cloneCompanionEvent(recorded))
	m.companions.eventIDs[memoryScopedKey{workspace: workspaceID, id: event.EventID}] = seq
	m.companions.eventSeq[workspaceID] = seq
	return cloneCompanionEvent(recorded), nil
}

func cloneCompanionEvent(event CompanionEvent) CompanionEvent {
	event.Payload.MentionedHandles = slices.Clone(event.Payload.MentionedHandles)
	return event
}

// ListCompanionEvents implements CompanionStore (req-companion-connections
// AC-4.3; component-companions, State and failure).
func (m *volatileMemory) ListCompanionEvents(_ context.Context, workspaceID, companionID, after string, limit int) (CompanionEventPage, error) {
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return CompanionEventPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return CompanionEventPage{}, err
	}
	if !record.Active() {
		return CompanionEventPage{}, ErrCompanionUnauthorized
	}
	cursor, err := ParseCompanionCursor(after, m.companions.eventSeq[workspaceID])
	if err != nil {
		return CompanionEventPage{}, err
	}
	limit = CompanionEventLimit(limit)
	out := []CompanionEvent{}
	for _, event := range m.companions.events[workspaceID][cursor:] {
		if len(out) == limit {
			break
		}
		if slices.Contains(record.SubscribedEventTypes, event.EventType) {
			out = append(out, cloneCompanionEvent(event))
		}
	}
	return CompanionEventPageOf(out, cursor), nil
}
