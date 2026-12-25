package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// historyRepairSpy records the start-up repairs in call order. The embedded
// Backend is nil, so any other call panics.
type historyRepairSpy struct {
	store.Backend
	calls   []string
	drift   func(ctx context.Context, workspace string) error
	correct func(ctx context.Context, workspace string) (int, error)
}

func (s *historyRepairSpy) note(ctx context.Context, call string) string {
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.calls = append(s.calls, fmt.Sprintf("%s %s as %s", call, workspace, store.ActorFromContext(ctx).ID))
	return workspace
}

func (s *historyRepairSpy) CloseArchivedSystemDesignDrift(ctx context.Context) error {
	return s.drift(ctx, s.note(ctx, "drift"))
}

func (s *historyRepairSpy) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	return s.correct(ctx, s.note(ctx, "corrections"))
}

// TestLifecycleCorrectionStartupOrder: each workspace's history check follows
// its drift repair, under the same workspace and actor. A failed repair, and a
// repair or check that never returns before its deadline, are logged with the
// workspace, and every later repair and check still runs. A repair that used
// all its time leaves the check its own.
func TestLifecycleCorrectionStartupOrder(t *testing.T) {
	// A corrupt ID that has the form of a credential is logged redacted.
	corruptTaskID := "ghp_" + strings.Repeat("aB3", 12)
	shownTaskID, _ := redact.New(nil).Redact(corruptTaskID)
	if shownTaskID == corruptTaskID {
		t.Fatal("the fixture ID does not have the form of a credential")
	}
	driftFails := func(_ context.Context, workspace string) error {
		if workspace == "one" {
			return errors.New("drift failed")
		}
		return nil
	}
	var archiveDeadline time.Time
	for _, c := range []struct {
		name    string
		timeout time.Duration
		drift   func(context.Context, string) error
		correct func(context.Context, string) (int, error)
		logs    []string // of workspace one
	}{
		{"error", time.Minute, driftFails, func(_ context.Context, workspace string) (int, error) {
			if workspace == "one" {
				return 0, errors.New("task " + corruptTaskID + " not found")
			}
			return 2, nil
		}, []string{
			"close archived system design drift workspace=one: drift failed",
			"record task history corrections workspace=one: task " + shownTaskID + " not found",
		}},
		{"deadline", time.Millisecond, driftFails, func(ctx context.Context, workspace string) (int, error) {
			if workspace == "one" {
				if _, bounded := ctx.Deadline(); !bounded {
					return 0, errors.New("the check has no deadline")
				}
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return 2, nil
		}, []string{
			"close archived system design drift workspace=one: drift failed",
			"record task history corrections workspace=one: " + context.DeadlineExceeded.Error(),
		}},
		{"repair deadline", time.Millisecond, func(ctx context.Context, workspace string) error {
			if workspace == "one" {
				var bounded bool
				if archiveDeadline, bounded = ctx.Deadline(); !bounded {
					return errors.New("the repair has no deadline")
				}
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}, func(ctx context.Context, workspace string) (int, error) {
			// The repair ended at its deadline, so a check whose time started
			// after it has at least the whole timeout beyond that instant.
			if deadline, bounded := ctx.Deadline(); workspace == "one" && (!bounded || deadline.Sub(archiveDeadline) < time.Millisecond) {
				return 0, errors.New("the check has no time of its own")
			}
			return 2, nil
		}, []string{
			"close archived system design drift workspace=one: " + context.DeadlineExceeded.Error(),
			"recorded 2 task history correction(s) workspace=one",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			spy := &historyRepairSpy{drift: c.drift, correct: c.correct}
			var logs []string
			repairWorkspaceHistories(t.Context(), spy, []string{"one", "two"}, c.timeout, func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			})
			if want := []string{"drift one as startup-check", "corrections one as startup-check", "drift two as startup-check", "corrections two as startup-check"}; !slices.Equal(spy.calls, want) {
				t.Fatalf("calls=%q, want %q", spy.calls, want)
			}
			if want := append(slices.Clone(c.logs), "recorded 2 task history correction(s) workspace=two"); !slices.Equal(logs, want) {
				t.Fatalf("logs=%q, want %q", logs, want)
			}
		})
	}
}

// TestAuditTailOrderOfRepairs: the history check of a workspace runs after its
// drift repair, also when the check needs another try.
func TestAuditTailOrderOfRepairs(t *testing.T) {
	tries := 0
	spy := &historyRepairSpy{drift: func(context.Context, string) error { return nil }, correct: func(context.Context, string) (int, error) {
		if tries++; tries == 1 {
			return 0, store.ErrRetryable
		}
		return 0, nil
	}}
	repairWorkspaceHistories(t.Context(), spy, []string{"one", "two"}, time.Minute, func(format string, args ...any) {
		t.Errorf("unexpected log line: "+format, args...)
	})
	if want := []string{"drift one as startup-check", "corrections one as startup-check", "corrections one as startup-check", "drift two as startup-check", "corrections two as startup-check"}; !slices.Equal(spy.calls, want) {
		t.Fatalf("calls=%q, want %q", spy.calls, want)
	}
}

// TestAuditTailDeadline: all parts and tries of one workspace's check share one
// deadline, and the next workspace gets its own.
func TestAuditTailDeadline(t *testing.T) {
	deadlines := map[string][]time.Time{}
	spy := &historyRepairSpy{drift: func(context.Context, string) error { return nil }, correct: func(ctx context.Context, workspace string) (int, error) {
		deadline, bounded := ctx.Deadline()
		if !bounded {
			t.Error("the check has no deadline")
		}
		if deadlines[workspace] = append(deadlines[workspace], deadline); len(deadlines[workspace]) < 3 {
			return 0, store.ErrRetryable
		}
		return 0, nil
	}}
	repairWorkspaceHistories(t.Context(), spy, []string{"one", "two"}, time.Minute, func(string, ...any) {})
	for _, workspace := range []string{"one", "two"} {
		if got := deadlines[workspace]; len(got) != 3 || !got[0].Equal(got[1]) || !got[0].Equal(got[2]) {
			t.Fatalf("deadlines of %s=%v, want one deadline for three tries", workspace, got)
		}
	}
	if !deadlines["two"][0].After(deadlines["one"][0]) {
		t.Fatalf("deadlines=%v, want a later one for the second workspace", deadlines)
	}
}

// nearlyOver is a context whose deadline is close and that does not end at it,
// so a check stops at its time share and can still commit.
type nearlyOver struct{ context.Context }

func (nearlyOver) Deadline() (time.Time, bool) { return time.Now(), true }

// TestAuditTailUnfinishedLog: a check that runs out of time serves with what it
// committed. The log names the unfinished check and the corrections that stay.
func TestAuditTailUnfinishedLog(t *testing.T) {
	st := store.NewVolatileBackend()
	defer st.Close()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("startup-check")), "one")
	if err := st.CreateTask(ctx, core.Task{ID: "task", Workspace: "one", State: core.TaskRunning}); err != nil {
		t.Fatal(err)
	}
	for i := range 600 {
		from, to := core.TaskRunning, core.TaskQueued
		if i%2 == 1 {
			from, to = to, from
		}
		if i == 0 {
			from = core.TaskMerged
		}
		if err := st.AppendEvent(ctx, core.Event{TaskID: "task", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": from, "to": to})}); err != nil {
			t.Fatal(err)
		}
	}
	spy := &historyRepairSpy{drift: func(context.Context, string) error { return nil }, correct: func(ctx context.Context, _ string) (int, error) {
		return st.RecordLifecycleHistoryCorrections(nearlyOver{ctx})
	}}
	var logs []string
	repairWorkspaceHistories(t.Context(), spy, []string{"one"}, time.Minute, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	if want := []string{
		"record task history corrections workspace=one: " + store.ErrLifecycleAuditUnfinished.Error(),
		"recorded 2 task history correction(s) workspace=one",
	}; !slices.Equal(logs, want) || len(spy.calls) != 2 {
		t.Fatalf("logs=%q calls=%q, want %q after one part", logs, spy.calls, want)
	}
}
