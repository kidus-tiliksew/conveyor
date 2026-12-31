package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
)

// TestAutoFixRunner proves what makes the intake of automatic fixes run: a
// workspace that starts, a committed change of a report or a task, a stored
// request that comes due, and a pass that failed. Nothing else makes it run.
func TestAutoFixRunner(t *testing.T) {
	hub := changes.NewHub()
	runner := newAutoFixRunner(hub, t.Logf)
	runner.reportDelay, runner.taskDelay, runner.retryDelay = time.Millisecond, 2*time.Millisecond, 3*time.Millisecond
	type answer struct {
		next time.Time
		err  error
	}
	passes, answers := make(chan string), make(chan answer)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.run(ctx, func(_ context.Context, workspace string) (time.Time, error) {
			passes <- workspace
			got := <-answers
			return got.next, got.err
		})
	}()
	expect := func(why, workspace string, then answer) {
		t.Helper()
		select {
		case got := <-passes:
			if got != workspace {
				t.Fatalf("%s: pass of %s, want %s", why, got, workspace)
			}
			answers <- then
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no pass", why)
		}
	}
	runner.wake("alpha")
	expect("start", "alpha", answer{next: time.Now().Add(5 * time.Millisecond)})
	expect("request that comes due", "alpha", answer{err: errors.New("the store is not readable")})
	expect("retry", "alpha", answer{})
	hub.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Workspace})
	expect("report change", "alpha", answer{})
	hub.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Task, TaskID: "task-1"})
	expect("task change", "alpha", answer{})
	hub.Publish(changes.Notice{Kind: changes.Workspace})
	expect("change of every workspace", "alpha", answer{})
	hub.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Deadline})
	select {
	case got := <-passes:
		t.Fatalf("a pass of %s with nothing to do", got)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	<-done
}
