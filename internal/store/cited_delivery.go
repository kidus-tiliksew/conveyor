package store

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// DeliveryDesigns is the body-free live authority that a renewal, an
// acknowledgement, or a refresh shows for an implement order.
// ConfirmedDecisions counts the confirmed decisions, and HasDecisions also
// counts superseded ones.
type DeliveryDesigns struct {
	Designs            []core.GovernanceDesignContext
	ConfirmedDecisions int
	HasDecisions       bool
}

// DeliveryAuthority is the identity of an order's pinned authority. A nil
// field means that the order pinned nothing there, and an empty one means that
// it pinned an empty set. Element order is not part of the contract.
type DeliveryAuthority struct {
	Requirements []core.ServedRequirementContext
	Governance   *core.GovernanceSnapshot
}

// LapsedLeaseRefuser is a store that refuses every claim that finds a lapsed
// lease: it saves the expiry, and the next claim gets the order. The memory
// store grants such a claim at once and does not implement this.
type LapsedLeaseRefuser interface {
	RefusesLapsedLease() bool
}

type memoryClaimDeliveryKey struct{ workspace, workOrderID, attemptID string }

// ValidateClaimDelivery refuses a record that no claim can have built. Every
// backend checks it before it writes, because SingleStore checks no
// constraint.
func ValidateClaimDelivery(workOrderID, attemptID string, record core.ClaimDelivery) error {
	if strings.TrimSpace(workOrderID) == "" || strings.TrimSpace(attemptID) == "" {
		return fmt.Errorf("claim delivery record requires a work order and an attempt")
	}
	for _, id := range record.SelectedIDs {
		if !core.IsDecisionID(id) {
			return fmt.Errorf("claim delivery record names an invalid decision %q", id)
		}
	}
	for _, id := range record.DiffDesignIDs {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("claim delivery record names a blank design")
		}
	}
	parent := record.Parent
	if !parent.Present {
		if parent != (core.ParentItemDescriptor{}) {
			return fmt.Errorf("claim delivery record describes an absent parent plan")
		}
		return nil
	}
	if raw, err := hex.DecodeString(parent.Digest); err != nil || len(raw) != 32 || parent.Bytes <= 0 || parent.FenceBytes <= 0 {
		return fmt.Errorf("claim delivery record has an invalid parent plan descriptor")
	}
	return nil
}

// PrepareClaimDelivery selects what one claim lists. A claim transaction calls
// it after it has decided which pin wins, so a sealed or kept pin is never
// judged by the live authority that the caller read. An implement claim pins
// nothing and selects from the live authority. Other stages list no document
// and save only the parent plan descriptor. It returns nil for a claim that
// carries no inputs. When the service read nothing, because nobody could claim
// the order at that moment, and the order became claimable since, the claim
// fails here and the caller repeats it.
func PrepareClaimDelivery(order core.WorkOrder, inputs *core.ClaimDeliveryInputs) (*core.PreparedClaimDelivery, error) {
	if inputs == nil {
		return nil, nil
	}
	if inputs.Skipped {
		return nil, fmt.Errorf("work order %s became claimable during the claim: %w", order.ID, ErrRetryable)
	}
	prepared := &core.PreparedClaimDelivery{ClaimDelivery: core.ClaimDelivery{SelectedIDs: []string{}, DiffDesignIDs: []string{}, Parent: inputs.Parent}}
	var snapshot *core.GovernanceSnapshot
	switch order.Stage {
	case core.StageReview, core.StageVerify:
		snapshot = order.GovernanceSnapshot
	case core.StageImplement:
		snapshot = inputs.Live
	}
	if snapshot == nil {
		return prepared, nil
	}
	references := core.ProjectGovernanceReferences(*snapshot, inputs.Repository, inputs.Provenance, inputs.ChangedPaths)
	prepared.References = &references
	prepared.SelectedIDs = core.SelectClaimDecisionIDs(*snapshot, references.Designs, inputs.Body, inputs.Plan)
	if order.Stage != core.StageReview {
		return prepared, nil
	}
	submitted := make(map[string]bool, len(inputs.Provenance.DiffScoped))
	for _, id := range inputs.Provenance.DiffScoped {
		submitted[id] = true
	}
	for _, design := range references.Designs {
		if design.Group == core.GovernanceDesignDiffScoped && !submitted[design.ID] {
			prepared.DiffDesignIDs = append(prepared.DiffDesignIDs, design.ID)
		}
	}
	return prepared, nil
}

