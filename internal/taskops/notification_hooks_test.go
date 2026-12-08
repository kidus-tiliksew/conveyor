package taskops_test

// The command plane's notification hook seam (component-operator-
// notifications invariants 13 and 14; feature-email-and-operator-
// notifications, Change, hook row). Each command starts the installed watch
// with its task before the write, writes with the watch's context, and ends
// the watch with the write's own result after the write returns. With no
// watch installed every command runs as before.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type watchKey struct{}

// hookBackend answers every command, records the context value each write
// saw, and fails the writes named in fail.
type hookBackend struct {
	seen []string
	fail error
}

func (b *hookBackend) note(ctx context.Context) {
	value, _ := ctx.Value(watchKey{}).(string)
	b.seen = append(b.seen, value)
}

func (b *hookBackend) ApplyTaskCommand(ctx context.Context, _ taskops.TaskLease, id string, _ taskops.Command) (core.Task, error) {
	b.note(ctx)
	return core.Task{ID: id}, b.fail
}
func (b *hookBackend) CancelTaskCommand(ctx context.Context, _ taskops.TaskLease, i core.Intervention) (core.Task, error) {
	b.note(ctx)
	return core.Task{ID: i.TaskID}, b.fail
}
func (b *hookBackend) MergeTaskAtGateCommand(ctx context.Context, _ taskops.TaskLease, i core.Intervention, _ string, _ core.Event, _ *core.TaskApproval) (core.Task, error) {
	b.note(ctx)
	return core.Task{ID: i.TaskID}, b.fail
}
func (b *hookBackend) AcceptReviewDecisionCommand(ctx context.Context, _ taskops.TaskLease, _ core.ReviewDecision) error {
	b.note(ctx)
	return b.fail
}
func (b *hookBackend) ClaimWorkOrderCommand(ctx context.Context, _ taskops.TaskLease, id string, _ core.WorkOrderClaim) (core.WorkOrder, error) {
	b.note(ctx)
	return core.WorkOrder{ID: id}, b.fail
}
func (b *hookBackend) ListElapsedWorkOrderTaskIDs(context.Context, time.Time) ([]string, error) {
	return []string{"t1"}, nil
}
func (b *hookBackend) ApplyWorkOrderClock(ctx context.Context, _ taskops.TaskLease, _ string, _ time.Time) (int, error) {
	b.note(ctx)
	return 1, b.fail
}
func (b *hookBackend) RequestChangesCommand(ctx context.Context, _ taskops.TaskLease, r taskops.RequestChanges) (core.Task, error) {
	b.note(ctx)
	return core.Task{ID: r.TaskID}, b.fail
}
func (b *hookBackend) SetTaskAssigneeCommand(ctx context.Context, _ taskops.TaskLease, id, _ string) (core.Task, error) {
	b.note(ctx)
	return core.Task{ID: id}, b.fail
}
func (b *hookBackend) StartOverTaskCommand(ctx context.Context, _ taskops.TaskLease, r core.TaskStartOverRequest) (core.TaskStartOverResult, error) {
	b.note(ctx)
	return core.TaskStartOverResult{}, b.fail
}

type watchCall struct {
	tasks []string
	err   error
	ended bool
}

func TestPlaneStartsAndEndsTheWatchAroundEachWrite(t *testing.T) {
	commands := []struct {
		label string
		run   func(*taskops.Plane) error
	}{
		{"perform", func(p *taskops.Plane) error {
			_, err := p.Perform(t.Context(), "t1", taskops.Command{Kind: core.TaskJobFail})
			return err
		}},
		{"cancel", func(p *taskops.Plane) error {
			_, err := p.Cancel(t.Context(), core.Intervention{TaskID: "t1"})
			return err
		}},
		{"gate merge", func(p *taskops.Plane) error {
			_, err := p.MergeAtGate(t.Context(), core.Intervention{TaskID: "t1"}, "head", core.Event{TaskID: "t1"})
			return err
		}},
		{"accept review", func(p *taskops.Plane) error {
			return p.AcceptReviewDecision(t.Context(), core.ReviewDecision{TaskID: "t1"})
		}},
		{"claim", func(p *taskops.Plane) error {
			_, err := p.ClaimWorkOrder(t.Context(), "t1", "o1", core.WorkOrderClaim{})
			return err
		}},
		{"order clock", func(p *taskops.Plane) error {
			_, err := p.TickOrderClock(t.Context(), time.Now())
			return err
		}},
		{"request changes", func(p *taskops.Plane) error {
			_, err := p.RequestChanges(t.Context(), taskops.RequestChanges{TaskID: "t1"})
			return err
		}},
		{"assignee", func(p *taskops.Plane) error {
			_, err := p.SetAssignee(t.Context(), "t1", "usr_1")
			return err
		}},
	}
	for _, fail := range []error{nil, errors.New("refused")} {
		for _, command := range commands {
			var calls []*watchCall
			taskops.InstallWatch(func(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
				call := &watchCall{tasks: taskIDs}
				calls = append(calls, call)
				return context.WithValue(ctx, watchKey{}, "watched"), func(err error) { call.err, call.ended = err, true }
			})
			backend := &hookBackend{fail: fail}
			err := command.run(taskops.New(backend))
			taskops.InstallWatch(nil)
			if len(calls) != 1 || !slices.Equal(calls[0].tasks, []string{"t1"}) || !calls[0].ended {
				t.Errorf("%s: watch calls = %d, want one started and ended for the task", command.label, len(calls))
				continue
			}
			if !errors.Is(calls[0].err, fail) || (fail == nil) != (calls[0].err == nil) {
				t.Errorf("%s: the watch did not end with the write's own result", command.label)
			}
			if (err != nil) != (fail != nil) {
				t.Errorf("%s: the command result changed under the watch", command.label)
			}
			if !slices.Equal(backend.seen, []string{"watched"}) {
				t.Errorf("%s: the write did not run with the watch's context", command.label)
			}
		}
	}
}

func TestPlaneWithoutWatchRunsAsBefore(t *testing.T) {
	taskops.InstallWatch(nil)
	backend := &hookBackend{}
	if _, err := taskops.New(backend).Perform(t.Context(), "t1", taskops.Command{Kind: core.TaskJobFail}); err != nil {
		t.Fatal("perform failed with no watch")
	}
	if !slices.Equal(backend.seen, []string{""}) {
		t.Fatal("a write saw a watch context with none installed")
	}
	// A watch that returns nothing is ignored.
	taskops.InstallWatch(func(ctx context.Context, _ ...string) (context.Context, func(error)) { return nil, nil })
	defer taskops.InstallWatch(nil)
	if _, err := taskops.New(backend).SetAssignee(t.Context(), "t1", ""); err != nil {
		t.Fatal("assignee failed with an empty watch")
	}
}
