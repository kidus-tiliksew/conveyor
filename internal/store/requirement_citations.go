package store

import (
	"context"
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

// ServedRequirementsForTask resolves current confirmed requirement authority
// through the bounded canonical graph used for model context. Unconfirmed and
// merely proposed serves relations project no edge (component-work-orders).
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
	seen := map[string]bool{}
	result := []core.ServedRequirementContext{}
	for _, link := range links {
		if link.Kind != "serves" || link.SrcType != core.LineageRequirement || seen[link.SrcID] ||
			!((link.DstType == core.LineageBlueprint && governingBlueprints[link.DstID]) ||
				(link.DstType == core.LineageTask && governingTasks[link.DstID])) {
			continue
		}
		seen[link.SrcID] = true
		requirement, getErr := st.GetRequirement(ctx, link.SrcID)
		if getErr != nil {
			return ServedRequirementsResult{}, getErr
		}
		if requirement.CurrentVersion <= 0 {
			continue
		}
		version, getErr := st.GetRequirementVersion(ctx, requirement.ID, requirement.CurrentVersion)
		if getErr != nil {
			return ServedRequirementsResult{}, getErr
		}
		if !version.Confirmed {
			continue
		}
		result = append(result, core.ServedRequirementContext{ID: requirement.ID, Title: requirement.Title, Version: version.Version, Statements: append([]core.RequirementStatement(nil), version.Statements...), Archived: requirement.Archived, SupersededBy: append([]string(nil), requirement.SupersededBy...)})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return ServedRequirementsResult{Requirements: result}, nil
}
