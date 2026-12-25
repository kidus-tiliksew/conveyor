package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

// TaskHistoryCorrected is the technical record of one lifecycle history
// violation. It says what is wrong with an earlier event and changes nothing:
// it is not activity, not a transition and not a notification.
const TaskHistoryCorrected = "task.history_corrected"

// ErrLifecycleCorrectionActor refuses a correction run by any actor other
// than the start-up checks, so no request can write one.
var ErrLifecycleCorrectionActor = errors.New("only the startup-check system actor records lifecycle history corrections")

// LifecycleCorrection is the payload of a TaskHistoryCorrected event. From,
// Command and To are what the corrected event recorded, empty when it recorded
// none, and PriorState is the state the earlier history resolves to. It holds
// no other event's payload.
type LifecycleCorrection struct {
	CorrectedEventID int64               `json:"corrected_event_id"`
	Space            core.LifecycleSpace `json:"space"`
	Entity           string              `json:"entity"`
	From             string              `json:"from"`
	Command          string              `json:"command"`
	To               string              `json:"to"`
	PriorState       string              `json:"prior_state"`
	Reason           string              `json:"reason"`
}

// LifecycleCorrectionKey identifies one violation. One event can hold two
// violations, so the exact stored reason text is part of the key.
type LifecycleCorrectionKey struct {
	EventID int64
	Reason  string
}

func (c LifecycleCorrection) Key() LifecycleCorrectionKey {
	return LifecycleCorrectionKey{EventID: c.CorrectedEventID, Reason: c.Reason}
}

// PendingLifecycleCorrection is one correction to append on TaskID.
type PendingLifecycleCorrection struct {
	TaskID     string
	Correction LifecycleCorrection
}

// Event returns the ledger event of the correction. It names no job, so no
// work-order read associates the record with an order.
func (p PendingLifecycleCorrection) Event() core.Event {
	return core.Event{TaskID: p.TaskID, Kind: TaskHistoryCorrected, Payload: core.JSONPayload(p.Correction)}
}

// PendingLifecycleCorrections returns the corrections that recorded lacks, in
// the order of the violations, each key once.
func PendingLifecycleCorrections(violations []LifecycleAuditViolation, recorded map[LifecycleCorrectionKey]bool) []PendingLifecycleCorrection {
	var pending []PendingLifecycleCorrection
	batch := map[LifecycleCorrectionKey]bool{}
	for i, violation := range ScrubLifecycleViolations(violations) {
		correction := LifecycleCorrection{
			CorrectedEventID: violation.EventID, Space: violation.Space, Entity: violation.Entity,
			From: violation.RecordedFrom, Command: violation.RecordedCommand, To: violation.To,
			PriorState: violation.PriorState, Reason: violation.Reason,
		}
		key := correction.Key()
		if recorded[key] || batch[key] {
			continue
		}
		batch[key] = true
		// The event must reach its real task, so its address keeps the original
		// ID. Only the payload holds redacted text.
		pending = append(pending, PendingLifecycleCorrection{TaskID: violations[i].TaskID, Correction: correction})
	}
	return pending
}

// ScrubLifecycleViolations removes credential-shaped values. A corrupt event
// can hold any text in its state fields and its identifiers, and a violation
// copies that text into a new record and into the start-up log. The result is
// for people to read: a redacted TaskID addresses no task.
func ScrubLifecycleViolations(violations []LifecycleAuditViolation) []LifecycleAuditViolation {
	redactor := redact.New(nil)
	scrubbed := append([]LifecycleAuditViolation(nil), violations...)
	for i := range scrubbed {
		for _, field := range []*string{&scrubbed[i].Entity, &scrubbed[i].TaskID, &scrubbed[i].From, &scrubbed[i].RecordedFrom, &scrubbed[i].PriorState,
			&scrubbed[i].Command, &scrubbed[i].RecordedCommand, &scrubbed[i].To, &scrubbed[i].Reason} {
			*field, _ = redactor.Redact(*field)
		}
	}
	return scrubbed
}

