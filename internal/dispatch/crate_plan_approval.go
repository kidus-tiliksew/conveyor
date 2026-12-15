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
// plan-revision gate.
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
	if result.LegacyGate {
		return d.approveLegacyCratePlan(ctx, request)
	}
	if !result.Approved {
		return false, nil
	}
	if result.AtGate && !d.Store.IsDurable() {
		// The durable backends committed the dispatch intent with the
		// transition. A task that triage has not finished is already queued
		// for triage, so it needs no second intent.
		d.Enqueue(ctx, taskID)
	}
	return true, d.queueApprovedIssue(ctx, result.Task, core.SpecVersion{TaskID: taskID, Version: result.Version})
}

// approveLegacyCratePlan approves a legacy materializing version at the
// plan_approval gate through the single-task path, because only that path
// creates the version's child tasks. It judges the member again under the
// task's side-effect lock.
func (d *Dispatcher) approveLegacyCratePlan(ctx context.Context, request store.CratePlanApprovalRequest) (approved bool, err error) {
	err = d.withTaskSideEffectLock(ctx, request.TaskID, func(ctx context.Context) error {
		task, err := d.Store.GetTask(ctx, request.TaskID)
		if err != nil {
			return err
		}
		spec, hasPlan, err := d.Store.GetLatestSpecVersion(ctx, request.TaskID)
		if err != nil {
			return err
		}
		if atGate, approve := store.CratePlanApprovalFor(task, request.CrateID, spec, hasPlan); !approve || !atGate {
			return nil
		}
		if err := d.approvePlanAtGate(ctx, task, spec, &approved); err != nil {
			return err
		}
		return d.Store.CreateIntervention(ctx, request.Intervention)
	})
	return approved, err
}
