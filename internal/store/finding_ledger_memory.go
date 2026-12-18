package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (m *memory) recordTaskFindingsLocked(decision core.ReviewDecision, now time.Time) {
	if m.taskFindings == nil {
		m.taskFindings = make(map[string]map[string]core.FindingLedgerEntry)
	}
	byID := m.taskFindings[decision.TaskID]
	if byID == nil {
		byID = make(map[string]core.FindingLedgerEntry)
		m.taskFindings[decision.TaskID] = byID
	}
	for _, f := range decision.Findings {
		if _, exists := byID[f.ID]; exists {
			continue
		}
		byID[f.ID] = core.FindingLedgerEntry{
			FindingID:         f.ID,
			TaskID:            decision.TaskID,
			ReviewWorkOrderID: decision.ReviewWorkOrderID,
			ReviewRound:       decision.ReviewRound,
			ReviewSeat:        decision.ReviewSeat,
			Severity:          f.Severity,
			Location:          f.Location,
			ACRef:             f.ACRef,
			Problem:           f.Problem,
			RequestedFix:      f.RequestedFix,
			ReopensFindingID:  f.ReopensFindingID,
			ReopenEvidence:    f.ReopenEvidence,
			Status:            core.FindingLedgerOpen,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
	}
}

func (m *memory) ListTaskFindings(ctx context.Context, taskID string) ([]core.FindingLedgerEntry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return nil, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if selected, scoped := WorkspaceFromContext(ctx); scoped && task.Workspace != selected {
		return nil, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	byID := m.taskFindings[taskID]
	if len(byID) == 0 {
		return nil, nil
	}
	out := make([]core.FindingLedgerEntry, 0, len(byID))
	for _, entry := range byID {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ReviewRound != out[j].ReviewRound {
			return out[i].ReviewRound < out[j].ReviewRound
		}
		if out[i].ReviewSeat != out[j].ReviewSeat {
			return out[i].ReviewSeat < out[j].ReviewSeat
		}
		return out[i].FindingID < out[j].FindingID
	})
	return out, nil
}

func (m *memory) RecordFindingDispositionsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, dispositions []core.FindingDisposition) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if !lease.ValidFor(taskID) {
		return fmt.Errorf("finding disposition requires a valid taskops lease")
	}
	normalized, err := core.NormalizeFindingDispositions(dispositions)
	if err != nil {
		return Refuse(err)
	}
	if len(normalized) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if selected, scoped := WorkspaceFromContext(ctx); scoped && task.Workspace != selected {
		return fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	byID := m.taskFindings[taskID]
	if err := ValidateFindingDispositionsAgainstLedger(normalized, byID); err != nil {
		return err
	}
	m.applyFindingDispositionsLocked(taskID, normalized, time.Now().UTC())
	return nil
}

func (m *memory) applyFindingDispositionsLocked(taskID string, normalized []core.FindingDisposition, now time.Time) {
	byID := m.taskFindings[taskID]
	for _, d := range normalized {
		entry := byID[d.FindingID]
		entry.Status = LedgerStatusForDisposition(d.Status)
		entry.DispositionStatus = d.Status
		entry.FixCommitSHA = d.CommitSHA
		entry.FixEvidence = d.Evidence
		entry.DispositionReason = d.Rationale
		entry.UpdatedAt = now
		byID[d.FindingID] = entry
	}
}

func (m *memory) AdjudicateFindingsCommand(ctx context.Context, lease taskops.TaskLease, taskID string, adjudications []core.FindingAdjudication, approveIfCleared bool) (core.Task, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("finding adjudication requires a valid taskops lease")
	}
	normalized, err := core.NormalizeFindingAdjudications(adjudications)
	if err != nil {
		return core.Task{}, Refuse(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if selected, scoped := WorkspaceFromContext(ctx); scoped && task.Workspace != selected {
		return core.Task{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if err := ValidateAdjudicationTask(task); err != nil {
		return core.Task{}, err
	}
	byID := m.taskFindings[taskID]
	for _, adj := range normalized {
		if _, exists := byID[adj.FindingID]; !exists {
			return core.Task{}, Refusef("finding_id %q does not exist on this task", adj.FindingID)
		}
	}
	now := time.Now().UTC()
	for _, adj := range normalized {
		entry := byID[adj.FindingID]
		entry.Status = core.FindingLedgerOperatorDecided
		entry.OperatorResolution = string(adj.Resolution)
		entry.OperatorRationale = adj.Rationale
		entry.OperatorActorID = actor.ID
		entry.UpdatedAt = now
		byID[adj.FindingID] = entry
	}
	entries := make([]core.FindingLedgerEntry, 0, len(byID))
	for _, e := range byID {
		entries = append(entries, e)
	}
	m.appendEventLocked(ctx, core.Event{
		TaskID: taskID,
		Kind:   "finding.adjudicated",
		Payload: core.JSONPayload(map[string]any{
			"actor_id":           actor.ID,
			"adjudications":      normalized,
			"approve_if_cleared": approveIfCleared,
		}),
	})
	if HasDisputedFindings(entries) {
		return task, nil
	}
	if !approveIfCleared || HasUnresolvedBlockingFindings(entries) {
		return m.applyTaskCommandLocked(ctx, taskID, taskops.Command{
			Kind:          core.TaskInterventionAdjudicateFindings,
			NextStage:     core.StageImplement,
			RecoveryStage: core.StageImplement,
			ProjectStages: true,
		})
	}
	return task, nil
}
