package store

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ EnvironmentProposalStore = (*volatileMemory)(nil)

// clone shares no map, list, or time with the stored row.
func (p EnvironmentProposal) clone() EnvironmentProposal {
	var payload EnvironmentProposalPayload
	// Encoding and decoding one of these payloads always succeeds.
	_ = json.Unmarshal(core.JSONPayload(p.Payload), &payload)
	p.Payload = payload
	if p.DecidedAt != nil {
		at := *p.DecidedAt
		p.DecidedAt = &at
	}
	return p
}

func (m *volatileMemory) environmentProposalViewLocked(p EnvironmentProposal) (EnvironmentProposalView, error) {
	repositories, err := m.environmentRepositoriesLocked(p.WorkspaceID)
	if err != nil {
		return EnvironmentProposalView{}, err
	}
	return EnvironmentProposalView{
		Environments: m.environmentsLocked(p.WorkspaceID, EnvironmentListQuery{}),
		Keys:         m.environmentKeysLocked(p.WorkspaceID)[p.EnvironmentID],
		Repositories: repositories,
	}, nil
}

// CreateEnvironmentProposal implements EnvironmentProposalStore.
func (m *volatileMemory) CreateEnvironmentProposal(ctx context.Context, in EnvironmentProposalInput) (EnvironmentProposal, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return EnvironmentProposal{}, false, err
	}
	p, err := PrepareEnvironmentProposal(ctx, workspaceOrDefault(ctx, ""), in)
	if err != nil {
		return EnvironmentProposal{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryScopedKey{workspace: p.WorkspaceID, id: p.ID}
	if stored, ok := m.environmentState.proposals[key]; ok {
		stored, err = p.Repeat(stored.clone())
		return stored, false, err
	}
	view, err := m.environmentProposalViewLocked(p)
	if err != nil {
		return EnvironmentProposal{}, false, err
	}
	if p, err = p.Pin(view); err != nil {
		return EnvironmentProposal{}, false, err
	}
	m.environmentState.proposals[key] = p.clone()
	m.appendEventLocked(ctx, EnvironmentProposalEvent(p))
	return p, true, nil
}

// ListEnvironmentProposals implements EnvironmentProposalStore.
func (m *volatileMemory) ListEnvironmentProposals(ctx context.Context, query EnvironmentProposalQuery) (EnvironmentProposalPage, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return EnvironmentProposalPage{}, ErrWorkspaceRequired
	}
	query = query.Normalized()
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := []EnvironmentProposal{}
	for key, row := range m.environmentState.proposals {
		if key.workspace == workspace && (query.State == "" || row.State == query.State) {
			rows = append(rows, row.clone())
		}
	}
	slices.SortFunc(rows, func(a, b EnvironmentProposal) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	start := min(query.Offset, len(rows))
	return EnvironmentProposalPage{Items: rows[start:min(start+query.Limit, len(rows))], Total: len(rows)}, nil
}

// GetEnvironmentProposal implements EnvironmentProposalStore.
func (m *volatileMemory) GetEnvironmentProposal(ctx context.Context, id string) (EnvironmentProposal, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return EnvironmentProposal{}, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.environmentState.proposals[memoryScopedKey{workspace: workspace, id: id}]
	if !ok {
		return EnvironmentProposal{}, ErrEnvironmentProposalNotFound
	}
	return p.clone(), nil
}

// DecideEnvironmentProposal implements EnvironmentProposalStore. Each locked
// write checks everything before it stores anything, so a refused effect leaves
// the proposal pending.
func (m *volatileMemory) DecideEnvironmentProposal(ctx context.Context, decision EnvironmentProposalDecision) (EnvironmentProposalOutcome, error) {
	if _, err := RequireActor(ctx); err != nil {
		return EnvironmentProposalOutcome{}, err
	}
	actor, decision, err := PrepareEnvironmentProposalDecision(ctx, decision)
	if err != nil {
		return EnvironmentProposalOutcome{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return EnvironmentProposalOutcome{}, ErrWorkspaceRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryScopedKey{workspace: workspace, id: decision.ProposalID}
	stored, ok := m.environmentState.proposals[key]
	if !ok {
		return EnvironmentProposalOutcome{}, ErrEnvironmentProposalNotFound
	}
	view, err := m.environmentProposalViewLocked(stored)
	if err != nil {
		return EnvironmentProposalOutcome{}, err
	}
	decided, changed, err := stored.clone().Decide(actor, decision, view)
	if err != nil || !changed {
		return EnvironmentProposalOutcome{EnvironmentProposal: decided}, err
	}
	outcome, err := decided.Apply(EnvironmentProposalEffects{
		Create: func(input EnvironmentInput) (Environment, error) {
			record, err := m.createEnvironmentLocked(ctx, actor, workspace, input)
			return record.Environment, err
		},
		Update: func(id string, patch EnvironmentPatch) error {
			_, err := m.updateEnvironmentLocked(ctx, workspace, id, patch)
			return err
		},
		Issue: func(id, label string) (IssuedEnvironmentKey, error) {
			return m.issueEnvironmentKeyLocked(ctx, actor, workspace, id, label)
		},
		Revoke: func(id, keyID string) error { return m.revokeEnvironmentKeyLocked(ctx, workspace, id, keyID) },
	})
	if err != nil {
		return EnvironmentProposalOutcome{}, err
	}
	m.environmentState.proposals[key] = outcome.EnvironmentProposal.clone()
	m.appendEventLocked(ctx, EnvironmentProposalEvent(outcome.EnvironmentProposal))
	return outcome, nil
}
