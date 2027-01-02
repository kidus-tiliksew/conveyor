package store

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// memoryStaleContext holds the saved versions of the memory backend. A staged
// act works on a copy and installs it with the rest of its collections.
type memoryStaleContext struct {
	pins      map[string]map[core.StaleContextPinKey]core.StaleContextPin
	delivered map[string]bool
	claims    map[string]core.StaleContextClaim
	policies  map[string]core.StaleContextPolicySetting
}

func newMemoryStaleContext() *memoryStaleContext {
	return &memoryStaleContext{
		pins:      map[string]map[core.StaleContextPinKey]core.StaleContextPin{},
		delivered: map[string]bool{},
		claims:    map[string]core.StaleContextClaim{},
		policies:  map[string]core.StaleContextPolicySetting{},
	}
}

func (s *memoryStaleContext) clone() *memoryStaleContext {
	if s == nil {
		return nil
	}
	out := &memoryStaleContext{
		pins:      make(map[string]map[core.StaleContextPinKey]core.StaleContextPin, len(s.pins)),
		delivered: maps.Clone(s.delivered),
		claims:    maps.Clone(s.claims),
		policies:  maps.Clone(s.policies),
	}
	for task, pins := range s.pins {
		out.pins[task] = maps.Clone(pins)
	}
	return out
}

func (s *memoryStaleContext) taskPins(taskID string) []core.StaleContextPin {
	out := make([]core.StaleContextPin, 0, len(s.pins[taskID]))
	for _, pin := range s.pins[taskID] {
		out = append(out, pin)
	}
	core.SortStaleContextPins(out)
	return out
}

func (m *memory) staleDecisionLookupLocked(workspace string) StaleDecisionLookup {
	return func(ids []string) (map[string]core.StaleDecisionState, error) {
		out := map[string]core.StaleDecisionState{}
		for _, id := range ids {
			if decision, ok := m.decisions[memoryScopedKey{workspace: workspace, id: id}]; ok {
				out[id] = core.StaleDecisionState{Found: true, Status: decision.Status, SupersededBy: decision.SupersededBy}
			}
		}
		return out, nil
	}
}

func (m *memory) staleContextAuthorityLocked(workspace string, pins []core.StaleContextPin) core.StaleContextAuthority {
	requirements, designs, decisions := StaleContextAuthorityKeys(pins)
	authority := core.StaleContextAuthority{Requirements: map[string]core.StaleDocumentState{}, Designs: map[string]core.StaleDocumentState{}}
	for _, id := range requirements {
		if document, ok := m.requirements[memoryScopedKey{workspace: workspace, id: id}]; ok {
			authority.Requirements[id] = core.StaleDocumentState{Found: true, CurrentVersion: document.CurrentVersion, Retired: document.Archived}
		}
	}
	for _, id := range designs {
		if document, ok := m.systemDesigns[memoryScopedKey{workspace: workspace, id: id}]; ok {
			authority.Designs[id] = core.StaleDocumentState{Found: true, CurrentVersion: document.CurrentVersion, Retired: document.Archived}
		}
	}
	authority.Decisions, _ = LoadStaleDecisionChains(decisions, m.staleDecisionLookupLocked(workspace))
	return authority
}

func (m *memory) staleContextPolicyLocked(workspace string) core.StaleContextPolicy {
	if m.staleContext == nil {
		return core.StaleContextWarn
	}
	return core.EffectiveStaleContextPolicy(string(m.staleContext.policies[workspace].Policy))
}

// staleChangesLocked compares one task that is still eligible for detection.
// False means the task is terminal, missing, or already had a delivery claim.
// An empty workspace matches any task, as the memory store's other reads do
// for a context that binds none.
func (m *memory) staleChangesLocked(workspace, taskID string) ([]core.StaleContextChange, bool) {
	task, ok := m.tasks[taskID]
	if !ok || (workspace != "" && task.Workspace != workspace) || core.TaskTerminal(task.State) || m.staleContext == nil || m.staleContext.delivered[taskID] {
		return nil, false
	}
	pins := m.staleContext.taskPins(taskID)
	return core.CompareStaleContext(pins, m.staleContextAuthorityLocked(task.Workspace, pins)), true
}

func (m *memory) taskStaleLocked(task core.Task) bool {
	changes, ok := m.staleChangesLocked(task.Workspace, task.ID)
	return ok && len(changes) > 0
}

