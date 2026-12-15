package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// CratePlanApprovalRequest asks for the plan approval of one task as a member
// of CrateID. The crate only selects the task: the approval is the same
// per-task act as an approve at the plan_approval gate (req-task-plan-state
// AC-3.6; component-crates invariant 1).
type CratePlanApprovalRequest struct {
	TaskID  string
	CrateID string
	// Intervention is the approve intervention to record. Its actor comes
	// from the context, and the backend stamps its time when it writes it.
	Intervention core.Intervention
}

// CratePlanApprovalResult is the outcome of one member. Approved is false and
// nothing is written when the task, as the transaction reads it, is not a
// member of the crate or has no plan awaiting approval.
type CratePlanApprovalResult struct {
	Approved bool
	// AtGate is true when the approval left the plan_approval gate, so the
	// task is queued for implementation. It is false when triage has not
	// finished, and the task then stays where it stood.
	AtGate bool
	// CreatedChildIDs are the child tasks that a legacy materializing version
	// created in the approving transaction, in decomposition order. A durable
	// backend committed the dispatch intent of each one with the approval. A
	// backend that is not durable leaves the dispatch to the caller.
	CreatedChildIDs []string
	Version         int
	Task            core.Task
}

// SpecApprovalCommittedError reports a materializing plan approval that
// committed, followed by a failed read of a child task after the commit. The
// approval, the children, and their dispatch intents stand. The error text and
// every errors.Is or errors.As match are those of Err.
type SpecApprovalCommittedError struct {
	Err error
}

func (e *SpecApprovalCommittedError) Error() string { return e.Err.Error() }
func (e *SpecApprovalCommittedError) Unwrap() error { return e.Err }

// HydrateMaterializedChildren reads each committed child again for its full
// row. When a read fails it returns every child as the transaction wrote it,
// with *SpecApprovalCommittedError, so the caller can still finish the act.
func HydrateMaterializedChildren(children []core.Task, read func(id string) (core.Task, error)) ([]core.Task, error) {
	hydrated := make([]core.Task, len(children))
	for index, child := range children {
		task, err := read(child.ID)
		if err != nil {
			return children, &SpecApprovalCommittedError{Err: fmt.Errorf("hydrate materialized child %s: %w", child.ID, err)}
		}
		hydrated[index] = task
	}
	return hydrated, nil
}

// PrepareCratePlanApproval validates a request under its lease and fills the
// intervention's actor.
func PrepareCratePlanApproval(ctx context.Context, lease taskops.TaskLease, request CratePlanApprovalRequest) (CratePlanApprovalRequest, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return request, err
	}
	if !lease.ValidForCommand(request.TaskID, taskops.PlanApprovalCommand) {
		return request, fmt.Errorf("taskops lease does not authorize approving the plan of task %s", request.TaskID)
	}
	if strings.TrimSpace(request.CrateID) == "" {
		return request, Refusef("a crate plan approval requires a crate")
	}
	intervention := request.Intervention
	if intervention.Action != core.InterventionApprove || strings.TrimSpace(intervention.ReasonCode) == "" {
		return request, Refusef("a crate plan approval requires an approve intervention with a reason code")
	}
	intervention.TaskID, intervention.ActorID, intervention.ActorRole = request.TaskID, actor.ID, actor.Role
	request.Intervention = intervention
	return request, nil
}

// CratePlanApprovalFor decides what a crate plan approval does to task, whose
// latest plan version is latest. Each backend calls it on the rows it read
// under the task's operation lock, so a member that left the crate, moved to
// another gate, or took another plan act is skipped and never approved
// (req-task-plan-state AC-3.6).
//
//   - At the plan_approval gate the approval leaves the gate.
//   - While triage has not finished, or the task is parked, only the plan
//     state moves, as for an operator's plan_state change there
//     (component-plan-state invariant 4). Triage's proceed then selects
//     implementation from the plan state (component-triage invariant 29).
//   - A legacy materializing version is approved only at the gate, because its
//     approval creates child tasks that start at implementation.
//   - Everywhere else, every other gate included, the task is skipped.
func CratePlanApprovalFor(task core.Task, crateID string, latest core.SpecVersion, hasPlan bool) (atGate, approve bool) {
	if crateID == "" || task.TaskCrateID() != crateID || task.PlanState != core.PlanAwaitingApproval || !hasPlan || latest.Approved {
		return false, false
	}
	if atPlanApprovalGate(task) {
		return true, true
	}
	if latest.LegacyGate {
		return false, false
	}
	switch task.State {
	case core.TaskParked:
		return false, true
	case core.TaskQueued, core.TaskRunning:
		return false, task.NextStage == core.StageTriage
	}
	return false, false
}

