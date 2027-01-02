package store

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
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

func (r *memoryDecisionRows) SaveDecisionLinks(decision core.Decision) error {
	key := memoryScopedKey{workspace: r.workspace, id: decision.ID}
	stored, ok := r.m.decisions[key]
	if !ok {
		return fmt.Errorf("%w: decision %s", ErrNotFound, decision.ID)
	}
	links := decision.Links()
	stored.RequirementIDs, stored.Governs = links.RequirementIDs, links.Governs
	r.m.decisions[key] = stored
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

func (r *memoryDecisionRows) DecisionState(taskID string) (TaskDecisionState, error) {
	task, modes, found := r.m.taskDecisionModesLocked(r.workspace, taskID)
	if !found {
		return TaskDecisionState{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	state := TaskDecisionState{Modes: modes, Repository: task.Repo}
	for _, decision := range r.selected(func(d core.Decision) bool { return d.OriginTaskID == taskID }) {
		if r.m.decisionConfirmations[memoryScopedKey{workspace: r.workspace, id: decision.ID}] {
			state.ConfirmationRequired = append(state.ConfirmationRequired, decision.ID)
		}
	}
	state.Reviewed = EffectiveDecisionReviews(r.m.reviewRoundSeatsLocked(r.workspace, taskID), r.m.decisionReviews[memoryScopedKey{workspace: r.workspace, id: taskID}])
	return state, nil
}

func (r *memoryDecisionRows) PendingFactoryOwned(taskID string) ([]core.Decision, error) {
	return r.selected(func(d core.Decision) bool {
		return d.BoundToTask() && d.OwnerKind != core.DecisionHuman && (taskID == "" || d.OriginTaskID == taskID)
	}), nil
}

func (r *memoryDecisionRows) RequireConfirmation(decision core.Decision, _ string, _ time.Time) error {
	if r.m.decisionConfirmations == nil {
		r.m.decisionConfirmations = map[memoryScopedKey]bool{}
	}
	r.m.decisionConfirmations[memoryScopedKey{workspace: r.workspace, id: decision.ID}] = true
	return nil
}

func (r *memoryDecisionRows) RecordDecisionReview(review DecisionReview) error {
	if r.m.decisionReviews == nil {
		r.m.decisionReviews = map[memoryScopedKey][]DecisionReview{}
	}
	key := memoryScopedKey{workspace: r.workspace, id: review.TaskID}
	r.m.decisionReviews[key] = append(r.m.decisionReviews[key], review)
	return nil
}

func (m *memory) recordSubmittedDecisionsLocked(ctx context.Context, order core.WorkOrder, headSHA string, record func() ([]core.Decision, error)) error {
	recorded, err := record()
	if err == nil && len(recorded) > 0 {
		m.appendEventLocked(ctx, TaskDecisionReceiptEvent(order, headSHA, recorded))
	}
	return err
}

// GetTaskDecisionState implements DocumentStore.
func (m *memory) GetTaskDecisionState(ctx context.Context, taskID string) (TaskDecisionState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := m.decisionRowsLocked(ctx)
	state, err := rows.DecisionState(taskID)
	if err != nil {
		return state, err
	}
	state.Pending, err = rows.TaskPending(taskID)
	return state, err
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

// underReplaceLock runs act under the mutex while it holds the lock of the
// decision that act changes or replaces. No act waits for that lock while it
// holds the mutex.
func (m *memory) underReplaceLock(ctx context.Context, replaced string, act func(context.Context) (core.Decision, error)) (core.Decision, error) {
	var decision core.Decision
	locked := func(ctx context.Context) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		changed, err := act(ctx)
		if err == nil {
			decision = m.decisionWithSupersessionSweepLocked(changed)
		}
		return err
	}
	if replaced == "" {
		err := locked(ctx)
		return decision, err
	}
	err := m.WithTaskSideEffectLock(ctx, DecisionReplaceLockKey(replaced), locked)
	return decision, err
}

func (m *memory) AdoptDecision(ctx context.Context, id string) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	return m.underReplaceLock(ctx, id, func(ctx context.Context) (core.Decision, error) {
		return AdoptDecision(ctx, m.decisionRowsLocked(ctx), id)
	})
}

func (m *memory) SetDecisionScope(ctx context.Context, id string, links core.DecisionLinks) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	links, err := PrepareDecisionScope(links)
	if err != nil {
		return core.Decision{}, err
	}
	// The replacement lock orders this change against a merge that replaces
	// the decision, as it orders an adoption.
	return m.underReplaceLock(ctx, id, func(ctx context.Context) (core.Decision, error) {
		return SetDecisionScope(ctx, m.decisionRowsLocked(ctx), id, links)
	})
}

func (m *memory) WithDecisionReplaceLocks(ctx context.Context, _ string, decisionIDs []string, fn func(context.Context) error) error {
	return NestDecisionLocks(ctx, m.WithTaskSideEffectLock, DecisionMergeLockKeys(decisionIDs), fn)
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
	// A running merge has read the task's decisions, so a new one waits for it,
	// as it waits for the task lock in the databases.
	var recorded core.Decision
	err = m.WithTaskSideEffectLock(ctx, request.TaskID, func(ctx context.Context) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		order, ok := m.workOrders[request.Claim.WorkOrderID]
		if !ok || m.tasks[order.TaskID].Workspace != workspaceOrDefault(ctx, "") {
			return fmt.Errorf("%w: work order %s", ErrNotFound, request.Claim.WorkOrderID)
		}
		stored, err := RecordTaskDecision(ctx, m.decisionRowsLocked(ctx), request, decision, order)
		if err == nil {
			recorded = m.decisionWithSupersessionSweepLocked(stored)
		}
		return err
	})
	return recorded, err
}

func (m *memory) ActivateInitialDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	decision, err := PrepareInitialDecision(decision)
	if err != nil {
		return core.Decision{}, err
	}
	return m.underReplaceLock(ctx, decision.Supersedes, func(ctx context.Context) (core.Decision, error) {
		return ActivateInitialDecision(ctx, m.decisionRowsLocked(ctx), decision)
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
	if len(pending) == 0 {
		return nil
	}
	live, err := rows.DecisionState(task.ID)
	if err != nil {
		return err
	}
	live.Pending = pending
	return taskDecisionMergeRefusal(ctx, task.ID, live, reviewed, rows.LockDecision)
}

// The writes below also check a code path's repository, which needs the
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

func (m *volatileMemory) SetDecisionScope(ctx context.Context, id string, links core.DecisionLinks) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	links, err := PrepareDecisionScope(links)
	if err != nil {
		return core.Decision{}, err
	}
	if err := CheckDecisionRepositories(ctx, m, core.Decision{Governs: links.Governs}); err != nil {
		return core.Decision{}, err
	}
	return m.memory.SetDecisionScope(ctx, id, links)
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

func (m *volatileMemory) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if command.Decisions != nil {
		if _, err := PrepareTaskDecisions(ctx, m, id, command.Decisions); err != nil {
			return core.Task{}, err
		}
	}
	return m.memory.ApplyTaskCommand(ctx, lease, id, command)
}

func (m *volatileMemory) SubmitImplementationCommand(ctx context.Context, lease taskops.TaskLease, request ImplementationSubmission) (core.Job, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Job{}, err
	}
	if request.Decisions != nil {
		if _, err := PrepareTaskDecisions(ctx, m, request.Order.TaskID, request.Decisions); err != nil {
			return core.Job{}, err
		}
	}
	return m.memory.SubmitImplementationCommand(ctx, lease, request)
}
