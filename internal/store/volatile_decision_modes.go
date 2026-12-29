package store

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type memoryDecisionModeKey struct {
	workspace string
	target    DecisionModeTarget
}

// GetDecisionMode implements DecisionModeStore.
func (m *volatileMemory) GetDecisionMode(ctx context.Context, target DecisionModeTarget) (DecisionModeSetting, error) {
	workspace := workspaceOrDefault(ctx, "")
	if err := CheckDecisionModeTarget(workspace, target); err != nil {
		return DecisionModeSetting{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	modes, err := m.decisionModesLocked(workspace, target)
	if err != nil {
		return DecisionModeSetting{}, err
	}
	return ProjectDecisionMode(target.Scope, modes), nil
}

// SetDecisionMode implements DecisionModeStore. The store mutex holds the
// comparison, the value and its event together.
func (m *volatileMemory) SetDecisionMode(ctx context.Context, target DecisionModeTarget, mode core.DecisionMode) (DecisionModeSetting, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return DecisionModeSetting{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	if err := CheckDecisionModeWrite(actor, workspace, target, mode); err != nil {
		return DecisionModeSetting{}, err
	}
	m.lock()
	defer m.unlock()
	if _, err := m.decisionModesLocked(workspace, target); err != nil {
		return DecisionModeSetting{}, err
	}
	key := memoryDecisionModeKey{workspace, target}
	if old := m.decisionModes[key]; old != mode {
		if m.decisionModes == nil {
			m.decisionModes = map[memoryDecisionModeKey]core.DecisionMode{}
		}
		m.decisionModes[key] = mode
		m.appendEventLocked(ctx, DecisionModeEvent(target, old, mode))
	}
	modes, err := m.decisionModesLocked(workspace, target)
	if err != nil {
		return DecisionModeSetting{}, err
	}
	return ProjectDecisionMode(target.Scope, modes), nil
}

// TaskDecisionModes implements DecisionModeStore.
func (m *volatileMemory) TaskDecisionModes(ctx context.Context, taskID string) (core.DecisionModes, error) {
	workspace, target := workspaceOrDefault(ctx, ""), DecisionModeTarget{DecisionModeTask, taskID}
	if err := CheckDecisionModeTarget(workspace, target); err != nil {
		return core.DecisionModes{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.decisionModesLocked(workspace, target)
}

// decisionModesLocked reads the target's stored level and its parents.
func (m *volatileMemory) decisionModesLocked(workspace string, target DecisionModeTarget) (core.DecisionModes, error) {
	stored := func(scope DecisionModeScope, id string) core.DecisionMode {
		return m.decisionModes[memoryDecisionModeKey{workspace, DecisionModeTarget{scope, id}}]
	}
	found := false
	modes := core.DecisionModes{Workspace: stored(DecisionModeWorkspace, workspace)}
	switch target.Scope {
	case DecisionModeWorkspace:
		_, found = m.workspaces[workspace]
	case DecisionModeCrate:
		_, found = m.crates[memoryScopedKey{workspace: workspace, id: target.ID}]
		modes.Crate = stored(DecisionModeCrate, target.ID)
	case DecisionModeTask:
		task, ok := m.tasks[target.ID]
		found = ok && task.Workspace == workspace
		modes.Task = stored(DecisionModeTask, target.ID)
		if crateID := task.TaskCrateID(); crateID != "" {
			modes.Crate = stored(DecisionModeCrate, crateID)
		}
	}
	if !found {
		return core.DecisionModes{}, DecisionModeTargetNotFound(target)
	}
	return modes, nil
}