// ClaimGovernanceForTask is GovernanceForTask at the design versions that an
// implement claim delivers. The claim moves each attached design to its
// current version, so the citations must come from that version's text.
func ClaimGovernanceForTask(ctx context.Context, st Store, taskID, repository string) (core.GovernanceSnapshot, error) {
	snapshot, err := GovernanceForTask(ctx, st, taskID, repository)
	if err != nil {
		return snapshot, err
	}
	events, err := st.ListTaskContextEvents(ctx, taskID)
	if err != nil {
		return snapshot, err
	}
	_, attached := ActiveTaskContextReferences(events)
	for i, design := range snapshot.Designs {
		if _, ok := attached[design.ID]; !ok {
			continue
		}
		document, err := st.GetSystemDesign(ctx, design.ID)
		if err != nil {
			return snapshot, err
		}
		if document.CurrentVersion <= design.Version {
			continue
		}
		version, err := st.GetSystemDesignVersion(ctx, design.ID, document.CurrentVersion)
		if err != nil {
			return snapshot, err
		}
		design.Version, design.Content, design.PinnedAtAttachment = version.Version, version.Content, false
		design.Governs = append([]core.GovernedScope(nil), version.Governs...)
		snapshot.Designs[i] = design
	}
	return snapshot, nil
}

