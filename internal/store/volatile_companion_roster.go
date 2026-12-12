package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ReplaceCompanionRoster implements CompanionStore. Every entry is validated
// and every handle is checked against the other active connections before
// anything changes, so a refusal leaves the previous roster, its handle
// claims, and the audit log as they were (req-companion-connections AC-3.1,
// AC-3.2; component-companions invariant 6).
func (m *volatileMemory) ReplaceCompanionRoster(ctx context.Context, workspaceID, companionID string, agents []CompanionAgentInput) ([]CompanionAgent, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, err
	}
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return nil, err
	}
	roster, err := NormalizeCompanionRoster(agents)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return nil, err
	}
	if !record.Active() {
		return nil, ErrCompanionUnauthorized
	}
	for _, agent := range roster {
		if holder, taken := m.companions.activeHandles[memoryScopedKey{workspace: workspaceID, id: agent.Handle}]; taken && holder != companionID {
			return nil, ErrCompanionHandleConflict
		}
	}
	for key, holder := range m.companions.activeHandles {
		if key.workspace == workspaceID && holder == companionID {
			delete(m.companions.activeHandles, key)
		}
	}
	for _, agent := range roster {
		m.companions.activeHandles[memoryScopedKey{workspace: workspaceID, id: agent.Handle}] = companionID
	}
	m.companions.rosters[memoryScopedKey{workspace: workspaceID, id: companionID}] = slices.Clone(roster)
	m.appendCompanionAuditLocked(ctx, workspaceID, CompanionEventAudit{CompanionID: companionID, Handles: CompanionRosterHandles(roster)}, CompanionRosterSyncedEvent, time.Now())
	return CompanionAgentsOf(record.CompanionConnection, roster), nil
}

// ListCompanionAgents implements CompanionStore: the roster entries of
// active connections, ordered by handle (req-companion-connections AC-3.3).
func (m *volatileMemory) ListCompanionAgents(_ context.Context, workspaceID string) ([]CompanionAgent, error) {
	workspaceID, err := NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []CompanionAgent{}
	for key, roster := range m.companions.rosters {
		if key.workspace != workspaceID {
			continue
		}
		record, ok := m.companions.connections[key]
		if !ok || !record.Active() {
			continue
		}
		out = append(out, CompanionAgentsOf(record.CompanionConnection, roster)...)
	}
	SortCompanionAgents(out)
	return out, nil
}

// SortCompanionAgents orders agents by handle, which is unique among active
// connections.
func SortCompanionAgents(agents []CompanionAgent) {
	slices.SortFunc(agents, func(a, b CompanionAgent) int {
		if c := strings.Compare(a.Handle, b.Handle); c != 0 {
			return c
		}
		return strings.Compare(a.CompanionID, b.CompanionID)
	})
}

// GetCompanionAgent implements CompanionStore. A handle of a revoked
// connection, or one the connection does not register, is ErrNotFound.
func (m *volatileMemory) GetCompanionAgent(_ context.Context, workspaceID, companionID, handle string) (CompanionAgent, error) {
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return CompanionAgent{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := memoryScopedKey{workspace: workspaceID, id: companionID}
	record, ok := m.companions.connections[key]
	if ok && record.Active() {
		for _, agent := range CompanionAgentsOf(record.CompanionConnection, m.companions.rosters[key]) {
			if agent.Handle == handle {
				return agent, nil
			}
		}
	}
	return CompanionAgent{}, fmt.Errorf("%w: companion agent", ErrNotFound)
}