// DecodeLifecycleCorrectionKey reads the key of a stored correction. A record
// it cannot read fails the run: skipping it could append a duplicate.
func DecodeLifecycleCorrectionKey(payload json.RawMessage) (LifecycleCorrectionKey, error) {
	var correction LifecycleCorrection
	if err := json.Unmarshal(payload, &correction); err != nil {
		return LifecycleCorrectionKey{}, fmt.Errorf("stored lifecycle history correction is unreadable: %w", err)
	}
	if correction.CorrectedEventID <= 0 || correction.Reason == "" {
		return LifecycleCorrectionKey{}, errors.New("stored lifecycle history correction names no event or no reason")
	}
	return correction.Key(), nil
}

// LifecycleCorrectionScope returns the bound workspace, and refuses an unbound
// context or an actor other than the start-up checks. Each store calls it
// before any read.
func LifecycleCorrectionScope(ctx context.Context) (string, error) {
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok {
		return "", ErrWorkspaceRequired
	}
	actor, err := RequireActor(ctx)
	if err != nil {
		return "", err
	}
	if actor != SystemActor("startup-check") {
		return "", ErrLifecycleCorrectionActor
	}
	return workspace, nil
}

// latestTaskActivity is the newest event that counts as activity on the task.
// A correction records a fault in old history, so it never moves the time a
// person sees the task as updated.
func latestTaskActivity(events []core.Event) (core.Event, bool) {
	var latest core.Event
	found := false
	for _, event := range events {
		if event.Kind != TaskHistoryCorrected && (!found || TaskEventBefore(latest, event)) {
			latest, found = event, true
		}
	}
	return latest, found
}

func (m *memory) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	if _, err := RequireActor(ctx); err != nil {
		return 0, err
	}
	return m.recordLifecycleHistoryCorrections(ctx, m.stageLifecycleCorrectionLocked)
}

// recordLifecycleHistoryCorrections stages every correction before it appends
// the first one, so a refused correction leaves none behind.
func (m *memory) recordLifecycleHistoryCorrections(ctx context.Context, stage func(PendingLifecycleCorrection) (core.Event, error)) (int, error) {
	workspace, err := LifecycleCorrectionScope(ctx)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if page := LifecycleAuditPageFrom(ctx); page != nil {
		return m.runLifecycleAuditPageLocked(ctx, workspace, page, stage)
	}
	audited := map[string]bool{}
	for _, kind := range LifecycleAuditEventKinds() {
		audited[kind] = true
	}
	recorded := map[LifecycleCorrectionKey]bool{}
	var history []*core.Event
	for taskID, events := range m.events {
		if task, ok := m.tasks[taskID]; !ok || task.Workspace != workspace {
			continue
		}
		for i := range events {
			switch {
			case events[i].Kind == TaskHistoryCorrected:
				key, err := DecodeLifecycleCorrectionKey(events[i].Payload)
				if err != nil {
					return 0, err
				}
				recorded[key] = true
			case audited[events[i].Kind]:
				history = append(history, &events[i])
			}
		}
	}
	sort.Slice(history, func(i, j int) bool { return TaskEventBefore(*history[i], *history[j]) })
	fold := NewLifecycleAuditFold()
	for _, event := range history {
		fold.Observe(*event)
	}
	var staged []core.Event
	for _, pending := range PendingLifecycleCorrections(fold.Violations(), recorded) {
		event, err := stage(pending)
		if err != nil {
			return 0, err
		}
		staged = append(staged, event)
	}
	for _, event := range staged {
		m.appendEventLocked(ctx, event)
	}
	return len(staged), nil
}

func (m *memory) stageLifecycleCorrectionLocked(pending PendingLifecycleCorrection) (core.Event, error) {
	if _, ok := m.tasks[pending.TaskID]; !ok {
		return core.Event{}, fmt.Errorf("%w: task %s", ErrNotFound, pending.TaskID)
	}
	return pending.Event(), nil
}
