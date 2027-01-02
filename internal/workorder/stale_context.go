package workorder

import (
	"context"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// staleContextClaimRefusalText says why an order is not claimable under the
// block policy.
const staleContextClaimRefusalText = "Documents or decisions this task relies on changed. This workspace blocks claims until a person who may decide gates updates the saved versions or attaches a replacement plan."

// staleContextAdmission refuses a first delivery claim of a stale task under
// the block policy before the claim prepares a branch or writes anything. The
// store checks again inside the claim transaction.
func staleContextAdmission(ctx context.Context, st store.Store, order core.WorkOrder) error {
	if !core.StaleContextDeliveryStage(order.Stage) {
		return nil
	}
	setting, err := st.GetStaleContextPolicy(ctx)
	if err != nil || setting.Policy != core.StaleContextBlock {
		return err
	}
	found, err := st.StaleContextForTasks(ctx, []string{order.TaskID})
	if err != nil {
		return err
	}
	if stale, ok := found[order.TaskID]; ok {
		return store.StaleContextBlockedRefusal(order, stale)
	}
	return nil
}

// ProjectStaleContext sets each order's stale context: the current
// difference of a task that no delivery claim has taken yet, or the
// difference that the first delivery claim saw. Under the block policy a
// queued delivery order of a stale task is not claimable. It reads each task
// once.
func ProjectStaleContext(ctx context.Context, st store.Store, orders []core.WorkOrder) error {
	if len(orders) == 0 {
		return nil
	}
	ids := []string{}
	seen := map[string]bool{}
	for _, order := range orders {
		if !seen[order.TaskID] {
			seen[order.TaskID] = true
			ids = append(ids, order.TaskID)
		}
	}
	found, err := st.StaleContextForTasks(ctx, ids)
	if err != nil {
		return err
	}
	// Only a delivery order that has been claimed can carry a claim record.
	claimedTasks := []string{}
	seenClaimed := map[string]bool{}
	for _, order := range orders {
		if _, stale := found[order.TaskID]; stale || seenClaimed[order.TaskID] || !core.StaleContextDeliveryStage(order.Stage) || (order.AttemptID == "" && order.LastAttemptID == "") {
			continue
		}
		seenClaimed[order.TaskID] = true
		claimedTasks = append(claimedTasks, order.TaskID)
	}
	claims := map[string]*core.StaleContextClaim{}
	for _, id := range claimedTasks {
		record, saved, err := st.StaleContextClaim(ctx, id)
		if err != nil {
			return err
		}
		if saved {
			claims[id] = &record
		}
	}
	for i := range orders {
		order := &orders[i]
		if stale, ok := found[order.TaskID]; ok {
			copied := stale
			order.StaleContext = &copied
			if stale.Policy == core.StaleContextBlock && core.StaleContextDeliveryStage(order.Stage) && order.State == core.WorkOrderQueued {
				order.Claimable = false
				order.ClaimRefusalReason = staleContextClaimRefusalText
			}
			continue
		}
		if record, ok := claims[order.TaskID]; ok && record.WorkOrderID == order.ID {
			copied := *record
			order.StaleContextAtClaim = &copied
		}
	}
	return nil
}

// StaleContextRolePrompt is the role prompt section for an order whose task
// saw stale context. It is empty when there is none.
func StaleContextRolePrompt(order core.WorkOrder) string {
	var changes []core.StaleContextChange
	switch {
	case order.StaleContextAtClaim != nil:
		changes = order.StaleContextAtClaim.Changes
	case order.StaleContext != nil:
		changes = order.StaleContext.Changes
	}
	if len(changes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n# Stale context\n\nDocuments or decisions that this task relies on changed after the task saved them. The work order lists each change in `stale_context` or `stale_context_at_claim`. Read the current confirmed versions before you rely on the plan. When the change conflicts with the approved plan, use `request_plan_revision`. You cannot clear stale context. Only a person who may decide gates can clear it.\n\n")
	for _, change := range changes {
		b.WriteString("- " + store.DescribeStaleContextChange(change) + "\n")
	}
	return b.String()
}
