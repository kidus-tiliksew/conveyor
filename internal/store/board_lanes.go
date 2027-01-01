package store

import "github.com/kidus-tiliksew/conveyor/internal/core"

// BoardColumn is a column of the dashboard's Board.
type BoardColumn string

// The Board columns, with the keys the dashboard and the board reads use.
const (
	ColumnTriage    BoardColumn = "triage"
	ColumnPlan      BoardColumn = "spec"
	ColumnImplement BoardColumn = "implement"
	ColumnVerify    BoardColumn = "verify"
	ColumnReview    BoardColumn = "review"
	ColumnMerge     BoardColumn = "merge"
	ColumnCompleted BoardColumn = "done"
)

// BoardColumnFor returns the Board column of a task. The board reads and the
// notification emails both call it, so an email names the column that holds
// the task's card:
//
//   - A merged or closed task is in Completed, whatever its next action says.
//   - A next-action kind of merge_approval, merge_execution, check_hold,
//     merge_conflict, or merging is in Merge, because the change is finished
//     and only its merge is open.
//   - A next-action kind of parked or dispatch_exhausted is in Triage, because
//     no stage will run until a person acts.
//   - Otherwise the stage decides. A queued or running task is about to enter
//     its next stage, so that stage comes before the latest one. A task in any
//     other state waits on the stage it was last in, so the latest stage comes
//     first. An empty stage reads the other one.
//   - A stage outside spec, implement, verify, review, and merge is Triage.
//
// latest returns the latest stage. It can cost a store read, so the rule calls
// it only when the stage decides and the next stage does not settle it alone.
func BoardColumnFor(state core.TaskState, nextStage core.Stage, kind string, latest func() (core.Stage, error)) (BoardColumn, error) {
	if core.TaskTerminal(state) {
		return ColumnCompleted, nil
	}
	switch kind {
	case "merge_approval", "merge_execution", "check_hold", "kit_change", "merge_conflict", "merging":
		return ColumnMerge, nil
	case "parked", "dispatch_exhausted":
		return ColumnTriage, nil
	}
	stage := nextStage
	if (state != core.TaskQueued && state != core.TaskRunning) || stage == "" {
		read, err := latest()
		if err != nil {
			return "", err
		}
		if read != "" {
			stage = read
		}
	}
	switch stage {
	case core.StageSpec:
		return ColumnPlan, nil
	case core.StageImplement:
		return ColumnImplement, nil
	case core.StageVerify:
		return ColumnVerify, nil
	case core.StageReview:
		return ColumnReview, nil
	case core.StageMerge:
		return ColumnMerge, nil
	}
	return ColumnTriage, nil
}
