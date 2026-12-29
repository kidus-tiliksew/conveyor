package store

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// SingleStore has no check on the stored value, so a value from a newer server
// can reach the projection. It counts as Ask at its own level and never falls
// through to a parent that allows more.
func TestProjectDecisionModeFailsClosedOnUnknownValue(t *testing.T) {
	modes := core.DecisionModes{Task: "free", Crate: core.DecisionModeProductOnly, Workspace: core.DecisionModeAuto}
	task := ProjectDecisionMode(DecisionModeTask, modes)
	if task.Mode == nil || *task.Mode != core.DecisionModeAsk || task.EffectiveMode != core.DecisionModeAsk || task.Source != "task" {
		t.Errorf("unknown task value = %+v, want Ask from the task", task)
	}
	modes.Task, modes.Crate = "", "free"
	if got := ProjectDecisionMode(DecisionModeTask, modes); got.Mode != nil || got.EffectiveMode != core.DecisionModeAsk || got.Source != "crate" {
		t.Errorf("unknown crate value = %+v, want Ask from the crate", got)
	}
}
