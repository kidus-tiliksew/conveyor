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

// GetClaimDelivery returns what the named attempt's claim saved. False means
// that the claim saved nothing, because an older server made it.
func (m *memory) GetClaimDelivery(ctx context.Context, workOrderID, attemptID string) (core.ClaimDelivery, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, ok := m.claimDeliveries[memoryClaimDeliveryKey{workspaceOrDefault(ctx, ""), workOrderID, attemptID}]
	if !ok {
		return core.ClaimDelivery{}, false, nil
	}
	return record.Clone(), true, nil
}

// GetDeliveryTask copies only the fields that the durable backends select.
func (m *memory) GetDeliveryTask(ctx context.Context, id string) (core.Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored, ok := m.tasks[id]
	if selected, present := WorkspaceFromContext(ctx); ok && present && selected != "" && stored.Workspace != selected {
		ok = false
	}
	if !ok {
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
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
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
