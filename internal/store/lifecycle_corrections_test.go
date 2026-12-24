package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestLifecycleCorrectionAtomicBatch: when a later correction of the run is
// refused, the earlier one is not stored either.
func TestLifecycleCorrectionAtomicBatch(t *testing.T) {
	m := NewVolatileBackend().(*volatileMemory).memory
	const workspace = "corrections"
	ctx := WithWorkspace(WithActor(context.Background(), SystemActor("startup-check")), workspace)
	for _, id := range []string{"first", "second"} {
		if err := m.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, State: core.TaskRunning}); err != nil {
			t.Fatal(err)
		}
		if err := m.AppendEvent(ctx, core.Event{TaskID: id, Kind: "task.state_changed", At: time.Now().UTC(),
			Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskClaiming})}); err != nil {
			t.Fatal(err)
		}
	}
	corrections := func() int {
		t.Helper()
		count := 0
		for _, id := range []string{"first", "second"} {
			events, err := m.ListEvents(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Kind == TaskHistoryCorrected {
					count++
				}
			}
		}
		return count
	}
	refused := errors.New("second correction refused")
	staged := 0
	written, err := m.recordLifecycleHistoryCorrections(ctx, func(pending PendingLifecycleCorrection) (core.Event, error) {
		if staged++; staged == 2 {
			return core.Event{}, refused
		}
		return m.stageLifecycleCorrectionLocked(pending)
	})
	if staged != 2 || written != 0 || !errors.Is(err, refused) {
		t.Fatalf("staged=%d written=%d err=%v, want the second of two refused", staged, written, err)
	}
	if got := corrections(); got != 0 {
		t.Fatalf("a refused batch stored %d corrections", got)
	}
	if written, err = m.RecordLifecycleHistoryCorrections(ctx); err != nil || written != 2 || corrections() != 2 {
		t.Fatalf("run without the refusal: written=%d stored=%d err=%v, want 2", written, corrections(), err)
	}
}
