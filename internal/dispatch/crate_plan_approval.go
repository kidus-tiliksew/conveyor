package dispatch

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ApproveCratePlan approves the plan of taskID as a member of crateID, with
// reason as the operator's comment (req-task-plan-state AC-3.6). The store
// reads membership, the plan state, the gate, and the latest plan version
// again in the approving transaction, so this act never reaches a merge or
// plan-revision gate. That transaction also leaves the gate, records the
// intervention, and creates the children of a legacy version.
//
// approved is true once the approval committed, also when err reports a later
// step that failed. approved false with a nil err is a member with no plan
// awaiting approval, which nothing changed.
func (d *Dispatcher) ApproveCratePlan(ctx context.Context, crateID, taskID, reason string) (approved bool, err error) {
	intervention := core.Intervention{
		TaskID: taskID, Action: core.InterventionApprove,
		ReasonCode: core.CratePlanApprovalReasonCode, Comment: reason,
	}
	latest, hasJob, err := d.Store.GetLatestJob(ctx, taskID)
	if err != nil {
		return false, err
	}
	if hasJob {
		intervention.JobID = latest.ID
	}
	request := store.CratePlanApprovalRequest{TaskID: taskID, CrateID: crateID, Intervention: intervention}
	result, err := taskops.ExecutePlanApproval(ctx, d.Store, taskID, func(ctx context.Context, lease taskops.TaskLease) (store.CratePlanApprovalResult, error) {
		return d.Store.ApproveCratePlanCommand(ctx, lease, request)
	})
	if err != nil {
		return false, err
	}
	if !result.Approved {
		return false, nil
	}
	if !d.Store.IsDurable() {
		// The durable backends committed each dispatch intent with the
		// approval. A task that triage has not finished is already queued
		// for triage, so it needs no second intent.
		if result.AtGate {
			d.Enqueue(ctx, taskID)
		}
		for _, childID := range result.CreatedChildIDs {
			d.Enqueue(ctx, childID)
		}
	}
	// Publication is the one step after the commit. Its failure never holds
	// the approved task, and ReconcileGitHubLifecycles repairs it.
	return true, d.queueApprovedIssue(ctx, result.Task, core.SpecVersion{TaskID: taskID, Version: result.Version})
}
