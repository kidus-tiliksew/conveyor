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
	"fmt"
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
func (b *hookBackend) SetTaskAssigneeCommand(ctx context.Context, _ taskops.TaskLease, id, _, _ string) (core.Task, error) {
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

// An assignment runs the context's assignment hook with the committed task
// after the write commits and before the watch ends, so the assignee's
// subscription is recorded before notification routing evaluates the write
// (req-operator-notifications AC-5.3; component-operator-notifications
// invariant 17). A failed assignment runs no hook, a hook's fault never
// reaches the assignment, and an assignment with no hook runs as before.
func TestSetAssigneeRunsTheAssignmentHookBeforeTheWatchEnds(t *testing.T) {
	for _, fail := range []error{nil, errors.New("refused")} {
		var order []string
		taskops.InstallWatch(func(ctx context.Context, _ ...string) (context.Context, func(error)) {
			order = append(order, "watch")
			return ctx, func(error) { order = append(order, "watch ended") }
		})
		ctx := taskops.WithAssignmentHook(t.Context(), func(_ context.Context, task core.Task) {
			order = append(order, "hook "+task.ID)
			panic("hook fault")
		})
		if !taskops.HasAssignmentHook(ctx) || taskops.HasAssignmentHook(t.Context()) || taskops.WithAssignmentHook(t.Context(), nil) != t.Context() {
			t.Fatal("the assignment hook was not carried by its context only")
		}
		_, err := taskops.New(&hookBackend{fail: fail}).SetAssignee(ctx, "t1", "usr_1")
		taskops.InstallWatch(nil)
		want := []string{"watch", "hook t1", "watch ended"}
		if fail != nil {
			want = []string{"watch", "watch ended"}
		}
		if !slices.Equal(order, want) || !errors.Is(err, fail) || (fail == nil) != (err == nil) {
			t.Errorf("write error %v: order = %v, want %v, with the write's own result", fail, order, want)
		}
	}
}

// committedAssignmentBackend commits the assignment and then fails its read
// after the commit, as the durable backends report it.
type committedAssignmentBackend struct {
	hookBackend
	assignee string
}

var errAssignmentRead = errors.New("read after commit failed")

func (b *committedAssignmentBackend) SetTaskAssigneeCommand(_ context.Context, _ taskops.TaskLease, id, _, _ string) (core.Task, error) {
	committed := core.Task{ID: id, Workspace: "ws"}
	if b.assignee != "" {
		committed.Assignee = &core.TaskAssignee{UserID: b.assignee}
	}
	return core.Task{}, &taskops.CommittedAssignmentError{Task: committed, Err: errAssignmentRead}
}

// A committed assignment whose read after the commit failed still runs the
// assignment hook with the committed task, then ends the watch as a
// committed write (nil), so the watch evaluates it; the caller still
// receives the read error through a transparent wrapper. A cleared
// assignment passes no assignee. A refusal runs no hook and ends the watch
// with its own error (component-operator-notifications invariants 13 and 17;
// req-operator-notifications AC-5.3; plan v3 proposal A; review round 2).
func TestSetAssigneeHookRunsForACommitFollowedByAReadFailure(t *testing.T) {
	for _, c := range []struct {
		label     string
		backend   taskops.Backend
		want      []string
		committed bool
	}{
		{"committed assignee", &committedAssignmentBackend{assignee: "usr_2"}, []string{"watch", "hook t1 usr_2", "watch ended"}, true},
		{"committed clear", &committedAssignmentBackend{}, []string{"watch", "hook t1 ", "watch ended"}, true},
		{"refusal", &hookBackend{fail: errors.New("refused")}, []string{"watch", "watch ended"}, false},
	} {
		var order []string
		var ended error
		taskops.InstallWatch(func(ctx context.Context, _ ...string) (context.Context, func(error)) {
			order = append(order, "watch")
			return ctx, func(err error) { order, ended = append(order, "watch ended"), err }
		})
		ctx := taskops.WithAssignmentHook(t.Context(), func(_ context.Context, task core.Task) {
			assignee := ""
			if task.Assignee != nil {
				assignee = task.Assignee.UserID
			}
			order = append(order, "hook "+task.ID+" "+assignee)
		})
		_, err := taskops.New(c.backend).SetAssignee(ctx, "t1", "usr_2")
		taskops.InstallWatch(nil)
		wantEnded := err
		if c.committed {
			wantEnded = nil
		}
		if !slices.Equal(order, c.want) || err == nil || ended != wantEnded {
			t.Errorf("%s: order = %v, want %v; watch ended with %v, want %v", c.label, order, c.want, ended, wantEnded)
		}
		var committed *taskops.CommittedAssignmentError
		if errors.As(err, &committed) && (err.Error() != errAssignmentRead.Error() || !errors.Is(err, errAssignmentRead)) {
			t.Errorf("%s: the wrapper changed the read error's text or match", c.label)
		}
	}
}

// interleavedAssignmentBackend commits an assignment of "usr_a", notes it as
// the durable backends do right after their commit, and then answers the
// task as a later read finds it: cleared or reassigned by a concurrent
// request. With note false it notes nothing, as the memory backend, whose
// answer is the committed task itself.
type interleavedAssignmentBackend struct {
	hookBackend
	note     bool
	snapshot string
}

func (b *interleavedAssignmentBackend) SetTaskAssigneeCommand(ctx context.Context, _ taskops.TaskLease, id, _, _ string) (core.Task, error) {
	if b.note {
		taskops.NoteCommittedAssignment(ctx, core.Task{ID: id, Workspace: "ws", Assignee: &core.TaskAssignee{UserID: "usr_a"}})
	}
	read := core.Task{ID: id, Workspace: "ws"}
	if b.snapshot != "" {
		read.Assignee = &core.TaskAssignee{UserID: b.snapshot}
	}
	return read, nil
}

// A successful assignment's hook receives the assignment the write
// committed, not the read after it: a concurrent clear or reassignment that
// lands before the read does not hide the committed assignee. The caller
// still receives the task the backend read (review round 3, finding 1;
// component-operator-notifications invariant 17).
func TestSetAssigneeHookUsesTheCommittedAssignee(t *testing.T) {
	for _, c := range []struct {
		label    string
		backend  *interleavedAssignmentBackend
		wantHook string
	}{
		{"cleared before the read", &interleavedAssignmentBackend{note: true}, "usr_a"},
		{"reassigned before the read", &interleavedAssignmentBackend{note: true, snapshot: "usr_b"}, "usr_a"},
		{"no note: the answer is the committed task", &interleavedAssignmentBackend{snapshot: "usr_a"}, "usr_a"},
	} {
		var hooked []string
		ctx := taskops.WithAssignmentHook(t.Context(), func(_ context.Context, task core.Task) {
			if task.Assignee != nil {
				hooked = append(hooked, task.Assignee.UserID)
			}
		})
		task, err := taskops.New(c.backend).SetAssignee(ctx, "t1", "usr_a")
		if err != nil || !slices.Equal(hooked, []string{c.wantHook}) {
			t.Errorf("%s: hook assignees = %v, want [%s] (err=%v)", c.label, hooked, c.wantHook, err)
		}
		got := ""
		if task.Assignee != nil {
			got = task.Assignee.UserID
		}
		if got != c.backend.snapshot {
			t.Errorf("%s: returned assignee %q, want the read's %q", c.label, got, c.backend.snapshot)
		}
	}
	// NoteCommittedAssignment outside a SetAssignee call does nothing.
	taskops.NoteCommittedAssignment(t.Context(), core.Task{ID: "t1"})
}

// TestSetAssigneeTakesOneConnection proves the plane's connection argument:
// more than one trailing connection ID is refused before the backend runs.
func TestSetAssigneeTakesOneConnection(t *testing.T) {
	backend := &hookBackend{}
	if _, err := taskops.New(backend).SetAssignee(t.Context(), "t1", "", "cmp_1", "cmp_2"); err == nil {
		t.Fatal("two connection IDs were accepted")
	}
	if _, err := taskops.New(backend).SetAssignee(t.Context(), "t1", "", "cmp_1"); err != nil {
		t.Fatalf("one connection ID: %v", err)
	}
}

// unchangedAssignmentBackend finds the requested assignee already in place,
// notes it as every store does, and writes nothing.
type unchangedAssignmentBackend struct {
	hookBackend
}

func (b *unchangedAssignmentBackend) SetTaskAssigneeCommand(ctx context.Context, _ taskops.TaskLease, id, _, _ string) (core.Task, error) {
	taskops.NoteUnchangedAssignment(ctx)
	return core.Task{ID: id, Assignee: &core.TaskAssignee{UserID: "usr_1"}}, nil
}

// TestSetAssigneeSkipsTheHookWhenNothingChanged proves that an assignment
// the backend found unchanged runs no assignment hook, while the watch
// still ends as for a success (review finding 5;
// component-operator-notifications invariant 17).
func TestSetAssigneeSkipsTheHookWhenNothingChanged(t *testing.T) {
	var order []string
	taskops.InstallWatch(func(ctx context.Context, _ ...string) (context.Context, func(error)) {
		order = append(order, "watch")
		return ctx, func(err error) { order = append(order, fmt.Sprintf("watch ended %v", err)) }
	})
	defer taskops.InstallWatch(nil)
	ctx := taskops.WithAssignmentHook(t.Context(), func(_ context.Context, task core.Task) { order = append(order, "hook "+task.ID) })
	if _, err := taskops.New(&unchangedAssignmentBackend{}).SetAssignee(ctx, "t1", "usr_1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"watch", "watch ended <nil>"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	taskops.NoteUnchangedAssignment(t.Context())
}
