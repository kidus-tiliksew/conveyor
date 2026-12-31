package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

var _ VerificationKitProposalStore = (*volatileMemory)(nil)

// clone shares no list, bytes or time with the stored row.
func (p VerificationKitProposal) clone() VerificationKitProposal {
	p.Targets, p.Kit = slices.Clone(p.Targets), slices.Clone(p.Kit)
	if p.DecidedAt != nil {
		at := *p.DecidedAt
		p.DecidedAt = &at
	}
	return p
}

// CreateVerificationKitProposal implements VerificationKitProposalStore.
func (m *volatileMemory) CreateVerificationKitProposal(ctx context.Context, in VerificationKitProposalInput) (VerificationKitProposal, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return VerificationKitProposal{}, false, err
	}
	p, err := PrepareVerificationKitProposal(ctx, workspaceOrDefault(ctx, ""), in)
	if err != nil {
		return VerificationKitProposal{}, false, err
	}
	m.lock()
	defer m.unlock()
	if _, ok := m.workspaces[p.WorkspaceID]; !ok {
		return VerificationKitProposal{}, false, fmt.Errorf("%w: workspace %s", ErrNotFound, p.WorkspaceID)
	}
	key := memoryScopedKey{workspace: p.WorkspaceID, id: p.ID}
	if stored, ok := m.kitProposals[key]; ok {
		return stored.clone(), false, nil
	}
	if m.kitProposals == nil {
		m.kitProposals = map[memoryScopedKey]VerificationKitProposal{}
	}
	m.kitProposals[key] = p.clone()
	m.appendEventLocked(ctx, VerificationKitProposalEvent(p))
	return p, true, nil
}

// kitProposalRows returns the matching rows of one workspace without their kit
// entries.
func (m *volatileMemory) kitProposalRows(workspace string, match func(VerificationKitProposal) bool) []VerificationKitProposal {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := []VerificationKitProposal{}
	for key, row := range m.kitProposals {
		if key.workspace == workspace && match(row) {
			row.Kit = nil
			rows = append(rows, row.clone())
		}
	}
	return rows
}

// ListVerificationKitProposals implements VerificationKitProposalStore.
func (m *volatileMemory) ListVerificationKitProposals(ctx context.Context, query VerificationKitProposalQuery) (VerificationKitProposalPage, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return VerificationKitProposalPage{}, ErrWorkspaceRequired
	}
	query = query.Normalized()
	rows := m.kitProposalRows(workspace, func(p VerificationKitProposal) bool {
		return (query.State == "" || p.State == query.State) && (query.Repository == "" || p.Repository == query.Repository)
	})
	slices.SortFunc(rows, func(a, b VerificationKitProposal) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	start := min(query.Offset, len(rows))
	return VerificationKitProposalPage{Items: rows[start:min(start+query.Limit, len(rows))], Total: len(rows)}, nil
}

// GetVerificationKitProposal implements VerificationKitProposalStore.
func (m *volatileMemory) GetVerificationKitProposal(ctx context.Context, id string) (VerificationKitProposal, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return VerificationKitProposal{}, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.kitProposals[memoryScopedKey{workspace: workspace, id: id}]
	if !ok {
		return VerificationKitProposal{}, VerificationKitProposalNotFound(id)
	}
	return p.clone(), nil
}

// DecideVerificationKitProposal implements VerificationKitProposalStore. The
// store mutex holds the state check, the decision and its event together.
func (m *volatileMemory) DecideVerificationKitProposal(ctx context.Context, decision VerificationKitDecision) (VerificationKitProposal, error) {
	if _, err := RequireActor(ctx); err != nil {
		return VerificationKitProposal{}, err
	}
	actor, err := PrepareVerificationKitDecision(ctx, decision)
	if err != nil {
		return VerificationKitProposal{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return VerificationKitProposal{}, ErrWorkspaceRequired
	}
	m.lock()
	defer m.unlock()
	key := memoryScopedKey{workspace: workspace, id: decision.ProposalID}
	stored, ok := m.kitProposals[key]
	if !ok {
		return VerificationKitProposal{}, VerificationKitProposalNotFound(decision.ProposalID)
	}
	decided, changed, err := stored.clone().Decide(actor, decision)
	if err != nil || !changed {
		return decided, err
	}
	if decided.State == VerificationKitApproved {
		documents := []VerificationKitDocument{}
		for _, ref := range VerificationKitDocumentRefs(decided.Targets) {
			documents = append(documents, m.kitDocumentLocked(workspace, ref))
		}
		if err := decided.CheckVerificationKitTargets(documents); err != nil {
			return VerificationKitProposal{}, err
		}
	}
	m.kitProposals[key] = decided.clone()
	m.appendEventLocked(ctx, VerificationKitProposalEvent(decided))
	return decided, nil
}

// kitDocumentLocked reads a pinned document under the mutex that every document
// write also holds.
func (m *volatileMemory) kitDocumentLocked(workspace string, ref VerificationKitDocumentRef) VerificationKitDocument {
	key := memoryScopedKey{workspace: workspace, id: ref.ID}
	if ref.Kind == verification.PinSystemDesign {
		if doc, ok := m.systemDesigns[key]; ok {
			return SystemDesignKitDocument(doc, m.systemDesignVersions[key])
		}
	} else if doc, ok := m.requirements[key]; ok {
		return RequirementKitDocument(doc, m.requirementVersions[key])
	}
	return VerificationKitDocument{}
}

// ApprovedVerificationKits implements VerificationKitProposalStore.
func (m *volatileMemory) ApprovedVerificationKits(ctx context.Context, repository string, kits []VerificationKitRef) (map[VerificationKitRef]VerificationKitProposal, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return nil, ErrWorkspaceRequired
	}
	return LatestVerificationKitApprovals(kits, m.kitProposalRows(workspace, func(p VerificationKitProposal) bool {
		return p.State == VerificationKitApproved && p.Repository == repository
	})), nil
}

// ApprovedVerificationKitBaseline implements VerificationKitProposalStore.
func (m *volatileMemory) ApprovedVerificationKitBaseline(ctx context.Context, repository string) ([]VerificationKitProposal, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return nil, ErrWorkspaceRequired
	}
	return SortVerificationKitBaseline(m.kitProposalRows(workspace, func(p VerificationKitProposal) bool {
		return p.State == VerificationKitApproved && p.Repository == repository
	})), nil
}

// MergedVerificationKitChanges implements VerificationKitProposalStore.
func (m *volatileMemory) MergedVerificationKitChanges(ctx context.Context, repository string) ([]VerificationKitChangeApproval, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return nil, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := []MergedKitChange{}
	for id, task := range m.tasks {
		if task.Workspace != workspace || task.State != core.TaskMerged {
			continue
		}
		for _, event := range m.events[id] {
			if event.Kind == VerificationKitChangeApprovedEvent {
				rows = append(rows, MergedKitChange{event, task.ApprovedHeadSHA, task.ReviewedHeadSHA})
			}
		}
	}
	slices.SortFunc(rows, func(a, b MergedKitChange) int {
		return cmp.Or(a.Event.At.Compare(b.Event.At), cmp.Compare(a.Event.ID, b.Event.ID))
	})
	return MergedKitChangeApprovals(repository, rows), nil
}
