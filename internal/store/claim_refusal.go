package store

import (
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// WorkOrderAlreadyClaimedCode is the stable code of a claim refused because
// another session holds the order's live lease (req-refusal-next-step AC-1.3).
const WorkOrderAlreadyClaimedCode = "work_order_already_claimed"

// WorkOrderAlreadyClaimed is the refusal of a claim on an order whose live
// lease another session holds. Every backend returns it from its live lease
// check, so the three texts cannot differ. It names the order and its task,
// never the holder's identity, session, or token, and it wraps the earlier
// formatted error (req-refusal-next-step AC-1.1, AC-1.5; DEC-184(1);
// feature-refusal-next-step change 1).
func WorkOrderAlreadyClaimed(order core.WorkOrder) error {
	return core.NewRefusal(
		fmt.Errorf("work order %s is already claimed", order.ID),
		WorkOrderAlreadyClaimedCode,
		"Work order "+order.ID+" already has a live claim.",
		"The current agent keeps the lease.",
		TaskStatusStep(order.TaskID),
	)
}

// TaskStatusStep is the next step that sends the caller to the task status
// read, which states what the task waits for and who acts next
// (feature-refusal-next-step; component-next-action).
func TaskStatusStep(taskID string) *core.RefusalStep {
	return &core.RefusalStep{
		Actor:   core.RefusalThisAgent,
		Text:    "Read the task status.",
		Tool:    `get_task_status({"task_id":"` + taskID + `"})`,
		Command: "conveyor task status " + taskID,
	}
}