// applyStaleContextEventLocked saves the versions that one recorded event
// brings, under the same hold that records the event.
func (m *memory) applyStaleContextEventLocked(event core.Event) {
	if m.staleContext == nil || event.TaskID == "" {
		return
	}
	effect, ok := StaleContextEffectOf(event)
	if !ok {
		return
	}
	task, ok := m.tasks[event.TaskID]
	if !ok || m.staleContext.delivered[task.ID] {
		return
	}
	workspace := task.Workspace
	if effect.Claim != nil {
		changes, _ := m.staleChangesLocked(workspace, task.ID)
		if record := StaleContextClaimRecord(*effect.Claim, changes, m.staleContextPolicyLocked(workspace)); record != nil {
			m.staleContext.claims[task.ID] = *record
		}
		m.staleContext.delivered[task.ID] = true
		return
	}
	existing := m.staleContext.pins[task.ID]
	if existing == nil {
		existing = map[core.StaleContextPinKey]core.StaleContextPin{}
		m.staleContext.pins[task.ID] = existing
	}
	if effect.Remove != nil {
		delete(existing, *effect.Remove)
	}
	if effect.RefreshAll {
		current := m.staleContext.taskPins(task.ID)
		for _, pin := range core.AcknowledgeStaleContextPins(current, m.staleContextAuthorityLocked(workspace, current)) {
			existing[pin.Key()] = pin
		}
	}
	if effect.Add != nil {
		MergeStaleContextPins(existing, []core.StaleContextPin{*effect.Add})
	}
	if effect.SyncDecisions {
		m.syncStaleDecisionPinsLocked(task, existing)
	}
}

// syncStaleDecisionPinsLocked recomputes the decisions the task relies on and
// their sources, and adds, updates, or drops decision pins to match.
func (m *memory) syncStaleDecisionPinsLocked(task core.Task, existing map[core.StaleContextPinKey]core.StaleContextPin) {
	workspace := task.Workspace
	in := StaleDecisionInputs{Repository: task.Repo, Text: task.Title + "\n" + task.Body, Designs: map[string]string{}}
	latest := 0
	for _, spec := range m.specs[task.ID] {
		if spec.Version > latest {
			latest, in.Plan = spec.Version, spec.Content
		}
	}
	pins := make([]core.StaleContextPin, 0, len(existing))
	for _, pin := range existing {
		pins = append(pins, pin)
		switch pin.Kind {
		case core.StaleContextRequirement:
			in.RequirementIDs = append(in.RequirementIDs, pin.ID)
		case core.StaleContextSystemDesign:
			versions := m.systemDesignVersions[memoryScopedKey{workspace: workspace, id: pin.ID}]
			if pin.Version >= 1 && pin.Version <= len(versions) {
				in.Designs[pin.ID] = versions[pin.Version-1].Content
			}
		}
	}
	for key, decision := range m.decisions {
		if key.workspace == workspace && decision.IsActive() {
			in.Active = append(in.Active, decision)
		}
	}
	for _, pin := range pins {
		if pin.Kind != core.StaleContextDecision {
			continue
		}
		if decision, ok := m.decisions[memoryScopedKey{workspace: workspace, id: pin.ID}]; ok {
			in.Pinned = append(in.Pinned, decision)
		}
	}
	upserts, deletes, _ := SyncStaleDecisionPins(pins, StaleDecisionSources(in), m.staleDecisionLookupLocked(workspace))
	for _, id := range deletes {
		delete(existing, core.StaleContextPinKey{Kind: core.StaleContextDecision, ID: id})
	}
	for _, pin := range upserts {
		existing[pin.Key()] = pin
	}
}

// staleContextClaimRefusalLocked refuses a first delivery claim of a stale
// task under the block policy, before the claim writes anything.
func (m *memory) staleContextClaimRefusalLocked(workspace string, order core.WorkOrder) error {
	if !core.StaleContextDeliveryStage(order.Stage) || m.staleContextPolicyLocked(workspace) != core.StaleContextBlock {
		return nil
	}
	changes, ok := m.staleChangesLocked(workspace, order.TaskID)
	if !ok {
		return nil
	}
	if stale := core.NewStaleContext(changes, core.StaleContextBlock); stale != nil {
		return StaleContextBlockedRefusal(order, *stale)
	}
	return nil
}

