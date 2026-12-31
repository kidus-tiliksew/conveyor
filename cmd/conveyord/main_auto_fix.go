package main

import (
	"context"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// autoFixRunner runs the intake of automatic fixes of a workspace when the
// workspace starts here, soon after a change commits, and when a stored request is
// due. The requests are stored, so a notice that is lost costs only time: the next
// notice or the next start finds them. An idle server arms no timer and reads
// nothing.
type autoFixRunner struct {
	workspaces, tasks *changes.Subscription
	logf              func(string, ...any)
	// reportDelay lets the notices of one burst share a pass. taskDelay is
	// longer, because a busy workspace records task events all the time and only a
	// closed task matters here. retryDelay follows a failed pass.
	reportDelay, taskDelay, retryDelay time.Duration
	// passLimit bounds one pass, so a stuck one does not hold up the others.
	passLimit time.Duration

	mu    sync.Mutex
	due   map[string]time.Time
	known map[string]bool
	woken chan struct{}
}

func newAutoFixRunner(hub *changes.Hub, logf func(string, ...any)) *autoFixRunner {
	return &autoFixRunner{
		workspaces: hub.SubscribeAll(changes.Workspace), tasks: hub.SubscribeAll(changes.Task), logf: logf,
		reportDelay: time.Second, taskDelay: 10 * time.Second, retryDelay: store.AutoFixRetry, passLimit: 2 * time.Minute,
		due: map[string]time.Time{}, known: map[string]bool{}, woken: make(chan struct{}, 1),
	}
}

func (r *autoFixRunner) close() {
	r.workspaces.Close()
	r.tasks.Close()
}

// wake asks for a pass of a workspace that started here. It never waits.
func (r *autoFixRunner) wake(workspace string) {
	r.mu.Lock()
	r.known[workspace] = true
	r.mu.Unlock()
	r.ask(workspace, time.Now())
}

// ask sets the time of the next pass unless an earlier one is set. A later
// notice never moves a pass back, so a busy workspace still gets one. A notice
// that names no workspace asks for every workspace that started here.
func (r *autoFixRunner) ask(workspace string, at time.Time) {
	r.mu.Lock()
	ids := []string{workspace}
	if workspace == "" {
		ids = ids[:0]
		for id := range r.known {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if set, ok := r.due[id]; !ok || at.Before(set) {
			r.due[id] = at
		}
	}
	r.mu.Unlock()
	select {
	case r.woken <- struct{}{}:
	default:
	}
}

// next returns the workspace whose pass is due first, and takes it when its time
// has come.
func (r *autoFixRunner) next(now time.Time) (workspace string, wait time.Duration, found bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var first time.Time
	for id, at := range r.due {
		if !found || at.Before(first) {
			workspace, first, found = id, at, true
		}
	}
	if wait = max(0, first.Sub(now)); found && wait == 0 {
		delete(r.due, workspace)
	}
	return workspace, wait, found
}

// run works until ctx ends. pass returns when the workspace needs another pass,
// or the zero time.
func (r *autoFixRunner) run(ctx context.Context, pass func(ctx context.Context, workspace string) (time.Time, error)) {
	defer r.close()
	for {
		workspace, wait, found := r.next(time.Now())
		if found && wait == 0 {
			r.runPass(ctx, workspace, pass)
			if ctx.Err() != nil {
				return
			}
			continue
		}
		var timer <-chan time.Time
		if found {
			timer = time.After(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer:
		case <-r.woken:
		case n := <-r.workspaces.C():
			r.ask(n.Workspace, time.Now().Add(r.reportDelay))
		case n := <-r.tasks.C():
			r.ask(n.Workspace, time.Now().Add(r.taskDelay))
		}
	}
}

func (r *autoFixRunner) runPass(ctx context.Context, workspace string, pass func(ctx context.Context, workspace string) (time.Time, error)) {
	bounded, cancel := context.WithTimeout(ctx, r.passLimit)
	defer cancel()
	next, err := pass(bounded, workspace)
	switch {
	case ctx.Err() != nil || (err != nil && store.WorkspaceWorkOver(err)):
	case err != nil:
		message, _ := redact.New(nil).Redact(err.Error())
		r.logf("automatic fixes in workspace %s: %s", workspace, message)
		r.ask(workspace, time.Now().Add(r.retryDelay))
	case !next.IsZero():
		// A request that is already due again waits like a notice does, so no
		// answer can make the runner spin.
		if soonest := time.Now().Add(r.reportDelay); next.Before(soonest) {
			next = soonest
		}
		r.ask(workspace, next)
	}
}
