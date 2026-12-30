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
	var setting DecisionModeSetting
	err = m.WithTaskSideEffectLock(ctx, DecisionPolicyLockKey, func(ctx context.Context) error {
		setting, err = m.setDecisionMode(ctx, workspace, target, mode)
		return err
	})
	return setting, err
}

func (m *volatileMemory) setDecisionMode(ctx context.Context, workspace string, target DecisionModeTarget, mode core.DecisionMode) (DecisionModeSetting, error) {
	m.lock()
	defer m.unlock()
	if _, err := m.decisionModesLocked(workspace, target); err != nil {
		return DecisionModeSetting{}, err
	}
	if err := m.writeDecisionModeLocked(ctx, workspace, target, mode); err != nil {
		return DecisionModeSetting{}, err
	}
	modes, err := m.decisionModesLocked(workspace, target)
	if err != nil {
		return DecisionModeSetting{}, err
	}
	return ProjectDecisionMode(target.Scope, modes), nil
}

func (m *memory) writeDecisionModeLocked(ctx context.Context, workspace string, target DecisionModeTarget, mode core.DecisionMode) error {
	key := memoryDecisionModeKey{workspace, target}
	old := m.decisionModes[key]
	if old == mode {
		return nil
	}
	if m.decisionModes == nil {
		m.decisionModes = map[memoryDecisionModeKey]core.DecisionMode{}
	}
	m.decisionModes[key] = mode
	m.appendEventLocked(ctx, DecisionModeEvent(target, old, mode))
	return RequireNarrowedConfirmations(ctx, m.decisionRowsLocked(ctx), "")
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

func (m *memory) storedDecisionModeLocked(workspace string, scope DecisionModeScope, id string) core.DecisionMode {
	return m.decisionModes[memoryDecisionModeKey{workspace, DecisionModeTarget{scope, id}}]
}

func (m *memory) taskDecisionModesLocked(workspace, taskID string) (core.Task, core.DecisionModes, bool) {
	task, ok := m.tasks[taskID]
	modes := core.DecisionModes{Task: m.storedDecisionModeLocked(workspace, DecisionModeTask, taskID), Workspace: m.storedDecisionModeLocked(workspace, DecisionModeWorkspace, workspace)}
	if crateID := task.TaskCrateID(); crateID != "" {
		modes.Crate = m.storedDecisionModeLocked(workspace, DecisionModeCrate, crateID)
	}
	return task, modes, ok && task.Workspace == workspace
}

// decisionModesLocked reads the target's stored level and its parents.
func (m *volatileMemory) decisionModesLocked(workspace string, target DecisionModeTarget) (core.DecisionModes, error) {
	stored := func(scope DecisionModeScope, id string) core.DecisionMode {
		return m.storedDecisionModeLocked(workspace, scope, id)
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
		_, modes, found = m.taskDecisionModesLocked(workspace, target.ID)
	}
	if !found {
		return core.DecisionModes{}, DecisionModeTargetNotFound(target)
	}
	return modes, nil
}