// CratePlanApprovalCommand is the lifecycle command an approval at the
// plan_approval gate issues after the version approval moved the plan state.
func CratePlanApprovalCommand() taskops.Command {
	return taskops.Command{Kind: core.TaskInterventionApproveSpec, NextStage: core.StageImplement, ProjectStages: true,
		PlanState: &taskops.PlanStateMove{To: core.PlanCompleted, Cause: core.PlanCausePlanApproved}}
}

// ApproveCratePlanCommand is the memory backend's guarded crate plan
// approval. Membership, the gate, the version, and every write share one hold
// of m.mu, and every check precedes the first write.
func (m *memory) ApproveCratePlanCommand(ctx context.Context, lease taskops.TaskLease, request CratePlanApprovalRequest) (CratePlanApprovalResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return CratePlanApprovalResult{}, err
	}
	return m.approveCratePlan(ctx, lease, request, TaskTitleSecrets{})
}

// ApproveCratePlanCommand reads the stored secrets before the store lock, as
// ApproveSpecVersionAndMaterialize does.
func (m *volatileMemory) ApproveCratePlanCommand(ctx context.Context, lease taskops.TaskLease, request CratePlanApprovalRequest) (CratePlanApprovalResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return CratePlanApprovalResult{}, err
	}
	return m.memory.approveCratePlan(ctx, lease, request, ReadTaskTitleSecrets(ctx, m))
}

func (m *memory) approveCratePlan(ctx context.Context, lease taskops.TaskLease, raw CratePlanApprovalRequest, secrets TaskTitleSecrets) (CratePlanApprovalResult, error) {
	request, err := PrepareCratePlanApproval(ctx, lease, raw)
	if err != nil {
		return CratePlanApprovalResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace, _ := WorkspaceFromContext(ctx)
	task, ok := m.tasks[request.TaskID]
	if !ok || (workspace != "" && task.Workspace != workspace) {
		return CratePlanApprovalResult{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	var latest core.SpecVersion
	versions := m.specs[task.ID]
	if len(versions) > 0 {
		latest = versions[len(versions)-1]
	}
	atGate, approve := CratePlanApprovalFor(task, request.CrateID, latest, len(versions) > 0)
	result := CratePlanApprovalResult{AtGate: atGate, Version: latest.Version, Task: task}
	if !approve {
		return result, nil
	}
	if jobID := request.Intervention.JobID; jobID != "" {
		if job, _, ok := m.findJobLocked(jobID); !ok || job.TaskID != task.ID {
			return CratePlanApprovalResult{}, fmt.Errorf("job %s does not belong to task %s", jobID, task.ID)
		}
	}
	if latest.LegacyGate {
		_, created, err := m.approveSpecVersionAndMaterializeLocked(ctx, task.ID, latest.Version, secrets)
		if err != nil {
			return CratePlanApprovalResult{}, err
		}
		result.CreatedChildIDs = created
		m.finishSpecApprovalLocked(ctx, task.ID, time.Now().UTC())
	} else if err := m.approveSpecVersionLocked(ctx, task.ID, latest.Version); err != nil {
		return CratePlanApprovalResult{}, err
	}
	if atGate {
		if _, err := m.applyTaskCommandLocked(ctx, task.ID, CratePlanApprovalCommand()); err != nil {
			return CratePlanApprovalResult{}, err
		}
	}
	request.Intervention.At = time.Now().UTC()
	if err := m.createInterventionLocked(ctx, request.Intervention); err != nil {
		return CratePlanApprovalResult{}, err
	}
	result.Approved, result.Task = true, m.tasks[task.ID]
	return result, nil
}