func (m *memory) StaleContextForTasks(ctx context.Context, taskIDs []string) (map[string]core.StaleContext, error) {
	workspace, _ := WorkspaceFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]core.StaleContext{}
	for _, id := range taskIDs {
		changes, eligible := m.staleChangesLocked(workspace, id)
		if !eligible {
			continue
		}
		if stale := core.NewStaleContext(changes, m.staleContextPolicyLocked(m.tasks[id].Workspace)); stale != nil {
			out[id] = *stale
		}
	}
	return out, nil
}

func (m *memory) StaleContextClaim(ctx context.Context, taskID string) (core.StaleContextClaim, bool, error) {
	workspace, _ := WorkspaceFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, found := m.tasks[taskID]
	if !found || (workspace != "" && task.Workspace != workspace) || m.staleContext == nil {
		return core.StaleContextClaim{}, false, nil
	}
	record, found := m.staleContext.claims[taskID]
	return record, found, nil
}

func (m *memory) StaleContextPins(ctx context.Context, taskID string) ([]core.StaleContextPin, error) {
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok {
		return nil, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, found := m.tasks[taskID]
	if !found || task.Workspace != workspace {
		return nil, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if m.staleContext == nil {
		return []core.StaleContextPin{}, nil
	}
	return m.staleContext.taskPins(taskID), nil
}

// A context that binds no workspace reads the warn default.
func (m *memory) GetStaleContextPolicy(ctx context.Context) (core.StaleContextPolicySetting, error) {
	workspace, _ := WorkspaceFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	setting := core.StaleContextPolicySetting{}
	if m.staleContext != nil {
		setting = m.staleContext.policies[workspace]
	}
	setting.Policy = core.EffectiveStaleContextPolicy(string(setting.Policy))
	return setting, nil
}

func (m *memory) SetStaleContextPolicy(ctx context.Context, policy core.StaleContextPolicy) (core.StaleContextPolicySetting, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok {
		return core.StaleContextPolicySetting{}, ErrWorkspaceRequired
	}
	parsed, valid := core.ParseStaleContextPolicy(string(policy))
	if !valid {
		return core.StaleContextPolicySetting{}, Refusef("stale context policy must be warn or block")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.staleContext == nil {
		m.staleContext = newMemoryStaleContext()
	}
	previous := m.staleContext.policies[workspace]
	setting := core.StaleContextPolicySetting{Policy: parsed, UpdatedBy: actor.ID, UpdatedAt: memoryAuditTime(ctx)}
	if core.EffectiveStaleContextPolicy(string(previous.Policy)) == parsed && previous.UpdatedBy != "" {
		return previous, nil
	}
	m.staleContext.policies[workspace] = setting
	m.appendEventLocked(ctx, core.Event{Kind: StaleContextPolicyChangedEvent, At: setting.UpdatedAt, Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "from": core.EffectiveStaleContextPolicy(string(previous.Policy)), "to": parsed,
	})})
	return setting, nil
}

func (m *memory) AcknowledgeStaleContext(ctx context.Context, taskID, revision string) (core.StaleContextAcknowledgement, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok {
		return core.StaleContextAcknowledgement{}, ErrWorkspaceRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, found := m.tasks[taskID]
	if !found || task.Workspace != workspace {
		return core.StaleContextAcknowledgement{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if core.TaskTerminal(task.State) || m.staleContext == nil || m.staleContext.delivered[taskID] {
		return core.StaleContextAcknowledgement{}, StaleContextNotEligibleRefusal(taskID)
	}
	pins := m.staleContext.taskPins(taskID)
	result, err := PlanStaleContextAcknowledgement(taskID, pins, m.staleContextAuthorityLocked(workspace, pins), revision)
	if err != nil || !result.Changed {
		return result, err
	}
	saved := map[core.StaleContextPinKey]core.StaleContextPin{}
	for _, pin := range result.After {
		saved[pin.Key()] = pin
	}
	m.staleContext.pins[taskID] = saved
	// The accepted design versions can cite other decisions, so the
	// decision sources follow them, and the audit names the result.
	m.syncStaleDecisionPinsLocked(task, saved)
	result.After = m.staleContext.taskPins(taskID)
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: StaleContextAcknowledgedEvent, At: time.Now().UTC(),
		Payload: StaleContextAcknowledgedPayload(result, core.StaleContextRevision(result.Cleared))})
	return result, nil
}
