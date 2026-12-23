package core

import (
	"errors"
	"testing"
)

// TestLifecycleRulesEdges names the target of six edges that only the table
// states (component-task-lifecycle).
func TestLifecycleRulesEdges(t *testing.T) {
	for _, row := range []struct {
		name    string
		from    TaskState
		command TaskCommand
		to      TaskState
	}{
		{"queued merge.recover", TaskQueued, TaskMergeRecover, TaskMerged},
		{"running merge.recover", TaskRunning, TaskMergeRecover, TaskMerged},
		{"queued blueprint.close", TaskQueued, TaskBlueprintClose, TaskClosed},
		{"awaiting stage.bounce_limit", TaskAwaiting, TaskStageBounceLimit, TaskAwaiting},
		{"awaiting intervention.adjudicate_findings", TaskAwaiting, TaskInterventionAdjudicateFindings, TaskQueued},
		{"running gate.finding_dispute", TaskRunning, TaskGateFindingDispute, TaskAwaiting},
	} {
		t.Run(row.name, func(t *testing.T) {
			if got := taskLifecycleTable[string(row.from)][string(row.command)]; got != string(row.to) {
				t.Errorf("%s: table target=%q, want %s", row.name, got, row.to)
			}
			if got, err := TransitionTask(row.from, row.command); err != nil || got != row.to {
				t.Errorf("%s: got %q err=%v, want %s", row.name, got, err, row.to)
			}
		})
	}
}

// TestLifecycleRulesTerminal gives every command of the table to merged and
// closed. Each command is one that a live state accepts, so a refusal is the
// terminal state's own.
func TestLifecycleRulesTerminal(t *testing.T) {
	accepted := map[TaskCommand]TaskState{}
	commands := map[TaskCommand]bool{}
	for _, from := range TaskStates() {
		for _, alternative := range TaskTransitionAlternatives(from) {
			command := TaskCommand(alternative.Command)
			commands[command] = true
			if !TaskTerminal(from) {
				accepted[command] = from
			}
		}
	}
	if len(commands) == 0 {
		t.Fatal("the lifecycle table holds no command")
	}
	for command := range commands {
		from, ok := accepted[command]
		if !ok {
			t.Errorf("no live state accepts %s", command)
		} else if to, err := TransitionTask(from, command); err != nil || to == "" {
			t.Errorf("%s + %s: got %q err=%v, want a target", from, command, to, err)
		}
		for _, terminal := range []TaskState{TaskMerged, TaskClosed} {
			to, err := TransitionTask(terminal, command)
			var invalid *ErrInvalidTransition
			if !errors.As(err, &invalid) || to != "" {
				t.Errorf("terminal accepted command: %s + %s: got %q err=%v, want no target and an invalid transition", terminal, command, to, err)
			}
		}
	}
}

// TestLifecycleRulesWrongGate applies the merge act at every gate. Only the
// merge approval gate takes it.
func TestLifecycleRulesWrongGate(t *testing.T) {
	if to, err := TransitionGateMerge(TaskAwaiting, GateKindMergeApproval); err != nil || to != TaskMerged {
		t.Fatalf("%s: got %q err=%v, want %s", GateKindMergeApproval, to, err, TaskMerged)
	}
	for _, gate := range []GateKind{GateKindPlanApproval, GateKindReviewBounceLimit, GateKindPlanRevision, GateKindFindingDispute, GateKindJobFailure, ""} {
		to, err := TransitionGateMerge(TaskAwaiting, gate)
		var invalid *ErrInvalidTransition
		if !errors.As(err, &invalid) || invalid.Command != string(TaskInterventionMerge) || to != "" {
			t.Errorf("wrong gate merged: %q: got %q err=%v, want no target and an invalid transition", gate, to, err)
		}
	}
}
