package store

import (
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestBoardColumnFor(t *testing.T) {
	type row struct {
		state  core.TaskState
		next   core.Stage
		kind   string
		latest core.Stage
		want   BoardColumn
		reads  int
	}
	check := func(t *testing.T, rows []row) {
		t.Helper()
		for _, c := range rows {
			reads := 0
			got, err := BoardColumnFor(c.state, c.next, c.kind, func() (core.Stage, error) { reads++; return c.latest, nil })
			if err != nil || got != c.want || reads != c.reads {
				t.Errorf("state %q next %q kind %q latest %q: column %q after %d latest-stage reads (err %v), want %q after %d", c.state, c.next, c.kind, c.latest, got, reads, err, c.want, c.reads)
			}
		}
	}
	mergeKinds := []string{"merge_approval", "merge_execution", "check_hold", "kit_change", "merge_conflict", "merging"}
	triageKinds := []string{"parked", "dispatch_exhausted"}
	unfinished := []core.TaskState{core.TaskClaiming, core.TaskQueued, core.TaskRunning, core.TaskAwaiting, core.TaskApproved, core.TaskParked}
	if len(unfinished)+2 != len(core.TaskStates()) {
		t.Fatalf("the tables cover %d states of %d", len(unfinished)+2, len(core.TaskStates()))
	}

	t.Run("Terminal", func(t *testing.T) {
		var rows []row
		for _, state := range []core.TaskState{core.TaskMerged, core.TaskClosed} {
			for _, kind := range append(append([]string{"", "terminal", "queued"}, mergeKinds...), triageKinds...) {
				rows = append(rows, row{state, core.StageReview, kind, core.StageImplement, ColumnCompleted, 0})
			}
		}
		// The same kind on an unfinished task reaches its own column.
		rows = append(rows, row{core.TaskAwaiting, core.StageReview, "merge_approval", core.StageImplement, ColumnMerge, 0})
		check(t, rows)
	})
	t.Run("Kinds", func(t *testing.T) {
		var rows []row
		for _, state := range unfinished {
			for _, kind := range mergeKinds {
				rows = append(rows, row{state, core.StageReview, kind, core.StageReview, ColumnMerge, 0})
			}
			for _, kind := range triageKinds {
				rows = append(rows, row{state, core.StageReview, kind, core.StageReview, ColumnTriage, 0})
			}
		}
		// Any other kind, and none at all, leaves the decision to the stage.
		for _, kind := range []string{"", "working", "queued", "plan_approval", "stalled", "terminal", "unheard_of"} {
			rows = append(rows, row{core.TaskRunning, core.StageReview, kind, core.StageImplement, ColumnReview, 0})
		}
		check(t, rows)
	})
	t.Run("Stages", func(t *testing.T) {
		stages := map[core.Stage]BoardColumn{
			core.StageSpec: ColumnPlan, core.StageImplement: ColumnImplement, core.StageVerify: ColumnVerify,
			core.StageReview: ColumnReview, core.StageMerge: ColumnMerge, core.StageTriage: ColumnTriage, "unheard_of": ColumnTriage,
		}
		var rows []row
		for _, state := range unfinished {
			nextFirst := state == core.TaskQueued || state == core.TaskRunning
			for stage, column := range stages {
				if nextFirst {
					rows = append(rows, row{state, stage, "working", core.StageSpec, column, 0}, row{state, "", "working", stage, column, 1})
				} else {
					rows = append(rows, row{state, core.StageSpec, "working", stage, column, 1}, row{state, stage, "working", "", column, 1})
				}
			}
			rows = append(rows, row{state, "", "working", "", ColumnTriage, 1})
		}
		// Two stages that disagree, once for each preference.
		rows = append(rows,
			row{core.TaskRunning, core.StageVerify, "working", core.StageImplement, ColumnVerify, 0},
			row{core.TaskAwaiting, core.StageVerify, "plan_approval", core.StageImplement, ColumnImplement, 1})
		check(t, rows)
	})
	t.Run("Lazy", func(t *testing.T) {
		failed := errors.New("latest stage read failed")
		fail := func() (core.Stage, error) { return core.StageReview, failed }
		for _, c := range []struct {
			state core.TaskState
			next  core.Stage
		}{{core.TaskAwaiting, core.StageImplement}, {core.TaskQueued, ""}} {
			if got, err := BoardColumnFor(c.state, c.next, "working", fail); !errors.Is(err, failed) || got != "" {
				t.Errorf("state %q next %q with a failed latest-stage read = %q, %v, want the read's error", c.state, c.next, got, err)
			}
		}
		// A task that needs no latest stage never meets the failure.
		if got, err := BoardColumnFor(core.TaskQueued, core.StageImplement, "working", fail); err != nil || got != ColumnImplement {
			t.Errorf("queued task with a next stage = %q, %v, want %q", got, err, ColumnImplement)
		}
	})
}
