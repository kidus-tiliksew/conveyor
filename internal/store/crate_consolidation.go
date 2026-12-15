package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
)

// TaskIntakeBranch is the branch choice of one creation request, before any
// default. Every backend reads it from the creation context: the creating
// transaction checks it under the crate locks, and task.created keeps it as
// the value an idempotent retry compares (req-crates AC-7.8;
// req-task-branch-assignment AC-2.13).
type TaskIntakeBranch struct {
	// Branch is the branch the request stated, or empty when it stated none.
	Branch string
	// Consolidation makes the task the consolidation task of its crate.
	Consolidation bool
}

// Stated reports whether the request stated a branch or a consolidation.
// Every other creation keeps its generated assignment and takes no crate
// branch lock.
func (b TaskIntakeBranch) Stated() bool { return b.Branch != "" || b.Consolidation }

type taskIntakeBranchKey struct{}

// WithTaskIntakeBranch carries the branch choice of the one task about to be
// created. A request that states neither leaves the context unchanged.
func WithTaskIntakeBranch(ctx context.Context, branch TaskIntakeBranch) context.Context {
	if !branch.Stated() {
		return ctx
	}
	return context.WithValue(ctx, taskIntakeBranchKey{}, branch)
}

// TaskIntakeBranchFromContext returns the branch choice the context carries.
func TaskIntakeBranchFromContext(ctx context.Context) TaskIntakeBranch {
	branch, _ := ctx.Value(taskIntakeBranchKey{}).(TaskIntakeBranch)
	return branch
}

// CrateConsolidationError names a crate that already names a consolidation
// task. Intake never replaces that link (req-crates AC-7.8).
type CrateConsolidationError struct{ CrateID, TaskID string }

func (e *CrateConsolidationError) Error() string {
	return fmt.Sprintf("crate %s already names consolidation task %s", e.CrateID, e.TaskID)
}

// TaskIntakeBranchError names a branch that a new task cannot take and why
// (req-task-branch-assignment AC-2.13). Conflict is true when the refusal
// comes from the crates as they stand and not from the name itself.
type TaskIntakeBranchError struct {
	Branch   string
	Reason   string
	Conflict bool
}

func (e *TaskIntakeBranchError) Error() string {
	if e.Branch == "" {
		return e.Reason
	}
	return fmt.Sprintf("branch %s cannot be assigned: %s", e.Branch, e.Reason)
}

// CheckTaskIntakeBranchName refuses a name that is not a legal git branch
// name or that has the form of a generated assignment. It applies to a stated
// branch and to a crate's branch that a consolidation task takes
// (req-task-branch-assignment AC-2.13).
func CheckTaskIntakeBranchName(branch string) error {
	if !gitx.LegalBranchName(branch) {
		return &TaskIntakeBranchError{Branch: branch, Reason: "it is not a legal git branch name"}
	}
	if _, reserved := gitx.DefaultAssignmentTaskID(branch); reserved {
		return &TaskIntakeBranchError{Branch: branch, Reason: "names that start with conveyor/task- are reserved for generated assignments"}
	}
	return nil
}

// ConsolidatedCrateID is the crate whose own branch this task can take: the
// task's crate for a consolidation task, and empty for every other task. The
// crate branch check leaves out exactly that crate, so a branch that any
// second crate also has, open or closed, is refused
// (req-task-branch-assignment AC-2.13).
func (b TaskIntakeBranch) ConsolidatedCrateID(task core.Task) string {
	if !b.Consolidation {
		return ""
	}
	return task.TaskCrateID()
}

// CheckTaskIntakeCrateBranch applies the crate rules of a stated branch
// choice. The HTTP intake runs it for an early answer, and every backend runs
// it again under the locks that hold the crate row and the workspace's crate
// branches. crate is the open crate the task joins, and nil when it joins
// none. heldByCrate reports whether any open or closed crate of the workspace
// other than ConsolidatedCrateID has the task's branch (req-crates AC-7.8;
// req-task-branch-assignment AC-2.13).
func CheckTaskIntakeCrateBranch(intake TaskIntakeBranch, task core.Task, crate *Crate, heldByCrate bool) error {
	if !intake.Stated() {
		return nil
	}
	if intake.Consolidation {
		if crate == nil {
			return &TaskIntakeBranchError{Reason: "consolidation requires crate_id"}
		}
		if crate.ConsolidationTaskID != nil {
			return &CrateConsolidationError{CrateID: crate.ID, TaskID: *crate.ConsolidationTaskID}
		}
		if intake.Branch == "" && (crate.Branch == nil || *crate.Branch != task.Branch) {
			// The branch default came from a read before this check, and the
			// crate's branch changed in between.
			return &TaskIntakeBranchError{Branch: task.Branch, Reason: fmt.Sprintf("the branch of crate %s changed while the task was created; send the request again", crate.ID), Conflict: true}
		}
		if heldByCrate {
			return &TaskIntakeBranchError{Branch: task.Branch, Reason: fmt.Sprintf("a crate other than %s has it", crate.ID), Conflict: true}
		}
		return nil
	}
	if heldByCrate {
		return &TaskIntakeBranchError{Branch: task.Branch, Reason: "it is the branch of a crate, and only that crate's consolidation task can take it", Conflict: true}
	}
	return nil
}

// LinkCrateConsolidationTask returns the crate with the new link and the
// crate.updated payload that records it. The caller writes both in the
// transaction that creates the task (component-crates invariant 8).
func LinkCrateConsolidationTask(crate Crate, taskID string, at time.Time) (Crate, string, json.RawMessage) {
	return ApplyCratePatch(crate, CratePatch{ConsolidationTaskIDSet: true, ConsolidationTaskID: &taskID}, at)
}

type crateConsolidationFaultKey struct{}

// WithCrateConsolidationFault supplies a deterministic failure after a
// creating transaction has written the task and its crate link, for backend
// conformance fixtures. It is an in-process test hook, never a request field.
func WithCrateConsolidationFault(ctx context.Context, fault error) context.Context {
	return context.WithValue(ctx, crateConsolidationFaultKey{}, fault)
}

// CrateConsolidationFault returns the failure a fixture supplied, or nil.
func CrateConsolidationFault(ctx context.Context) error {
	fault, _ := ctx.Value(crateConsolidationFaultKey{}).(error)
	return fault
}

// CheckCrateConsolidationTask refuses the link a crate edit states when the
// edited crate is not open or the task is not a member of it. memberOf is the
// task's current crate in the crate's workspace, read under the membership
// lock, and empty when the workspace has no such task or the task is in no
// crate (req-crates AC-7.8).
func CheckCrateConsolidationTask(next Crate, taskID, memberOf string) error {
	if next.State != CrateOpen {
		return &CrateClosedError{ID: next.ID, Consolidation: true}
	}
	if memberOf != next.ID {
		return &CrateFieldError{Field: "consolidation_task_id", Message: fmt.Sprintf("task %s is not a member of crate %s", taskID, next.ID)}
	}
	return nil
}
