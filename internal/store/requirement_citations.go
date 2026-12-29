package store

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type ServedRequirementsResult struct {
	Requirements []core.ServedRequirementContext
}

// AuthorityBudgetError is a stable fail-closed category. Callers surface it
// through the ordinary needs-attention lifecycle so an operator can raise the
// named workspace limit and redispatch the task.
type AuthorityBudgetError struct {
	TaskID string
	Limit  int
}

func (e *AuthorityBudgetError) Error() string {
	return fmt.Sprintf("served requirement authority for task %s exceeds authority_nodes=%d", e.TaskID, e.Limit)
}

// ServedRequirementsForTask resolves current confirmed requirement authority:
// the requirements that the task's own links in the bounded canonical graph
// name, and every parent of each one up to its root. Unconfirmed and merely
// proposed serves relations project no edge (component-work-orders).
func ServedRequirementsForTask(ctx context.Context, st Store, taskID string, authorityNodes ...int) (ServedRequirementsResult, error) {
	task, err := st.GetTask(ctx, taskID)
	if err != nil {
		return ServedRequirementsResult{}, err
	}
	return ServedRequirementsForDeliveryTask(ctx, st, task, authorityNodes...)
}

// ServedRequirementsForDeliveryTask is ServedRequirementsForTask for a task
// that the caller already read. The walk needs only the task's ID and its
// parent's, so a refresh passes a task without its body.
func ServedRequirementsForDeliveryTask(ctx context.Context, st Store, task core.Task, authorityNodes ...int) (ServedRequirementsResult, error) {
	roots := []core.LineageNode{{Type: core.LineageBlueprint, ID: task.ID}, {Type: core.LineageTask, ID: task.ID}}
	if task.ParentTaskID != "" {
		roots = append(roots, core.LineageNode{Type: core.LineageBlueprint, ID: task.ParentTaskID})
	}
	workspace, _ := WorkspaceFromContext(ctx)
	limit := 256
	if len(authorityNodes) > 0 && authorityNodes[0] > 0 {
		limit = authorityNodes[0]
	}
	// A depth-0 walk examines only the roots' own ranked links, so a
	// requirement's links to other tasks are never read and a requirement
	// that serves many tasks cannot exhaust the budget. Each root examines up
	// to limit links; a root whose own links exceed it fails closed
	// (component-work-orders; component-lineage).
	budget := core.LineageTraversalBudget{MaxDepth: 0, MaxNodes: limit, MaxLinks: limit * 4, Workspace: workspace}.Normalized()
	links, err := st.ListLineageNeighborhood(ctx, roots, budget)
	if err != nil {
		return ServedRequirementsResult{}, err
	}
	walk, err := core.TraverseLineage(links, roots, budget)
	if err != nil {
		return ServedRequirementsResult{}, err
	}
	authorityTruncated := false
	for _, reason := range walk.ExhaustionReasons {
		// At depth 0 only a root can be fan-out truncated, and a cut root
		// prefix may hide a serves edge, so every axis but depth fails closed.
		authorityTruncated = authorityTruncated || reason == "nodes" || reason == "fanout" || reason == "links"
	}
	if authorityTruncated {
		return ServedRequirementsResult{}, &AuthorityBudgetError{TaskID: task.ID, Limit: limit}
	}
	governingBlueprints := map[string]bool{task.ID: true}
	governingTasks := map[string]bool{task.ID: true}
	if task.ParentTaskID != "" {
		governingBlueprints[task.ParentTaskID] = true
	}
	served := servedRequirementWalk{st: st, taskID: task.ID, limit: limit, found: map[string]core.ServedRequirementContext{}}
	seen := map[string]bool{}
	for _, link := range links {
		if link.Kind != "serves" || link.SrcType != core.LineageRequirement || seen[link.SrcID] ||
			!((link.DstType == core.LineageBlueprint && governingBlueprints[link.DstID]) ||
				(link.DstType == core.LineageTask && governingTasks[link.DstID])) {
			continue
		}
		seen[link.SrcID] = true
		if err = served.add(ctx, link.SrcID); err != nil {
			return ServedRequirementsResult{}, err
		}
	}
	result := make([]core.ServedRequirementContext, 0, len(served.found))
	for _, requirement := range served.found {
		result = append(result, requirement)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return ServedRequirementsResult{Requirements: result}, nil
}

// servedRequirementWalk collects the requirements that a task serves directly
// and every parent of each one up to its root. Each requirement counts once
// against the limit, however many children lead to it.
type servedRequirementWalk struct {
	st     Store
	taskID string
	limit  int
	found  map[string]core.ServedRequirementContext
}

// add follows the parent that each current confirmed version names. A directly
// served requirement without a confirmed version is no authority yet and adds
// nothing. A parent that cannot be delivered is an error, because a short
// chain would hide a rule that binds the task.
func (w *servedRequirementWalk) add(ctx context.Context, servedID string) error {
	path := map[string]bool{}
	for id, childID := servedID, ""; id != ""; {
		if path[id] {
			return fmt.Errorf("the parents of requirement %s form a cycle at %s", servedID, id)
		}
		if _, done := w.found[id]; done {
			// An earlier walk already followed this requirement to its root.
			return nil
		}
		if len(w.found) >= w.limit {
			return &AuthorityBudgetError{TaskID: w.taskID, Limit: w.limit}
		}
		requirement, version, err := confirmedRequirement(ctx, w.st, id)
		switch {
		case err != nil && childID == "":
			return err
		case errors.Is(err, ErrNotFound):
			// Callers answer a missing record as an unknown task or order. This
			// one is a broken link, so the error does not carry that category.
			return fmt.Errorf("requirement %s names parent %s, which does not exist", childID, id)
		case err != nil:
			return fmt.Errorf("read parent %s of requirement %s: %w", id, childID, err)
		case !version.Confirmed && childID == "":
			return nil
		case !version.Confirmed:
			return fmt.Errorf("requirement %s names parent %s, which has no confirmed version", childID, id)
		}
		path[id] = true
		w.found[id] = core.ServedRequirementContext{ID: requirement.ID, Title: requirement.Title, Version: version.Version, Statements: append([]core.RequirementStatement(nil), version.Statements...), Archived: requirement.Archived, SupersededBy: append([]string(nil), requirement.SupersededBy...)}
		id, childID = version.ParentID, id
	}
	return nil
}

// confirmedRequirement reads a requirement and its current version. The
// version is empty, and so not confirmed, before a first confirmation.
func confirmedRequirement(ctx context.Context, st Store, id string) (core.Requirement, core.RequirementVersion, error) {
	requirement, err := st.GetRequirement(ctx, id)
	if err != nil || requirement.CurrentVersion <= 0 {
		return requirement, core.RequirementVersion{}, err
	}
	version, err := st.GetRequirementVersion(ctx, requirement.ID, requirement.CurrentVersion)
	return requirement, version, err
}
