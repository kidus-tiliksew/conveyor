package store

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// memoryDecisionRows is the volatile DecisionRows. The caller holds the mutex.
// The shared rules check everything before their first write, because memory has
// no rollback.
type memoryDecisionRows struct {
	m         *memory
	ctx       context.Context
	workspace string
}

func (m *memory) decisionRowsLocked(ctx context.Context) *memoryDecisionRows {
	return &memoryDecisionRows{m: m, ctx: ctx, workspace: workspaceOrDefault(ctx, "")}
}

func (r *memoryDecisionRows) LockDecision(id string) (core.Decision, error) {
	decision, ok := r.m.decisions[memoryScopedKey{workspace: r.workspace, id: id}]
	if !ok {
		return core.Decision{}, fmt.Errorf("%w: decision %s", ErrNotFound, id)
	}
	return decision.WithDefaults(), nil
}

func (r *memoryDecisionRows) selected(match func(core.Decision) bool) []core.Decision {
	var out []core.Decision
	for key, decision := range r.m.decisions {
		if key.workspace == r.workspace && match(decision) {
			out = append(out, decision.WithDefaults())
		}
	}
	sort.Slice(out, func(i, j int) bool { return decisionOrdinal(out[i].ID) < decisionOrdinal(out[j].ID) })
	return out
}

func (r *memoryDecisionRows) TaskPending(taskID string) ([]core.Decision, error) {
	return r.selected(func(d core.Decision) bool { return d.BoundToTask() && d.OriginTaskID == taskID }), nil
}

func (r *memoryDecisionRows) Recorded(decision core.Decision) ([]core.Decision, error) {
	return r.selected(func(d core.Decision) bool {
		return d.AuthorKind == core.DecisionFactory && d.Origin == decision.Origin && d.Statement == decision.Statement &&
			d.OriginSessionID == decision.OriginSessionID && d.OriginTaskID == decision.OriginTaskID
	}), nil
}

func (r *memoryDecisionRows) CheckRequirement(id string) error {
	document, ok := r.m.requirements[memoryScopedKey{workspace: r.workspace, id: id}]
	if !ok {
		return &TaskContextReferenceError{Kind: "requirement", ID: id, Reason: ContextReasonNotFound}
	}
	return ValidateContextDocument("requirement", id, document.CurrentVersion, document.Archived)
}

func (r *memoryDecisionRows) NextDecisionID() (string, error) {
	return r.m.nextDecisionIDLocked(r.workspace), nil
}

func (r *memoryDecisionRows) InsertDecision(decision core.Decision) (core.Decision, error) {
	decision.Workspace = r.workspace
	return decision, r.SaveDecision(decision)
}

func (r *memoryDecisionRows) SaveDecision(decision core.Decision) error {
	r.m.decisions[memoryScopedKey{workspace: r.workspace, id: decision.ID}] = decision.Clone()
	return nil
}

func (r *memoryDecisionRows) AppendDecisionEvent(kind string, payload any) error {
	r.m.appendEventLocked(r.ctx, core.Event{Kind: kind, Payload: core.JSONPayload(payload)})
	return nil
}

func (r *memoryDecisionRows) RecomputeSweep(decision core.Decision) error {
	r.m.recomputeDecisionSupersessionSweepLocked(r.ctx, decision)
	return nil
}

func (m *memory) nextDecisionIDLocked(workspace string) string {
	high := 0
	for key, item := range m.decisions {
		if key.workspace == workspace {
			n, _ := strconv.Atoi(strings.TrimPrefix(item.ID, "DEC-"))
			high = max(high, n)
		}
	}
	return fmt.Sprintf("DEC-%d", high+1)
}

func (m *memory) AdoptDecision(ctx context.Context, id string) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	var decision core.Decision
	err := m.WithTaskSideEffectLock(ctx, DecisionReplaceLockKey(id), func(ctx context.Context) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		adopted, err := AdoptDecision(ctx, m.decisionRowsLocked(ctx), id)
		if err == nil {
			decision = m.decisionWithSupersessionSweepLocked(adopted)
		}
		return err
	})
	return decision, err
}

func (m *memory) WithDecisionReplaceLocks(ctx context.Context, _ string, decisionIDs []string, fn func(context.Context) error) error {
	return NestDecisionReplaceLocks(ctx, m.WithTaskSideEffectLock, decisionIDs, fn)
}

func (m *memory) ListTaskPendingDecisions(ctx context.Context, taskID string) ([]core.Decision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.decisionRowsLocked(ctx).TaskPending(taskID)
}

func (m *memory) RecordTaskDecision(ctx context.Context, request TaskDecisionRequest) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	decision, err := PrepareTaskDecision(request)
	if err != nil {
		return core.Decision{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	order, ok := m.workOrders[request.Claim.WorkOrderID]
	if !ok || m.tasks[order.TaskID].Workspace != workspaceOrDefault(ctx, "") {
		return core.Decision{}, fmt.Errorf("%w: work order %s", ErrNotFound, request.Claim.WorkOrderID)
	}
	if decision, err = RecordTaskDecision(ctx, m.decisionRowsLocked(ctx), request, decision, order); err != nil {
		return core.Decision{}, err
	}
	return m.decisionWithSupersessionSweepLocked(decision), nil
}

func (m *memory) ActivateInitialDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	decision, err := PrepareInitialDecision(decision)
	if err != nil {
		return core.Decision{}, err
	}
	return ActivateUnderReplaceLock(ctx, m.WithTaskSideEffectLock, decision, func(ctx context.Context) (core.Decision, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		active, err := ActivateInitialDecision(ctx, m.decisionRowsLocked(ctx), decision)
		if err != nil {
			return core.Decision{}, err
		}
		return m.decisionWithSupersessionSweepLocked(active), nil
	})
}

// taskDecisionMergeRefusalLocked asks before the first write of a completing
// command whether the task's pending decisions can take effect.
func (m *memory) taskDecisionMergeRefusalLocked(ctx context.Context, task core.Task, state core.TaskState, reviewed bool) error {
	if state != core.TaskMerged {
		return nil
	}
	rows := m.decisionRowsLocked(ctx)
	pending, _ := rows.TaskPending(task.ID)
	return taskDecisionMergeRefusal(ctx, task.ID, pending, reviewed, rows.LockDecision)
}

// The three writes below also check a code path's repository, which needs the
// stored workspace settings that only this store keeps.

func (m *volatileMemory) ProposeDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	if err := CheckDecisionRepositories(ctx, m, decision); err != nil {
		return core.Decision{}, err
	}
	return m.memory.ProposeDecision(ctx, decision)
}

func (m *volatileMemory) RecordTaskDecision(ctx context.Context, request TaskDecisionRequest) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	if err := CheckDecisionRepositories(ctx, m, request.Decision); err != nil {
		return core.Decision{}, err
	}
	return m.memory.RecordTaskDecision(ctx, request)
}

func (m *volatileMemory) ActivateInitialDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	if err := CheckDecisionRepositories(ctx, m, decision); err != nil {
		return core.Decision{}, err
	}
	return m.memory.ActivateInitialDecision(ctx, decision)
}