// GetClaimDelivery returns what the named attempt's claim saved. False means
// that the claim saved nothing, because an older server made it.
func (m *memory) GetClaimDelivery(ctx context.Context, workOrderID, attemptID string) (core.ClaimDelivery, bool, error) {
	workspace, bound := WorkspaceFromContext(ctx)
	if !bound {
		return core.ClaimDelivery{}, false, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, ok := m.claimDeliveries[memoryClaimDeliveryKey{workspace, workOrderID, attemptID}]
	if !ok {
		return core.ClaimDelivery{}, false, nil
	}
	return record.Clone(), true, nil
}

// GetDeliveryTask copies only the fields that the durable backends select.
func (m *memory) GetDeliveryTask(ctx context.Context, id string) (core.Task, error) {
	workspace, bound := WorkspaceFromContext(ctx)
	if !bound {
		return core.Task{}, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored, ok := m.tasks[id]
	if !ok || stored.Workspace != workspace {
		return core.Task{}, fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	task := core.Task{ID: stored.ID, Workspace: stored.Workspace, Repo: stored.Repo, ParentTaskID: stored.ParentTaskID, OriginSpecVersion: stored.OriginSpecVersion, OriginSubID: stored.OriginSubID}
	for dependency := range m.dependencies[id] {
		if _, exists := m.tasks[dependency]; exists {
			task.Dependencies = append(task.Dependencies, core.TaskRelation{ID: dependency})
		}
	}
	sort.Slice(task.Dependencies, func(i, j int) bool { return task.Dependencies[i].ID < task.Dependencies[j].ID })
	return task, nil
}

// GetLiveDeliveryMetadata projects the designs and decisions under one read
// hold.
func (m *memory) GetLiveDeliveryMetadata(ctx context.Context, repository string, attached map[string]int) (DeliveryDesigns, error) {
	workspace, bound := WorkspaceFromContext(ctx)
	if !bound {
		return DeliveryDesigns{}, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	heads := []core.GovernanceDesignContext{}
	pinned := []core.GovernanceDesignContext{}
	for key, document := range m.systemDesigns {
		if key.workspace != workspace {
			continue
		}
		versions := m.systemDesignVersions[key]
		reference := core.GovernanceDesignContext{ID: document.ID, Title: document.Title, Version: document.CurrentVersion, Archived: document.Archived, SupersededBy: append([]string(nil), document.SupersededBy...)}
		if document.CurrentVersion > 0 && document.CurrentVersion <= len(versions) && !document.Archived &&
			core.GovernsRepositoryPaths(versions[document.CurrentVersion-1].Governs, repository) {
			heads = append(heads, core.GovernanceDesignContext{ID: reference.ID, Title: reference.Title, Version: reference.Version})
		}
		if version, ok := attached[document.ID]; ok {
			if version < 1 || version > len(versions) {
				return DeliveryDesigns{}, fmt.Errorf("%w: system design %s has no version %d", ErrNotFound, document.ID, version)
			}
			reference.Version = version
			pinned = append(pinned, reference)
		}
	}
	result := DeliveryDesigns{Designs: MergeDeliveryDesigns(heads, pinned)}
	for key, decision := range m.decisions {
		if key.workspace != workspace {
			continue
		}
		result.ConfirmedDecisions, result.HasDecisions = CountDeliveryDecision(decision.Status, 1, result.ConfirmedDecisions, result.HasDecisions)
	}
	return result, nil
}

// MergeDeliveryDesigns puts each attached design in place of the repository's
// version of it, as GovernanceForTask does, and marks one that is older than
// the repository's version.
func MergeDeliveryDesigns(heads, attached []core.GovernanceDesignContext) []core.GovernanceDesignContext {
	byID := make(map[string]core.GovernanceDesignContext, len(heads)+len(attached))
	for _, design := range heads {
		byID[design.ID] = design
	}
	for _, design := range attached {
		if head, governs := byID[design.ID]; governs && head.Version > design.Version {
			design.PinnedAtAttachment = true
		}
		byID[design.ID] = design
	}
	merged := make([]core.GovernanceDesignContext, 0, len(byID))
	for _, design := range byID {
		// A backend can read no successor as an empty list, which is the same
		// fact as none.
		design.SupersededBy = append([]string(nil), design.SupersededBy...)
		merged = append(merged, design)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].ID < merged[j].ID })
	return merged
}

// CountDeliveryDecision adds count decisions of one status to a running total
// and reports whether any confirmed or superseded decision was seen.
func CountDeliveryDecision(status core.DecisionStatus, count, confirmed int, seen bool) (int, bool) {
	switch status {
	case core.DecisionConfirmed:
		return confirmed + count, seen || count > 0
	case core.DecisionSuperseded:
		return confirmed, seen || count > 0
	}
	return confirmed, seen
}

// GetDeliveryAuthority projects the stored pins as the durable backends
// project them in SQL.
func (m *memory) GetDeliveryAuthority(ctx context.Context, workOrderID string) (DeliveryAuthority, error) {
	// GetWorkOrder checks a bound workspace and accepts a missing one.
	if _, bound := WorkspaceFromContext(ctx); !bound {
		return DeliveryAuthority{}, ErrWorkspaceRequired
	}
	order, err := m.GetWorkOrder(ctx, workOrderID)
	if err != nil {
		return DeliveryAuthority{}, err
	}
	var authority DeliveryAuthority
	if order.ServedRequirementSnapshot != nil {
		authority.Requirements = make([]core.ServedRequirementContext, 0, len(order.ServedRequirementSnapshot))
		for _, requirement := range order.ServedRequirementSnapshot {
			authority.Requirements = append(authority.Requirements, core.ServedRequirementContext{ID: requirement.ID, Title: requirement.Title, Version: requirement.Version, Archived: requirement.Archived})
		}
	}
	if order.GovernanceSnapshot != nil {
		authority.Governance = &core.GovernanceSnapshot{Designs: make([]core.GovernanceDesignContext, 0, len(order.GovernanceSnapshot.Designs))}
		for _, design := range order.GovernanceSnapshot.Designs {
			authority.Governance.Designs = append(authority.Governance.Designs, core.GovernanceDesignContext{ID: design.ID, Title: design.Title, Version: design.Version})
		}
	}
	return authority, nil
}
