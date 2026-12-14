package taskops_test

// The command plane's Companion wakeup seam (component-companions invariants
// 7 and 8; approved plan, emission points table). Only Perform, Cancel, and
// MergeAtGateWithApproval start the watch at point gate, and only
// TickOrderClock at point clock. MergeAtGate delegates once. Every other
// command starts no Companion watch.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type companionWatchCall struct {
	point, task string
	err         error
	ended       bool
}

func installCompanionRecorder(t *testing.T) *[]*companionWatchCall {
	t.Helper()
	var calls []*companionWatchCall
	taskops.InstallCompanionWatch(func(ctx context.Context, point, taskID string) (context.Context, func(error)) {
		call := &companionWatchCall{point: point, task: taskID}
		calls = append(calls, call)
		return context.WithValue(ctx, watchKey{}, "companion"), func(err error) { call.err, call.ended = err, true }
	})
	t.Cleanup(func() { taskops.InstallCompanionWatch(nil) })
	return &calls
}

// TestCompanionWatchPoints enumerates every Plane command in one table and
// requires the listed point, the write's own result, and no watch at any
// unlisted command.
func TestCompanionWatchPoints(t *testing.T) {
	for _, fail := range []error{nil, errors.New("write refused")} {
		backend := &hookBackend{fail: fail}
		plane := taskops.New(backend)
		ctx := t.Context()
		for _, c := range []struct {
			name  string
			run   func() error
			point string
		}{
			{"Perform", func() error {
				_, err := plane.Perform(ctx, "t1", taskops.Command{Kind: core.TaskStageAdvance})
				return err
			}, taskops.CompanionPointGate},
			{"Cancel", func() error { _, err := plane.Cancel(ctx, core.Intervention{TaskID: "t1"}); return err }, taskops.CompanionPointGate},
			{"MergeAtGate", func() error {
				_, err := plane.MergeAtGate(ctx, core.Intervention{TaskID: "t1"}, "head", core.Event{TaskID: "t1"})
				return err
			}, taskops.CompanionPointGate},
			{"MergeAtGateWithApproval", func() error {
				_, err := plane.MergeAtGateWithApproval(ctx, core.Intervention{TaskID: "t1"}, "head", core.Event{TaskID: "t1"}, nil)
				return err
			}, taskops.CompanionPointGate},
			{"TickOrderClock", func() error { _, err := plane.TickOrderClock(ctx, time.Now()); return err }, taskops.CompanionPointClock},
			{"ClaimWorkOrder", func() error {
				_, err := plane.ClaimWorkOrder(ctx, "t1", "o1", core.WorkOrderClaim{})
				return err
			}, ""},
			{"AcceptReviewDecision", func() error { return plane.AcceptReviewDecision(ctx, core.ReviewDecision{TaskID: "t1"}) }, ""},
			{"SetAssignee", func() error { _, err := plane.SetAssignee(ctx, "t1", "u1"); return err }, taskops.CompanionPointAssignment},
		} {
			calls := installCompanionRecorder(t)
			backend.seen = nil
			err := c.run()
			if c.point == "" {
				if len(*calls) != 0 {
					t.Fatalf("%s started a Companion watch: %+v", c.name, (*calls)[0])
				}
				continue
			}
			if len(*calls) != 1 {
				t.Fatalf("%s started %d Companion watches, want 1", c.name, len(*calls))
			}
			call := (*calls)[0]
			if call.point != c.point || call.task != "t1" || !call.ended || !errors.Is(call.err, fail) || (fail != nil && !errors.Is(err, fail)) {
				t.Fatalf("%s: call=%+v err=%v", c.name, call, err)
			}
			if !slices.Contains(backend.seen, "companion") {
				t.Fatalf("%s: the write did not run with the Companion watch's context: %v", c.name, backend.seen)
			}
		}
	}
	// With no Companion watch installed every command runs as before.
	taskops.InstallCompanionWatch(nil)
	if _, err := taskops.New(&hookBackend{}).Perform(t.Context(), "t1", taskops.Command{Kind: core.TaskStageAdvance}); err != nil {
		t.Fatal(err)
	}
}
