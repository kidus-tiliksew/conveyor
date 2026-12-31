package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const lifecycleLimit = 10 * time.Second

func reached(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(lifecycleLimit); !cond(); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func received[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case value := <-c:
		return value
	case <-time.After(lifecycleLimit):
		t.Fatalf("%s did not happen", what)
		panic("unreachable")
	}
}

// calledBy reports whether the named method is on the caller's stack.
func calledBy(method string) bool {
	callers := make([]uintptr, 32)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "."+method) {
			return true
		}
		if !more {
			return false
		}
	}
}

func hubSubscriptions(hub *changes.Hub) int {
	fields := reflect.ValueOf(hub).Elem()
	mu := (*sync.Mutex)(fields.FieldByName("mu").Addr().UnsafePointer())
	mu.Lock()
	defer mu.Unlock()
	return fields.FieldByName("subs").Len()
}

// workTrace records what each workspace's background work did, in order.
type workTrace struct {
	mu    sync.Mutex
	lines []string
}

func (w *workTrace) note(ctx context.Context, step string) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	w.add(step, workspace)
}

func (w *workTrace) add(step, workspace string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines = append(w.lines, step+" "+workspace)
}

// of returns the steps of one workspace, or every line with no workspace.
func (w *workTrace) of(workspace string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if workspace == "" {
		return slices.Clone(w.lines)
	}
	var steps []string
	for _, line := range w.lines {
		if step, ok := strings.CutSuffix(line, " "+workspace); ok {
			steps = append(steps, step)
		}
	}
	return steps
}

func (w *workTrace) clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines = nil
}

// tracedRuntime and tracedFallback report the lifecycle's calls to the trace.
type tracedRuntime struct {
	*logqueue.Runtime
	trace *workTrace
}

func (r *tracedRuntime) HoldWorkspace(id string) (func(), error) {
	release, err := r.Runtime.HoldWorkspace(id)
	r.trace.add("hold", id)
	return func() {
		r.trace.add("release", id)
		release()
	}, err
}

func (r *tracedRuntime) DropWorkspace(id string) <-chan struct{} {
	r.trace.add("drop", id)
	return r.Runtime.DropWorkspace(id)
}

type tracedFallback struct {
	*dispatch.GitHubFallback
	trace *workTrace
}

func (f *tracedFallback) Add(id string) {
	f.trace.add("timed reads", id)
	f.GitHubFallback.Add(id)
}

// tracedChecks is the store of the start-up checks. One drift pass stands for
// all of them. fail makes the pass of a workspace fail.
type tracedChecks struct {
	store.Backend
	trace *workTrace
	mu    sync.Mutex
	fail  map[string]error
}

func (s *tracedChecks) setFailure(workspace string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail[workspace] = err
}

func (s *tracedChecks) ReconcileQueuedTasks(ctx context.Context) (int, error) {
	s.trace.note(ctx, "drift")
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return 0, s.fail[workspace]
}

// scopedTasks lists only the bound workspace's tasks, as both databases do. The
// in-memory store lists the tasks of every workspace.
type scopedTasks struct{ store.Backend }

func (s scopedTasks) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	tasks, err := s.Backend.ListTasksFiltered(ctx, filter)
	workspace, _ := store.WorkspaceFromContext(ctx)
	return slices.DeleteFunc(tasks, func(task core.Task) bool { return task.Workspace != workspace }), err
}

// lifecycleRig is one server's background work over the in-memory store, wired
// as the daemon wires it. The workspaces "alpha" and "live" have one operator.
type lifecycleRig struct {
	t      *testing.T
	st     store.Backend
	ctx    context.Context
	cancel context.CancelFunc
	owner  context.Context
	hub    *changes.Hub
	trace  *workTrace
	checks *tracedChecks

	d         *dispatch.Dispatcher
	runtime   *logqueue.Runtime
	observer  *runtimeObserver
	lifecycle *workspaceLifecycle
	fallback  *dispatch.GitHubFallback
	watching  <-chan struct{}

	// reads counts the reads of the archive state and of the settings.
	reads atomic.Int64
	// beforeStates runs before a read of the states and can fail it.
	beforeStates atomic.Pointer[func() error]
	settingsErr  atomic.Pointer[error]
	// stepAnswer, when set, answers one state read of a start step, and is then
	// gone.
	stepAnswer atomic.Pointer[stepAnswer]
	converged  chan error
	// notices is the watcher's subscription. begun and ended count its
	// convergences.
	notices      *changes.Subscription
	begun, ended atomic.Int64
	retries      chan time.Time
	delays       chan time.Duration

	// merged is set once GitHub reports every pull request as merged.
	merged atomic.Bool
	jobs   chan string
	hold   chan struct{}
	// ending lets a held job end, so a failed case still stops.
	ending   chan struct{}
	stopOnce sync.Once
}

// stepAnswer changes the state that a start step of alpha reads, or fails the
// read, once the named step is the last one that alpha made.
type stepAnswer struct {
	after  string
	answer func(map[string]store.WorkspaceRunState) error
}

// rigState is the stored state that the rig's lifecycle reads.
type rigState struct{ *lifecycleRig }

func (r rigState) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	r.reads.Add(1)
	return r.st.WorkspaceArchived(ctx, id)
}

func (r rigState) WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	r.reads.Add(1)
	if before := r.beforeStates.Load(); before != nil && len(ids) == 0 {
		if err := (*before)(); err != nil {
			return nil, err
		}
	}
	states, err := r.st.WorkspaceRunStates(ctx, ids...)
	if answer := r.stepAnswer.Load(); err == nil && answer != nil && (calledBy("tryStep") || calledBy("repairHistory")) {
		steps := r.trace.of("alpha")
		if last := append([]string{""}, steps...)[len(steps)]; last == answer.after && r.stepAnswer.CompareAndSwap(answer, nil) {
			err = answer.answer(states)
		}
	}
	return states, err
}

type rigOptions struct {
	// noticeOnly leaves the stored state out of the queue, so only the notice
	// can stop it.
	noticeOnly bool
	// st is the store to use, and hub the server's own notices. Nil makes an
	// in-memory store. seed creates the two workspaces in a given store.
	st   store.Backend
	hub  *changes.Hub
	seed bool
	// holdJobs keeps each job of alpha in its handler until hold is sent to.
	holdJobs bool
	// forge, when set, answers every GitHub request, and nothing before the
	// request is replaced.
	forge *gateForge
}

func rigDeployment() *config.Config {
	return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", GitHub: "acme/app", Base: "main"}}}
}

func rigSettings(workspace string) *config.Config {
	settings := rigDeployment()
	settings.Workspace = workspace
	return settings
}

func newLifecycleRig(t *testing.T, options rigOptions) *lifecycleRig {
	t.Helper()
	r := &lifecycleRig{t: t, st: options.st, hub: options.hub, trace: &workTrace{}, observer: &runtimeObserver{}, converged: make(chan error, 1024), retries: make(chan time.Time), delays: make(chan time.Duration, 64), jobs: make(chan string, 64), hold: make(chan struct{}), ending: make(chan struct{})}
	r.ctx, r.cancel = context.WithCancel(store.WithActor(context.Background(), store.SystemActor()))
	deployment := rigDeployment()
	const token = "lifecycle-owner-token"
	fresh := r.st == nil || options.seed
	if r.st == nil {
		r.st = store.NewVolatileBackend()
	}
	if fresh {
		if _, err := r.st.BootstrapIdentity(r.ctx, config.FirstOperatorIdentity{OrganizationName: "Archive", Email: "owner@example.test", DisplayName: "Owner"}, token); err != nil {
			t.Fatal(err)
		}
		if _, err := r.st.BootstrapWorkspaceConfig(r.ctx, deployment); err != nil {
			t.Fatal(err)
		}
	}
	if r.hub == nil {
		r.hub = r.st.Changes()
	}
	owner, err := r.st.VerifyPersonalAccessToken(r.ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	r.owner = store.WithActor(store.WithCredential(r.ctx, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if fresh {
		if _, err := r.st.CreateWorkspace(r.owner, "live", "Live", rigSettings("live")); err != nil {
			t.Fatal(err)
		}
	}
	r.checks = &tracedChecks{Backend: r.st, trace: r.trace, fail: map[string]error{}}
	r.d = dispatch.New(endedStore{scopedTasks{r.st}, r.trace}, deployment, nil)
	r.d.DisableMemoryQueueForTest()
	r.d.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		r.reads.Add(1)
		return r.st.RuntimeConfig(ctx, deployment)
	}
	if options.forge != nil {
		options.forge.install(r)
	} else {
		r.d.ReadCommitChecks = dispatch.NoChecksReportedForTest
		r.d.RequestMerge = func(context.Context, string, int) error {
			t.Error("a merge was requested")
			return nil
		}
		r.d.ViewPullRequest = func(ctx context.Context, _, branch string) (githubtrigger.PullRequest, error) {
			r.trace.note(ctx, "github")
			if !r.merged.Load() {
				return githubtrigger.PullRequest{}, githubtrigger.ErrPullRequestNotFound
			}
			return githubtrigger.PullRequest{Number: 41, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "approved-head", HeadRef: branch, MergeCommitSHA: "landed", MergedBy: "octocat"}, nil
		}
	}

	r.lifecycle = (&workspaceLifecycle{
		ctx: r.ctx, logf: t.Logf, state: rigState{r},
		settings: func(context.Context, string) error {
			r.reads.Add(1)
			if err := r.settingsErr.Load(); err != nil {
				return *err
			}
			return nil
		},
		repair: func(ctx context.Context, id string) { r.trace.add("history", id) },
	}).prepare()
	r.lifecycle.newChecks = func() *dispatch.StartupChecks {
		return &dispatch.StartupChecks{Dispatcher: r.d, Store: r.checks, Logf: t.Logf, Sleep: func(ctx context.Context, _ time.Duration) error {
			// A retry waits until its workspace stops.
			<-ctx.Done()
			return ctx.Err()
		}}
	}
	r.d.ArchivedWorkspaceOf = r.lifecycle.archivedOf
	reader, ok := jobindex.ReaderOf(r.st.Log())
	if !ok {
		t.Fatal("the store's log keeps no job index")
	}
	queueOptions := logqueue.Options{WorkerID: "server", Changes: r.hub, Deadlines: r.observer.deadlines(dispatch.StoreDeadlines(r.st)), Admit: r.lifecycle.open, AdmitClock: r.lifecycle.accept}
	if options.noticeOnly {
		queueOptions.Admit, queueOptions.AdmitClock = nil, nil
	}
	if options.forge != nil {
		queueOptions.Now = options.forge.now
	}
	live, _, err := r.lifecycle.startupWorkspaces(r.ctx, r.d.ConfigProvider)
	if err != nil {
		t.Fatal(err)
	}
	for _, workspace := range live {
		queueOptions.Workspaces = append(queueOptions.Workspaces, workspace.ID)
	}
	r.runtime = logqueue.NewRuntime(&observedLog{Store: r.st.Log(), reader: reader, observer: r.observer}, queueOptions)
	r.runtime.Register(queue.Registration{Kind: "demo", Handle: func(_ context.Context, job queue.Job) error {
		r.jobs <- job.WorkspaceID + " " + job.ID
		if options.holdJobs && job.WorkspaceID == "alpha" {
			select {
			case <-r.hold:
			case <-r.ending:
			}
		}
		return nil
	}})
	if options.forge != nil {
		options.forge.register(r)
	}
	r.lifecycle.runtime = &tracedRuntime{r.runtime, r.trace}
	r.fallback = &dispatch.GitHubFallback{Dispatcher: r.d, Hub: r.hub, Webhooks: r.st.GitHubWebhookStatus, Accept: r.lifecycle.accept, Logf: t.Logf}
	if options.forge != nil {
		options.forge.time(r.fallback)
	}
	r.lifecycle.fallback = &tracedFallback{r.fallback, r.trace}

	// The order of a daemon start.
	r.notices = r.hub.SubscribeAll(changes.Workspace)
	r.lifecycle.adopt(live)
	r.lifecycle.startupRepairs()
	if err := r.runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The watcher's subscription and the two of each queue are open before the
	// start goes on, so a case can count them.
	reached(t, "the queue does not subscribe", func() bool { return hubSubscriptions(r.hub) >= 1+2*len(live) })
	r.fallback.Manage(r.ctx)
	r.watching = startWorkspaceRegistrationWatcher(r.ctx, workspaceRegistrationWatcher{
		notices: r.notices, recheck: r.lifecycle.recheck, logf: t.Logf,
		list: func(ctx context.Context) ([]core.Workspace, error) {
			r.begun.Add(1)
			live, err := r.lifecycle.list(ctx)
			if err != nil {
				r.ended.Add(1)
			}
			return live, err
		},
		converge: func(live []core.Workspace) error {
			err := r.lifecycle.converge(live)
			r.ended.Add(1)
			r.converged <- err
			return err
		},
		after: func(delay time.Duration) <-chan time.Time {
			r.delays <- delay
			return r.retries
		},
	})
	r.lifecycle.startupReads()
	t.Cleanup(r.stop)
	return r
}

// stop ends the server's work and returns once none of it runs.
func (r *lifecycleRig) stop() {
	r.stopOnce.Do(func() { close(r.ending) })
	r.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), lifecycleLimit)
	defer cancel()
	if err := r.runtime.StopAndCancel(ctx); err != nil {
		r.t.Errorf("stop the queue: %v", err)
	}
	r.fallback.Wait()
	<-r.watching
	r.lifecycle.joins.Wait()
}

func (r *lifecycleRig) archive(id, name string) {
	r.t.Helper()
	if state, err := r.st.ArchiveWorkspace(r.owner, id, name); err != nil || !state.Changed {
		r.t.Fatalf("archive %s: %+v err=%v", id, state, err)
	}
}

func (r *lifecycleRig) restore(id string) {
	r.t.Helper()
	if state, err := r.st.RestoreWorkspace(r.owner, id); err != nil || !state.Changed {
		r.t.Fatalf("restore %s: %+v err=%v", id, state, err)
	}
}

// awaitStopped waits until nothing of alpha runs on this server.
func (r *lifecycleRig) awaitStopped() {
	r.t.Helper()
	reached(r.t, "the archived workspace still runs", func() bool {
		r.lifecycle.mu.Lock()
		defer r.lifecycle.mu.Unlock()
		return r.lifecycle.runs["alpha"] == nil && r.lifecycle.ending["alpha"] == nil
	})
}

// awaitRunning waits until alpha has finished every start step.
func (r *lifecycleRig) awaitRunning() {
	r.t.Helper()
	reached(r.t, "the workspace does not run again", func() bool {
		r.lifecycle.mu.Lock()
		defer r.lifecycle.mu.Unlock()
		run := r.lifecycle.runs["alpha"]
		return run != nil && run.polls
	})
}

// finishStart waits until alpha runs and offers the watcher its retries. A
// later notice of the restore can come before a retry, so none is forced.
func (r *lifecycleRig) finishStart(phase string) {
	r.t.Helper()
	reached(r.t, "the workspace stays half started after "+phase, func() bool {
		select {
		case r.retries <- time.Now():
		default:
		}
		r.lifecycle.mu.Lock()
		defer r.lifecycle.mu.Unlock()
		run := r.lifecycle.runs["alpha"]
		return run != nil && run.polls
	})
}

// watched reports whether the watcher has handled every notice it got.
func (r *lifecycleRig) watched() bool {
	return len(r.notices.C()) == 0 && r.begun.Load() == r.ended.Load()
}

// noise publishes workspace notices and waits for a convergence that began
// after each of them.
func (r *lifecycleRig) noise() {
	r.t.Helper()
	for _, notice := range []changes.Notice{{Workspace: "alpha", Kind: changes.Workspace}, {Workspace: "live", Kind: changes.Workspace}, {Kind: changes.Workspace}} {
		for len(r.converged) > 0 {
			<-r.converged
		}
		before := r.reads.Load()
		r.hub.Publish(notice)
		for received(r.t, "a convergence", r.converged) != nil || r.reads.Load() == before {
		}
	}
}

func (r *lifecycleRig) enqueue(workspace, key string) {
	r.t.Helper()
	if inserted, err := logqueue.Enqueue(r.ctx, r.st.Log(), workspace, "demo", key, map[string]string{"key": key}, 3, time.Now().UTC()); err != nil || !inserted {
		r.t.Fatalf("enqueue %s: inserted=%t err=%v", key, inserted, err)
	}
}

func (r *lifecycleRig) jobKinds(workspace, key string) string {
	r.t.Helper()
	events, err := r.st.Log().Read(r.ctx, workspace, logqueue.StreamFor("demo", key), 0, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, strings.TrimPrefix(event.Kind, "job."))
	}
	return strings.Join(kinds, ",")
}

// approvedTask creates a task whose open pull request waits on GitHub.
func (r *lifecycleRig) approvedTask(workspace, id string) {
	r.t.Helper()
	ctx := store.WithWorkspace(r.ctx, workspace)
	if err := r.st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskApproved, CreatedAt: time.Now().UTC()}); err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.BindTaskApproval(ctx, id, "approved-head"); err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.AppendEvent(ctx, core.Event{TaskID: id, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 41, "head_sha": "approved-head"})}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *lifecycleRig) events(workspace, task string) []core.Event {
	r.t.Helper()
	events, err := r.st.ListEvents(store.WithWorkspace(r.ctx, workspace), task)
	if err != nil {
		r.t.Fatal(err)
	}
	return events
}

func requireSteps(t *testing.T, phase string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: steps=%v, want %v", phase, got, want)
	}
}

// The order in which a restored workspace starts. Merge readiness and the
// pull request pass share one read of the waiting task.
var resumeSteps = []string{"hold", "drift", "history", "release", "github", "timed reads"}

// parsingStore is a default workspace whose stored settings do not parse. It
// records each call and answers the archive state in turn.
type parsingStore struct {
	states []any
	seeded bool
	valid  bool
	calls  []string
}

var errInvalidDefault = errors.New("invalid default parsed")

func (s *parsingStore) WorkspaceArchived(context.Context, string) (bool, error) {
	s.calls = append(s.calls, "state")
	next := s.states[0]
	s.states = s.states[1:]
	if err, failed := next.(error); failed {
		return false, err
	}
	return next.(bool), nil
}

func (s *parsingStore) BootstrapWorkspaceConfig(context.Context, *config.Config) (bool, error) {
	s.calls = append(s.calls, "bootstrap")
	return s.seeded, nil
}

func (s *parsingStore) RuntimeConfig(_ context.Context, deployment *config.Config) (*config.Config, error) {
	s.calls = append(s.calls, "load")
	if !s.valid {
		return nil, errInvalidDefault
	}
	return deployment, nil
}

// A server starts beside an archived workspace whose settings do not load, and
// runs none of its work. The same settings stop the start of a live one.
func TestArchiveBoot(t *testing.T) {
	missing, unreadable := store.WorkspaceArchiveNotFound("alpha"), errors.New("state unavailable")
	for _, c := range []struct {
		name   string
		st     parsingStore
		calls  string
		loaded bool
		err    error
	}{
		{"archived", parsingStore{states: []any{true}}, "state", false, nil},
		{"archived after the check", parsingStore{states: []any{false, true}}, "state,bootstrap,state", false, nil},
		{"live", parsingStore{states: []any{false, false}, valid: true}, "state,bootstrap,state,load", true, nil},
		{"live with invalid settings", parsingStore{states: []any{false, false}}, "state,bootstrap,state,load", false, errInvalidDefault},
		{"first start", parsingStore{states: []any{missing}, seeded: true, valid: true}, "state,bootstrap,load", true, nil},
		{"unreadable state", parsingStore{states: []any{unreadable}}, "state", false, unreadable},
	} {
		t.Run("Default/"+c.name, func(t *testing.T) {
			deployment := rigDeployment()
			deployment.Monitor.Enabled = true
			cfg, err := loadDefaultWorkspace(t.Context(), &c.st, deployment, "conveyor.yaml", t.Logf)
			if !errors.Is(err, c.err) || err == nil != (c.err == nil) {
				t.Fatalf("err=%v after %v, want %v", err, c.st.calls, c.err)
			}
			if got := strings.Join(c.st.calls, ","); got != c.calls {
				t.Fatalf("calls=%s, want %s: the start reached the settings of an archived workspace, or skipped a check", got, c.calls)
			}
			if err != nil {
				return
			}
			if c.loaded && cfg != deployment || !c.loaded && (cfg.Workspace != "" || len(cfg.Repos) != 0 || cfg.Monitor.Enabled) {
				t.Fatalf("settings=%+v, want the default workspace loaded=%t", cfg, c.loaded)
			}
			if deployment.Workspace != "alpha" || len(deployment.Repos) != 1 {
				t.Fatal("the start changed the deployment file's settings")
			}
		})
	}

	t.Run("Inventory", func(t *testing.T) {
		seed := newLifecycleRig(t, rigOptions{})
		seed.awaitRunning()
		seed.archive("alpha", "alpha")
		seed.awaitStopped()
		seed.stop()
		seed.ctx = store.WithActor(context.Background(), store.SystemActor())
		seed.enqueue("alpha", "waiting")
		seed.enqueue("live", "control")
		seed.approvedTask("alpha", "alpha-task")
		seed.approvedTask("live", "live-task")
		jobs, history := seed.jobKinds("alpha", "waiting"), seed.events("alpha", "alpha-task")

		// The settings of alpha do not load. The live workspace's are read.
		states := (&workspaceLifecycle{ctx: seed.ctx, state: seed.st}).prepare()
		var loaded []string
		live, configs, err := states.startupWorkspaces(seed.ctx, func(ctx context.Context) (*config.Config, error) {
			workspace, _ := store.WorkspaceFromContext(ctx)
			loaded = append(loaded, workspace)
			if workspace == "alpha" {
				return nil, errInvalidDefault
			}
			return rigDeployment(), nil
		})
		if err != nil || !slices.Equal(loaded, []string{"live"}) || len(live) != 1 || len(configs) != 1 {
			t.Fatalf("startup: loaded=%v live=%v err=%v, want only the live workspace", loaded, live, err)
		}
		if _, _, err := states.startupWorkspaces(seed.ctx, func(context.Context) (*config.Config, error) { return nil, errInvalidDefault }); !errors.Is(err, errInvalidDefault) {
			t.Fatalf("a live workspace with invalid settings: err=%v, want it to stop the start", err)
		}

		r := newLifecycleRig(t, rigOptions{st: seed.st})
		if job := received(t, "the live job", r.jobs); !strings.HasPrefix(job, "live ") {
			t.Fatalf("job %s runs, want the live one", job)
		}
		ticks := make(chan time.Time)
		polled := make(chan string, 16)
		startIssueIntakePoll(r.ctx, time.Minute, r.lifecycle.polled, r.lifecycle.pollIssues(func(ctx context.Context) {
			workspace, _ := store.WorkspaceFromContext(ctx)
			polled <- workspace
		}), func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }, t.Logf)
		if workspace := received(t, "the issue poll", polled); workspace != "live" {
			t.Fatalf("issues of %s are polled, want live", workspace)
		}
		requireSteps(t, "live workspace at start", r.trace.of("live"), "drift", "history", "github", "timed reads")
		r.stop()
		if steps := r.trace.of("alpha"); len(steps) != 0 || len(r.jobs) != 0 || len(polled) != 0 {
			t.Fatalf("the archived workspace started %v, jobs=%d polls=%d, want nothing", steps, len(r.jobs), len(polled))
		}
		if got, events := seed.jobKinds("alpha", "waiting"), seed.events("alpha", "alpha-task"); got != jobs || !reflect.DeepEqual(events, history) {
			t.Fatalf("the start changed the archived workspace: job=%s with %d events, want %s with %d", got, len(events), jobs, len(history))
		}
	})
}

// The stored states, not the number or the order of notices, decide what runs.
func TestArchiveConvergence(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.approvedTask("alpha", "alpha-task")
	r.awaitRunning()
	r.trace.clear()
	r.noise()
	requireSteps(t, "repeated notices while live", r.trace.of(""))

	r.archive("alpha", "alpha")
	r.awaitStopped()
	r.noise()
	requireSteps(t, "archive with repeated notices", r.trace.of("alpha"), "drop")
	r.trace.clear()
	r.restore("alpha")
	r.awaitRunning()
	r.noise()
	requireSteps(t, "restore with repeated notices", r.trace.of("alpha"), resumeSteps...)

	// Both changes commit while the watcher is held before its read, so it
	// finds a live workspace both times.
	r.trace.clear()
	reading, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(release)
	var once sync.Once
	gate := func() error {
		once.Do(func() {
			close(reading)
			<-proceed
		})
		return nil
	}
	r.beforeStates.Store(&gate)
	r.hub.Publish(changes.Notice{Workspace: "live", Kind: changes.Workspace})
	received(t, "the held read", reading)
	r.archive("alpha", "alpha")
	r.restore("alpha")
	release()
	reached(t, "coalesced cycle misses one catch-up", func() bool { return slices.Contains(r.trace.of("alpha"), "timed reads") })
	r.beforeStates.Store(nil)
	r.noise()
	requireSteps(t, "an archive and a restore in one read", r.trace.of("alpha"), append([]string{"drop"}, resumeSteps...)...)

	// An unreadable state changes nothing, and the retry applies the archive.
	r.trace.clear()
	unreadable := errors.New("states unavailable")
	fail := func() error { return unreadable }
	r.beforeStates.Store(&fail)
	for len(r.delays) > 0 {
		<-r.delays
	}
	r.archive("alpha", "alpha")
	if delay := received(t, "the retry", r.delays); delay != 5*time.Second {
		t.Fatalf("retry after %s, want 5s", delay)
	}
	requireSteps(t, "while the states are unreadable", r.trace.of("alpha"))
	r.beforeStates.Store(nil)
	r.retries <- time.Now()
	r.awaitStopped()
	requireSteps(t, "after the retry", r.trace.of("alpha"), "drop")

	// A restore whose settings do not load on this server starts nothing until
	// they do.
	r.trace.clear()
	for len(r.delays) > 0 {
		<-r.delays
	}
	invalid := errors.New("settings do not load")
	r.settingsErr.Store(&invalid)
	r.restore("alpha")
	received(t, "the retry of the settings", r.delays)
	requireSteps(t, "with settings that do not load", r.trace.of("alpha"))
	r.settingsErr.Store(nil)
	r.retries <- time.Now()
	r.awaitRunning()
	requireSteps(t, "once the settings load", r.trace.of("alpha"), resumeSteps...)

	// A start step that finds another state, or none, waits for the watcher's
	// next read and is then repeated alone. The steps before it stay done, so a
	// restore makes one GitHub read and starts one timed worker, whichever step
	// failed.
	unread := func(map[string]store.WorkspaceRunState) error { return errors.New("states unavailable") }
	for _, c := range []struct {
		name, after string
		answer      func(map[string]store.WorkspaceRunState) error
	}{
		{"registering, with an unreadable state", "", unread},
		{"registering, with a missing workspace", "", func(states map[string]store.WorkspaceRunState) error {
			delete(states, "alpha")
			return nil
		}},
		{"the history repair", "drift", unread},
		{"the release of the loops", "history", unread},
		{"the timed reads, with an unreadable state", "github", unread},
		{"the timed reads, with another state", "github", func(states map[string]store.WorkspaceRunState) error {
			states["alpha"] = store.WorkspaceRunState{Archived: true, Restores: states["alpha"].Restores}
			return nil
		}},
	} {
		r.archive("alpha", "alpha")
		r.awaitStopped()
		r.noise()
		r.trace.clear()
		for len(r.delays) > 0 {
			<-r.delays
		}
		r.stepAnswer.Store(&stepAnswer{c.after, c.answer})
		r.restore("alpha")
		received(t, "the retry of "+c.name, r.delays)
		if r.stepAnswer.Load() != nil {
			t.Fatalf("%s: no start step read the state after %q", c.name, c.after)
		}
		r.finishStart(c.name)
		r.noise()
		requireSteps(t, "the retry of "+c.name, r.trace.of("alpha"), resumeSteps...)
		// The watcher holds one subscription. The queue and the timed worker of
		// each of the two workspaces hold two each.
		reached(t, c.name+": the workspaces do not run one queue and one timed worker each", func() bool { return hubSubscriptions(r.hub) == 1+2*4 })
	}

	// An archive and a restore while a step waits are another restore, so the
	// workspace starts from its first step.
	r.archive("alpha", "alpha")
	r.awaitStopped()
	r.noise()
	r.trace.clear()
	r.stepAnswer.Store(&stepAnswer{"github", func(states map[string]store.WorkspaceRunState) error {
		r.archive("alpha", "alpha")
		r.restore("alpha")
		return errors.New("states unavailable")
	}})
	r.restore("alpha")
	reached(t, "the second restore does not start the workspace", func() bool { return slices.Contains(r.trace.of("alpha"), "drop") })
	r.finishStart("the second restore")
	r.noise()
	requireSteps(t, "a second restore while a step waits", r.trace.of("alpha"), slices.Concat(resumeSteps[:len(resumeSteps)-1], []string{"drop"}, resumeSteps)...)

	// A create that conflicts starts nothing. A new workspace starts at once
	// and has nothing to repair.
	r.trace.clear()
	if _, err := r.st.CreateWorkspace(r.owner, "other", "LIVE", rigSettings("other")); !errors.Is(err, store.ErrWorkspaceConflict) {
		t.Fatalf("a create with a taken name: err=%v, want a conflict", err)
	}
	r.noise()
	requireSteps(t, "a conflicting create", r.trace.of(""))
	if _, err := r.st.CreateWorkspace(r.owner, "other", "Other", rigSettings("other")); err != nil {
		t.Fatal(err)
	}
	reached(t, "the new workspace does not start", func() bool { return len(r.trace.of("other")) == 3 })
	r.noise()
	requireSteps(t, "a new workspace", r.trace.of(""), "hold other", "release other", "timed reads other")
}

// The notice of an archive alone stops the queue: the running job finishes and
// the waiting one stays queued until the restore, which runs it once. Repeated
// cycles leave nothing behind.
func TestArchiveDrain(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{noticeOnly: true, holdJobs: true})
	r.awaitRunning()
	r.enqueue("alpha", "first")
	r.enqueue("alpha", "second")
	received(t, "the first job", r.jobs)
	reached(t, "the watcher does not settle", r.watched)
	converged := r.ended.Load()
	r.archive("alpha", "alpha")
	reached(t, "the watcher does not handle the archive", func() bool { return r.ended.Load() > converged && r.watched() })
	// Another workspace works while the drain goes on.
	r.enqueue("live", "control")
	if job := received(t, "the live job", r.jobs); !strings.HasPrefix(job, "live ") {
		t.Fatalf("job %s runs during the drain, want the live one", job)
	}
	state := func() (running, draining bool) {
		r.lifecycle.mu.Lock()
		defer r.lifecycle.mu.Unlock()
		return r.lifecycle.runs["alpha"] != nil, r.lifecycle.ending["alpha"] != nil
	}
	running, draining := state()
	r.hold <- struct{}{}
	reached(t, "the archived workspace does not finish its drain", func() bool {
		if len(r.jobs) != 0 {
			t.Fatalf("the second job was claimed before the restore: %s", <-r.jobs)
		}
		running, draining := state()
		return !running && !draining
	})
	if running || !draining {
		t.Fatalf("while its job ran the archived workspace was running=%t draining=%t, want it draining", running, draining)
	}
	if first, second := r.jobKinds("alpha", "first"), r.jobKinds("alpha", "second"); first != "enqueued,claimed,completed" || second != "enqueued" {
		t.Fatalf("after the archive first=%s second=%s, want the running job finished and the second queued", first, second)
	}
	r.restore("alpha")
	received(t, "the second job", r.jobs)
	r.hold <- struct{}{}
	reached(t, "the second job does not finish", func() bool { return r.jobKinds("alpha", "second") == "enqueued,claimed,completed" })
	r.awaitRunning()

	r.archive("alpha", "alpha")
	r.awaitStopped()
	subscriptions, goroutines := hubSubscriptions(r.hub), 0
	reached(t, "the goroutines do not settle", func() bool {
		goroutines = lifecycleGoroutines()
		return goroutines == lifecycleGoroutines()
	})
	for cycle := range 10 {
		r.restore("alpha")
		r.awaitRunning()
		if got := hubSubscriptions(r.hub); got <= subscriptions && cycle == 0 {
			t.Fatalf("a running workspace holds no subscription: %d", got)
		}
		r.archive("alpha", "alpha")
		r.awaitStopped()
	}
	if got := hubSubscriptions(r.hub); got != subscriptions {
		t.Fatalf("%d subscriptions after 10 cycles, want %d", got, subscriptions)
	}
	reached(t, fmt.Sprintf("more than %d goroutines stay after 10 cycles", goroutines), func() bool { return lifecycleGoroutines() <= goroutines })
	if target, armed := r.runtime.AlarmTarget("alpha"); armed {
		t.Fatalf("the archived workspace keeps a timer for %s", target)
	}
}

// lifecycleGoroutines counts the goroutines of the queue, the timed reads, the
// checks, and the lifecycle.
func lifecycleGoroutines() int {
	buffer := make([]byte, 4<<20)
	count := 0
	for _, stack := range strings.Split(string(buffer[:runtime.Stack(buffer, true)]), "\n\n") {
		for _, owner := range []string{"logqueue.(*Runtime)", "logqueue.(*workspace)", "dispatch.(*GitHubFallback)", "dispatch.(*StartupChecks)", "main.(*workspaceLifecycle)", "conveyord.(*workspaceLifecycle)"} {
			if strings.Contains(stack, owner) {
				count++
				break
			}
		}
	}
	return count
}

// A restore repairs before it works: it holds the loops, runs the drift checks
// and then the history repair, releases the loops, and reads GitHub last. A
// server start keeps the same order over all workspaces.
func TestArchiveRepairOrder(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.awaitRunning()
	requireSteps(t, "server start", r.trace.of(""), "drift alpha", "drift live", "history alpha", "history live", "timed reads alpha", "timed reads live")
	r.approvedTask("alpha", "alpha-task")
	r.approvedTask("live", "live-task")

	r.archive("alpha", "alpha")
	r.awaitStopped()
	r.trace.clear()
	r.checks.setFailure("alpha", errors.New("drift check failed"))
	r.restore("alpha")
	r.awaitRunning()
	requireSteps(t, "restore", r.trace.of(""), "hold alpha", "drift alpha", "history alpha", "release alpha", "github alpha", "timed reads alpha")

	// The failed check waits for its retry. The archive ends that wait, and
	// the retry never runs.
	reached(t, "the failed check does not wait for a retry", func() bool { return lifecycleStack("dispatch.(*StartupChecks).run.func") })
	r.trace.clear()
	r.checks.setFailure("alpha", nil)
	r.archive("alpha", "alpha")
	r.awaitStopped()
	if lifecycleStack("dispatch.(*StartupChecks).run.func") {
		t.Fatal("the archived workspace keeps a check that waits for its retry")
	}
	requireSteps(t, "archive during a retry", r.trace.of(""), "drop alpha")
	r.trace.clear()
	r.restore("alpha")
	r.awaitRunning()
	requireSteps(t, "second restore", r.trace.of("alpha"), resumeSteps...)
}

func lifecycleStack(frame string) bool {
	buffer := make([]byte, 4<<20)
	return strings.Contains(string(buffer[:runtime.Stack(buffer, true)]), frame)
}

// A pull request that merged on GitHub during the archive is recorded once
// after the restore, on that workspace's task only.
func TestArchiveMergedPR(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.approvedTask("alpha", "alpha-task")
	r.approvedTask("live", "live-task")
	r.awaitRunning()
	r.archive("alpha", "alpha")
	r.awaitStopped()
	r.merged.Store(true)
	before, other := r.events("alpha", "alpha-task"), r.events("live", "live-task")
	r.trace.clear()
	r.noise()
	if steps := r.trace.of("alpha"); len(steps) != 0 || !reflect.DeepEqual(r.events("alpha", "alpha-task"), before) {
		t.Fatalf("during the archive: steps=%v, want no read and no new event", steps)
	}
	r.restore("alpha")
	r.awaitRunning()
	steps := r.trace.of("alpha")
	if read, repaired := slices.Index(steps, "github"), slices.Index(steps, "history"); read < 0 || read < repaired {
		t.Fatalf("early read: steps=%v, want GitHub after the history repair", steps)
	}
	confirmed, kinds := 0, []string{}
	for _, event := range r.events("alpha", "alpha-task")[len(before):] {
		kinds = append(kinds, event.Kind)
		if event.Kind == "merge.reconciled" {
			confirmed++
		}
	}
	task, err := r.st.GetTask(store.WithWorkspace(r.ctx, "alpha"), "alpha-task")
	if err != nil || task.State != core.TaskMerged || confirmed != 1 {
		t.Fatalf("after the restore the task is %s with the events %v err=%v, want merged once", task.State, kinds, err)
	}
	r.noise()
	if got := r.trace.of("alpha"); !slices.Equal(got, steps) {
		t.Fatalf("later notices repeat the catch-up: %v", got[len(steps):])
	}
	if got := r.trace.of("live"); len(got) != 0 || !reflect.DeepEqual(r.events("live", "live-task"), other) {
		t.Fatalf("the restore touched the other workspace: steps=%v", got)
	}
}

// Timed issue intake reads the running workspaces only, and it asks the stored
// state before each poll.
func TestArchiveIssueTick(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.awaitRunning()
	ticks, polled, polling := make(chan time.Time), make(chan string, 16), make(chan struct{})
	var during atomic.Pointer[func()]
	poll := r.lifecycle.pollIssues(func(ctx context.Context) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		if act := during.Swap(nil); act != nil {
			(*act)()
			if workspace == "alpha" && ctx.Err() == nil {
				received(t, "the cancel of the running poll", ctx.Done())
			}
		}
		polled <- workspace
	})
	listed := func(ctx context.Context) ([]string, error) {
		ids, err := r.lifecycle.polled(ctx)
		polled <- "tick " + strings.Join(ids, ",")
		return ids, err
	}
	startIssueIntakePoll(r.ctx, time.Minute, listed, poll, func(time.Duration) (<-chan time.Time, func()) { return ticks, func() { close(polling) } }, t.Logf)
	expect := func(phase string, want ...string) {
		t.Helper()
		for _, line := range want {
			if got := received(t, phase, polled); got != line {
				t.Fatalf("%s: %q, want %q", phase, got, line)
			}
		}
	}
	expect("the first poll", "tick alpha,live", "alpha", "live")
	r.archive("alpha", "alpha")
	r.awaitStopped()
	ticks <- time.Now()
	expect("a tick during the archive", "tick live", "live")
	r.restore("alpha")
	r.awaitRunning()
	ticks <- time.Now()
	expect("a tick after the restore", "tick alpha,live", "alpha", "live")

	// The archive commits after the tick listed the workspaces and before the
	// poll, while the watcher cannot read it yet.
	held := errors.New("states unavailable")
	fail := func() error { return held }
	for len(r.delays) > 0 {
		<-r.delays
	}
	r.beforeStates.Store(&fail)
	r.archive("alpha", "alpha")
	received(t, "the retry of the failed read", r.delays)
	ticks <- time.Now()
	expect("a tick before the notice is applied", "tick alpha,live", "live")
	r.beforeStates.Store(nil)
	r.retries <- time.Now()
	r.awaitStopped()
	r.restore("alpha")
	r.awaitRunning()
	// An archive cancels a poll that already runs, and waits for its end.
	archive := func() { r.archive("alpha", "alpha") }
	during.Store(&archive)
	ticks <- time.Now()
	expect("a poll that the archive cancels", "tick alpha,live", "alpha", "live")
	r.awaitStopped()
	r.cancel()
	received(t, "the end of the intake", polling)
}

// A second server acts on an archive and a restore through the notice alone.
func TestArchivePeerWake(t *testing.T) {
	first := newLifecycleRig(t, rigOptions{})
	first.awaitRunning()
	peer := newLifecycleRig(t, rigOptions{st: first.st, hub: changes.NewHub()})
	peer.approvedTask("alpha", "alpha-task")
	peer.awaitRunning()
	peer.trace.clear()
	wake := changes.Notice{Workspace: "alpha", Kind: changes.Workspace}

	first.archive("alpha", "alpha")
	requireSteps(t, "the peer before the notice", peer.trace.of(""))
	peer.hub.Publish(wake)
	reached(t, "the second server stays active", func() bool { return len(peer.trace.of("alpha")) == 1 })
	peer.awaitStopped()
	requireSteps(t, "the peer after the archive", peer.trace.of(""), "drop alpha")
	first.awaitStopped()
	peer.trace.clear()
	first.restore("alpha")
	first.awaitRunning()
	requireSteps(t, "the stopped peer before the notice", peer.trace.of(""))
	peer.hub.Publish(wake)
	peer.awaitRunning()
	requireSteps(t, "the peer after the restore", peer.trace.of("alpha"), resumeSteps...)
	requireSteps(t, "the peer's other workspace", peer.trace.of("live"))

	// The peer hears one wildcard notice for a whole cycle that it missed.
	peer.trace.clear()
	first.archive("alpha", "alpha")
	first.restore("alpha")
	first.awaitRunning()
	peer.hub.Publish(changes.Notice{Kind: changes.Workspace})
	reached(t, "the second server misses the restart", func() bool { return slices.Contains(peer.trace.of("alpha"), "timed reads") })
	requireSteps(t, "the peer after one notice for both", peer.trace.of("alpha"), append([]string{"drop"}, resumeSteps...)...)
}

// An archived workspace sends no statement: not at its former deadlines, not
// for a job or task notice, and not at a tick of the issue intake.
func TestArchiveIdle(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.awaitRunning()
	r.archive("live", "Live")
	reached(t, "the other workspace still runs", func() bool {
		r.lifecycle.mu.Lock()
		defer r.lifecycle.mu.Unlock()
		return r.lifecycle.runs["live"] == nil && r.lifecycle.ending["live"] == nil
	})
	ticks, polled := make(chan time.Time), make(chan string, 16)
	startIssueIntakePoll(r.ctx, time.Minute, r.lifecycle.polled, r.lifecycle.pollIssues(func(ctx context.Context) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		polled <- workspace
	}), func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }, t.Logf)
	received(t, "the first poll", polled)
	statements := func() int64 { return r.reads.Load() + r.observer.calls() }
	idle := func() bool {
		r.observer.mu.Lock()
		defer r.observer.mu.Unlock()
		return r.observer.inFlight == 0
	}
	wake := func() {
		t.Helper()
		for _, kind := range []changes.Kind{changes.Job, changes.Deadline, changes.Task} {
			r.hub.Publish(changes.Notice{Workspace: "alpha", Kind: kind})
		}
		// The second tick is taken only after the first tick's pass ended.
		ticks <- time.Now()
		ticks <- time.Now()
	}
	// The control: the same wakes send statements while the workspace is live.
	before := statements()
	wake()
	received(t, "the live poll", polled)
	received(t, "the second live poll", polled)
	reached(t, "live wakes send no statement", func() bool { return idle() && statements() >= before+4 })

	r.archive("alpha", "alpha")
	r.awaitStopped()
	reached(t, "the drain does not settle", func() bool { return idle() && r.watched() })
	before = statements()
	wake()
	wake()
	if got := statements() - before; got != 0 || len(polled) != 0 {
		t.Fatalf("an idle tick starts %d statements and %d polls after the drain, want none", got, len(polled))
	}
	if got := hubSubscriptions(r.hub); got != 1 {
		t.Fatalf("%d subscriptions, want only the watcher's", got)
	}
}

// The check that a restore runs loads the settings as the daemon does.
func TestArchiveRestoreCheck(t *testing.T) {
	check := restoredSettingsCheck(rigDeployment(), dispatch.QueueRescueSafetyMargin+config.DefaultStageTimeout)
	document := func(timeout string) []byte {
		return []byte("workspace: alpha\nstage_timeouts:\n  spec: " + timeout + "\nrepos: []\n")
	}
	if err := check("alpha", document("1m")); err != nil {
		t.Fatalf("settings that load: %v", err)
	}
	if err := check("alpha", document("100h")); err == nil || !strings.Contains(err.Error(), "rescue threshold") {
		t.Fatalf("a stage over the running limit: err=%v, want the limit named", err)
	}
	if err := check("alpha", []byte("workspace: [unreadable")); err == nil {
		t.Fatal("unreadable settings pass the check")
	}
}

// Commits of the gate cases. The pull request is at gateMoved or at the
// approved gateHead.
var (
	gateHead  = strings.Repeat("a", 40)
	gateMoved = strings.Repeat("b", 40)
	gateBase  = strings.Repeat("c", 40)
	gateTree  = strings.Repeat("d", 40)
	gateDir   = strings.Repeat("e", 40)
)

// Requests that the entries of the gate cases must make, in their order. Each of
// the two policy reads takes three, and the last three of an issue intake
// write.
var (
	gatePolicyRead  = []string{"GET /repos/acme/app/git/commits/" + gateBase, "GET /repos/acme/app/git/trees/" + gateTree, "GET /repos/acme/app/git/trees/" + gateDir}
	gateChecks      = "GET /repos/acme/app/commits/" + gateHead
	gateMerge       = "PUT /repos/acme/app/pulls/41/merge"
	gateIssueWrites = []string{"POST /repos/acme/app/labels", "GET /repos/acme/app/issues/7", "PATCH /repos/acme/app/issues/7", "POST /repos/acme/app/issues/7/comments"}
)

var gateAppKey = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
})

// gateForge is GitHub for the cases of the request gate. It stands behind the
// default HTTP transport, so every request of the server reaches it, whichever
// client sends it.
type gateForge struct {
	mu       sync.Mutex
	requests []string
	// at is the number of the request whose answer waits, and held takes it
	// until release.
	at      int
	named   string
	held    chan struct{}
	release chan struct{}
	// head is the commit of the pull request, and merged is set by a merge.
	head   string
	merged bool
	// answer, when set, answers a request instead.
	answer func(request string) *httptest.ResponseRecorder

	offset  atomic.Int64
	fires   chan time.Time
	stepped chan string
	clocks  chan error
}

func newGateForge(t *testing.T, head string) *gateForge {
	f := &gateForge{head: head, held: make(chan struct{}, 1), release: make(chan struct{}), fires: make(chan time.Time), stepped: make(chan string, 1024), clocks: make(chan error, 1024)}
	original := http.DefaultTransport
	http.DefaultTransport = appTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" {
			t.Errorf("a request left for %s", req.URL)
		}
		return f.serve(req)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	return f
}

// now is the clock of the queue and of the timed reads. advance moves it, so no
// case waits for a spacing or an interval.
func (f *gateForge) now() time.Time { return time.Now().Add(time.Duration(f.offset.Load())) }

func (f *gateForge) advance(by time.Duration) { f.offset.Add(int64(by)) }

func (f *gateForge) install(r *lifecycleRig) {
	ctx := store.WithWorkspace(r.ctx, "alpha")
	r.st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-alpha", ClientID: "client"}, PrivateKey: gateAppKey(), WebhookSecret: replaySecret}
	if _, err := r.st.StoreWorkspaceGitHubApp(ctx, "alpha", app); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.st.RecordWorkspaceGitHubAppInstallation(ctx, "alpha", 41, 12, "acme"); err != nil {
		r.t.Fatal(err)
	}
	r.d.WorkspaceGitHubApps, r.d.GitHubApps = r.st, &githubtrigger.AppClient{}
}

// register adds the order clock as the dispatcher registers it and reports each
// pass of alpha.
func (f *gateForge) register(r *lifecycleRig) {
	for _, registration := range r.d.Registrations(&dispatch.ShutdownMarker{}) {
		if registration.Kind != (queue.OrderClockArgs{}).Kind() {
			continue
		}
		handle := registration.Handle
		registration.Handle = func(ctx context.Context, job queue.Job) error {
			err := handle(ctx, job)
			if job.WorkspaceID == "alpha" {
				f.clocks <- err
			}
			return err
		}
		r.runtime.Register(registration)
	}
}

func (f *gateForge) time(fallback *dispatch.GitHubFallback) {
	fallback.Now = f.now
	fallback.Timer = func(time.Duration) (<-chan time.Time, func()) { return f.fires, func() {} }
	fallback.Stepped = func(workspace, event string, _ bool, _ time.Time) { f.stepped <- workspace + " " + event }
}

// hold makes the answer of the nth request from now wait.
func (f *gateForge) hold(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at = n
}

// holdRequest makes the answer of the next request of that name wait.
func (f *gateForge) holdRequest(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.named = name
}

func (f *gateForge) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *gateForge) serve(req *http.Request) (*http.Response, error) {
	request := req.Method + " " + req.URL.Path
	if page := req.URL.Query().Get("page"); page != "" {
		request += " page " + page
	}
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	f.mu.Lock()
	f.requests = append(f.requests, request)
	waits := len(f.requests) == f.at || request == f.named
	if waits {
		f.named = ""
	}
	w := f.reply(request)
	f.mu.Unlock()
	if waits {
		f.held <- struct{}{}
		// As over a connection, a cancelled request gets no answer, although
		// GitHub has done what it asks.
		select {
		case <-f.release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	response := w.Result()
	response.Request = req
	return response, nil
}

func (f *gateForge) reply(request string) *httptest.ResponseRecorder {
	if f.answer != nil {
		if w := f.answer(request); w != nil {
			return w
		}
	}
	w := httptest.NewRecorder()
	pull := map[string]any{"number": 41, "html_url": "https://github.com/acme/app/pull/41", "state": "open", "mergeable": true, "mergeable_state": "clean",
		"head": map[string]any{"sha": f.head, "ref": "conveyor/alpha-task"}, "base": map[string]any{"sha": gateBase, "ref": "main"}}
	if f.merged {
		pull["state"], pull["merged"], pull["merged_at"], pull["merge_commit_sha"], pull["merged_by"] = "closed", true, "2026-12-24T10:00:00Z", gateMoved, map[string]any{"login": "conveyor[bot]"}
	}
	var body any = map[string]any{}
	method, path, _ := strings.Cut(request, " ")
	switch rest := strings.TrimPrefix(path, "/repos/acme/app/"); {
	case path == "/app/installations/12/access_tokens":
		body = map[string]any{"token": "gate-installation-token", "expires_at": time.Now().Add(time.Hour).Truncate(time.Second)}
	case path == "/installation/repositories":
		// The repository is on the second page.
		w.Header().Set("Link", `<https://api.github.com/installation/repositories?per_page=100&page=2>; rel="next"`)
		body = map[string]any{"repositories": []any{}}
	case path == "/installation/repositories page 2":
		body = map[string]any{"repositories": []any{map[string]any{"full_name": "acme/app"}}}
	case rest == "pulls":
		body = []any{pull}
	case rest == "pulls/41":
		body = pull
	case rest == "pulls/41/merge" && method == http.MethodPut:
		f.merged = true
		body = map[string]any{"merged": true, "sha": gateMoved}
	case rest == "pulls/41/files":
		body = []any{map[string]any{"filename": "internal/change.go"}}
	case strings.HasPrefix(rest, "git/commits/"):
		body = map[string]any{"sha": strings.TrimPrefix(rest, "git/commits/"), "tree": map[string]any{"sha": gateTree}}
	case rest == "git/trees/"+gateTree:
		body = map[string]any{"sha": gateTree, "tree": []any{map[string]any{"path": ".conveyor", "mode": "040000", "type": "tree", "sha": gateDir}}}
	case rest == "git/trees/"+gateDir:
		body = map[string]any{"sha": gateDir, "tree": []any{}}
	case strings.HasSuffix(rest, "/check-runs"):
		body = map[string]any{"total_count": 0, "check_runs": []any{}}
	case strings.HasSuffix(rest, "/status"):
		body = map[string]any{"state": "success", "statuses": []any{}}
	case strings.HasPrefix(rest, "compare/"):
		body = map[string]any{"status": "diverged", "ahead_by": 1, "behind_by": 1, "total_commits": 0, "commits": []any{}, "files": []any{map[string]any{"filename": "internal/change.go"}}, "merge_base_commit": map[string]any{"sha": gateBase}, "base_commit": map[string]any{"sha": gateBase}}
	case strings.HasPrefix(rest, "commits/"):
		body = map[string]any{"sha": gateBase}
	case rest == "issues" && method == http.MethodGet:
		body = []any{map[string]any{"number": 7, "title": "Ready", "body": "Text", "html_url": "https://github.com/acme/app/issues/7"}}
	case strings.HasPrefix(rest, "issues/") && method == http.MethodGet:
		body = map[string]any{"number": 7, "labels": []any{map[string]any{"name": githubtrigger.ReadyLabel}}}
	case rest == "commits page 1":
		body = []any{}
	}
	_ = json.NewEncoder(w).Encode(body)
	return w
}

// gateRig is one server whose GitHub is a gateForge. It hears no notice of the
// store, so only the stored state can stop its work.
type gateRig struct {
	*lifecycleRig
	forge    *gateForge
	server   *httpapi.Server
	receiver http.Handler
	applier  *githubtrigger.WebhookApplier
	polls    *monitorPoller
	sent     atomic.Int64
	// unread fails the state reads of deliveries.
	unread atomic.Bool
	// release lets the held answer go. A case that failed releases it, too.
	release func()
}

// deliveryStates is the stored state as the receiver and its deliveries read
// it.
type deliveryStates struct {
	store.Backend
	unread *atomic.Bool
}

func (d deliveryStates) WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	if d.unread.Load() {
		return nil, errors.New("states unavailable")
	}
	return d.Backend.WorkspaceRunStates(ctx, ids...)
}

// heldDeliveries runs after each recorded delivery, before the receiver goes
// on.
type heldDeliveries struct {
	store.GitHubWebhookStore
	after func()
}

func (h heldDeliveries) RecordGitHubWebhookDelivery(ctx context.Context, workspace, id, event string, received, verified time.Time) (bool, error) {
	accepted, err := h.GitHubWebhookStore.RecordGitHubWebhookDelivery(ctx, workspace, id, event, received, verified)
	h.after()
	return accepted, err
}

func newGateRig(t *testing.T, head string) *gateRig {
	t.Helper()
	return newGateRigOn(t, head, rigOptions{hub: changes.NewHub()})
}

// newGateRigOn is newGateRig with a given store or notice hub.
func newGateRigOn(t *testing.T, head string, options rigOptions) *gateRig {
	t.Helper()
	g := &gateRig{forge: newGateForge(t, head)}
	g.release = sync.OnceFunc(func() { close(g.forge.release) })
	options.forge = g.forge
	g.lifecycleRig = newLifecycleRig(t, options)
	settings := rigSettings("alpha")
	settings.Monitor = config.MonitorConfig{Enabled: true, Repositories: []string{"app"}, PollInterval: time.Minute, StartupWindow: time.Hour}
	g.polls = &monitorPoller{Store: g.st, Dispatcher: g.d,
		Service: &monitor.Service{Store: endedStore{scopedTasks{g.st}, g.trace}, WorkspaceID: "alpha", Enabled: true, Repositories: map[string]struct{}{"app": {}}},
		Config:  func(context.Context) (*config.Config, error) { return settings, nil },
		Sleep:   func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Timer:   instantCheckWait,
	}
	server := httpapi.NewServer(g.st)
	g.server = server
	server.Workspaces, server.GitHubApps = deliveryStates{g.st, &g.unread}, g.d.GitHubApps
	g.applier = newGitHubWebhookApplier(g.st, g.d, g.polls.PushedRef, g.polls.ChecksCompleted, server.FeedbackDeploymentReports(), nil, t.Logf)
	g.applier.RetryDelays = []time.Duration{0, 0}
	g.applier.Start(g.ctx)
	server.GitHubWebhookApplier = g.applier
	g.receiver = server.Handler()
	t.Cleanup(g.applier.Wait)
	t.Cleanup(g.release)
	return g
}

// deliver sends one signed delivery to the receiver and waits for its work.
func (g *gateRig) deliver(event, body string) int {
	return g.deliverAs(fmt.Sprintf("gate-%d", g.sent.Add(1)), event, body)
}

func (g *gateRig) deliverAs(id, event, body string) int {
	mac := hmac.New(sha256.New, []byte(replaySecret))
	mac.Write([]byte(body))
	req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook/alpha", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Delivery", id)
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.receiver.ServeHTTP(w, req)
	g.applier.Wait()
	return w.Code
}

// approved creates the task of the pull request, with its merge gate off and a
// risk policy, and an approval of gateHead.
func (g *gateRig) approved() {
	g.t.Helper()
	ctx := store.WithWorkspace(g.ctx, "alpha")
	policy := riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}
	if err := g.st.CreateTask(ctx, core.Task{ID: "alpha-task", Workspace: "alpha", Repo: "app", BaseBranch: "main", Branch: "conveyor/alpha-task", State: core.TaskApproved,
		SetupContract: config.PolicyContract{RefreshReview: config.RefreshReviewDelta, Risk: &policy}, CreatedAt: time.Now().UTC()}); err != nil {
		g.t.Fatal(err)
	}
	if err := g.st.BindTaskApproval(ctx, "alpha-task", gateHead); err != nil {
		g.t.Fatal(err)
	}
	if err := g.st.AppendEvent(ctx, core.Event{TaskID: "alpha-task", Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 41, "head_sha": gateHead})}); err != nil {
		g.t.Fatal(err)
	}
}

// endedStore refuses each write of background work whose context has ended, as
// a database does. The in-memory store takes it.
type endedStore struct {
	scopedTasks
	trace *workTrace
}

func (s endedStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if err := ctx.Err(); err != nil {
		return core.Task{}, err
	}
	return s.scopedTasks.ApplyTaskCommand(ctx, lease, id, command)
}

// ReconcileVerificationDeliveries is the first pass of the order clock after
// the check-status deadlines.
func (s endedStore) ReconcileVerificationDeliveries(ctx context.Context) error {
	s.trace.note(ctx, "after the deadlines")
	return s.scopedTasks.ReconcileVerificationDeliveries(ctx)
}

func (s endedStore) AppendEvent(ctx context.Context, event core.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.scopedTasks.AppendEvent(ctx, event)
}

func (s endedStore) RecordRiskRating(ctx context.Context, rating core.RiskRating) (core.RiskRating, bool, error) {
	if err := ctx.Err(); err != nil {
		return core.RiskRating{}, false, err
	}
	return s.scopedTasks.RecordRiskRating(ctx, rating)
}

func (s endedStore) RecordMonitorFailure(ctx context.Context, repository, category, detail string, until time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.scopedTasks.RecordMonitorFailure(ctx, repository, category, detail, until)
}

func (s endedStore) AuditMonitor(ctx context.Context, kind string, payload map[string]any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.scopedTasks.AuditMonitor(ctx, kind, payload)
}

// step waits until the timed worker of alpha has handled the event.
func (g *gateRig) step(event string) {
	g.t.Helper()
	for received(g.t, "the timed worker's "+event, g.forge.stepped) != "alpha "+event {
	}
}

// readyIssue is the delivery of a ready issue.
func readyIssue(number int) string {
	return fmt.Sprintf(`{"action":"labeled","label":{"name":%q},"issue":{"number":%d,"title":"Ready","body":"Text","state":"open","html_url":"https://github.com/acme/app/issues/%d"},"repository":{"full_name":"acme/app"}}`, githubtrigger.ReadyLabel, number, number)
}

// issueTasks returns the state of each task that was taken in from an issue.
func (g *gateRig) issueTasks() map[string]core.TaskState {
	g.t.Helper()
	tasks, err := scopedTasks{g.st}.ListTasksFiltered(store.WithWorkspace(g.ctx, "alpha"), store.TaskFilter{})
	if err != nil {
		g.t.Fatal(err)
	}
	states := map[string]core.TaskState{}
	for _, task := range tasks {
		states[task.Source] = task.State
	}
	return states
}

// record returns the kinds of the events of alpha's task, in their order, and
// what the monitor stores of its polls.
func (g *gateRig) record() []string {
	g.t.Helper()
	var kinds []string
	ctx := store.WithWorkspace(g.ctx, "alpha")
	tasks, err := scopedTasks{g.st}.ListTasksFiltered(ctx, store.TaskFilter{})
	if err != nil {
		g.t.Fatal(err)
	}
	for _, task := range tasks {
		for _, event := range g.events("alpha", task.ID) {
			kinds = append(kinds, event.Kind)
		}
	}
	status, err := g.st.MonitorStatus(ctx, true, time.Now())
	if err != nil {
		g.t.Fatal(err)
	}
	for _, activity := range status.Activity {
		kinds = append(kinds, activity.Kind)
	}
	if status.CurrentError != "" {
		kinds = append(kinds, "monitor failure: "+status.CurrentError)
	}
	return kinds
}

// Every GitHub request of background work asks the stored state right before it
// goes out. Each row starts one background entry as the server does and lists
// the requests that it makes in a live workspace. For each of these requests
// the case then holds its answer, archives the workspace with no notice, lets
// the answer go, and requires that no other request follows, also when a
// restore came before the answer. What the entry recorded is then the start of
// what the live entry records, so a refusal is never a failure of GitHub, a
// result, or a success.
func TestArchiveGitHubGate(t *testing.T) {
	for _, entry := range []struct {
		name string
		// head is the commit of the pull request.
		head  string
		seed  func(*gateRig)
		start func(*gateRig)
		// among names requests that the live entry must make.
		among []string
		// kept is the request after which the entry finishes its record, although
		// a later request is refused.
		kept string
	}{
		{"start-up checks", gateMoved, (*gateRig).approved, func(g *gateRig) { g.lifecycle.startupReads() }, slices.Concat(gatePolicyRead, gatePolicyRead), ""},
		{"timed read", gateMoved, func(g *gateRig) {
			g.approved()
			g.hub.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Task, TaskID: "alpha-task"})
			g.step("task")
		}, func(g *gateRig) {
			g.forge.advance(2 * dispatch.GitHubFallbackInterval)
			g.forge.fires <- g.forge.now()
			g.step("fire")
		}, slices.Concat(gatePolicyRead, gatePolicyRead), ""},
		{"monitor", gateHead, nil, func(g *gateRig) {
			g.deliver("push", `{"ref":"refs/heads/main","repository":{"full_name":"acme/app"}}`)
		}, []string{"GET /repos/acme/app/commits/main", "GET /repos/acme/app/commits page 1"}, ""},
		{"clock pass", gateHead, func(g *gateRig) {
			received(g.t, "the first clock pass", g.forge.clocks)
			g.approved()
			ctx := store.WithWorkspace(g.ctx, "alpha")
			if _, err := g.st.RecordCheckStatusDeadline(ctx, "alpha-task", gateHead, time.Now().Add(-time.Minute), core.Event{TaskID: "alpha-task", Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": gateHead, "reason": "pending"})}); err != nil {
				g.t.Fatal(err)
			}
		}, func(g *gateRig) {
			g.forge.advance(time.Minute)
			g.hub.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Deadline})
			received(g.t, "the clock pass", g.forge.clocks)
		}, []string{gateChecks + "/check-runs", gateChecks + "/status", gateMerge}, ""},
		{"checks delivery", gateHead, (*gateRig).approved, func(g *gateRig) {
			g.deliver("check_suite", `{"action":"completed","check_suite":{"head_sha":"`+gateHead+`","head_branch":"conveyor/alpha-task","pull_requests":[{"head":{"ref":"conveyor/alpha-task"}}]},"repository":{"full_name":"acme/app"}}`)
		}, []string{gateChecks + "/check-runs", gateChecks + "/status", gateMerge}, ""},
		{"issue intake poll", gateHead, nil, func(g *gateRig) {
			g.lifecycle.pollIssues(g.d.PollOnce)(store.WithWorkspace(g.ctx, "alpha"))
		}, slices.Concat([]string{"GET /repos/acme/app/issues"}, gateIssueWrites), gateIssueWrites[2]},
		{"ready issue delivery", gateHead, nil, func(g *gateRig) {
			g.deliver("issues", readyIssue(7))
		}, gateIssueWrites, gateIssueWrites[2]},
		{"feedback of a deployment", gateHead, func(g *gateRig) {
			ctx := store.WithWorkspace(g.owner, "alpha")
			if _, err := g.st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production", GitHubEnvironments: []string{"production"}, TrackedBranches: map[string]string{"app": "main"}}); err != nil {
				g.t.Fatal(err)
			}
		}, func(g *gateRig) {
			g.deliver("deployment_status", `{"deployment_status":{"state":"success","environment":"production","created_at":"2026-12-24T10:00:00Z"},"deployment":{"sha":"`+gateHead+`"},"repository":{"full_name":"acme/app"}}`)
		}, []string{"GET /repos/acme/app/commits/heads/main", "GET /repos/acme/app/compare/" + gateHead + "..." + gateBase + " page 1"}, ""},
	} {
		t.Run(entry.name, func(t *testing.T) {
			prepare := func(t *testing.T) *gateRig {
				g := newGateRig(t, entry.head)
				g.awaitRunning()
				if entry.seed != nil {
					entry.seed(g)
				}
				if early := g.forge.seen(); len(early) != 0 {
					t.Fatalf("requests before the entry: %v", early)
				}
				return g
			}
			g := prepare(t)
			entry.start(g)
			live, recorded := g.forge.seen(), g.record()
			g.stop()
			rest := entry.among
			for _, request := range live {
				if len(rest) > 0 && request == rest[0] {
					rest = rest[1:]
				}
			}
			if len(live) < 3 || len(rest) != 0 {
				t.Fatalf("the live entry made %v, and %v is missing", live, rest)
			}
			for at := 1; at < len(live); at++ {
				for _, restored := range []bool{false, true} {
					t.Run(fmt.Sprintf("%d restored=%t", at, restored), func(t *testing.T) {
						g := prepare(t)
						g.forge.hold(at)
						done := make(chan struct{})
						go func() {
							defer close(done)
							entry.start(g)
						}()
						received(t, "request "+live[at-1], g.forge.held)
						g.archive("alpha", "alpha")
						if restored {
							g.restore("alpha")
						}
						g.release()
						received(t, "the end of the entry", done)
						if got := g.forge.seen(); !slices.Equal(got, live[:at]) {
							t.Fatalf("after an archive during %s the entry sent %v, want nothing more", live[at-1], got[min(at, len(got)):])
						}
						if got := g.record(); len(got) > len(recorded) || !slices.Equal(got, recorded[:len(got)]) {
							t.Fatalf("after an archive during %s the entry recorded %v, want a start of %v", live[at-1], got, recorded)
						} else if live[at-1] == entry.kept && len(got) != len(recorded) {
							t.Fatalf("after an archive during %s the entry recorded %v, want all of %v: nothing lists the issue again", live[at-1], got, recorded)
						}
					})
				}
			}
		})
	}
}

// A clock pass that waits for a task through a whole archive and restore does
// nothing for the old run: it reads no check, it keeps the deadline, and none of
// its later passes runs. The next fire is admitted in the new run and reads the
// check once. The pass and its run come from the queue's own alarm.
func TestArchiveClockPass(t *testing.T) {
	g := newGateRig(t, gateHead)
	g.awaitRunning()
	if err := received(t, "the first clock pass", g.forge.clocks); err != nil {
		t.Fatal(err)
	}
	g.approved()
	ctx := store.WithWorkspace(g.ctx, "alpha")
	if _, err := g.st.RecordCheckStatusDeadline(ctx, "alpha-task", gateHead, time.Now().Add(-time.Minute), core.Event{TaskID: "alpha-task", Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": gateHead, "reason": "pending"})}); err != nil {
		t.Fatal(err)
	}
	g.trace.clear()
	fire := func() {
		g.forge.advance(time.Minute)
		g.hub.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Deadline})
	}
	recorded := g.record()
	err := g.st.WithTaskSideEffectLock(ctx, "alpha-task", func(context.Context) error {
		fire()
		reached(t, "the clock pass does not wait for the task", func() bool { return lifecycleStack("dispatch.(*Dispatcher).fireCheckStatusDeadline") })
		g.archive("alpha", "alpha")
		g.restore("alpha")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := received(t, "the end of the old clock pass", g.forge.clocks); !store.WorkspaceWorkOver(err) {
		t.Fatalf("the old clock pass = %v, want the refusal of an ended run", err)
	}
	task, err := g.st.GetTask(ctx, "alpha-task")
	if err != nil {
		t.Fatal(err)
	}
	if got := g.record(); len(g.forge.seen()) != 0 || task.CheckStatusDeadline == nil || !slices.Equal(got, recorded) || slices.Contains(g.trace.of("alpha"), "after the deadlines") {
		t.Fatalf("the old clock pass sent %v, left the deadline %v, recorded %v, and ran %v", g.forge.seen(), task.CheckStatusDeadline, got[len(recorded):], g.trace.of("alpha"))
	}
	fire()
	if err := received(t, "the clock pass of the new run", g.forge.clocks); err != nil {
		t.Fatal(err)
	}
	if task, err = g.st.GetTask(ctx, "alpha-task"); err != nil || task.State != core.TaskMerged || !slices.Contains(g.trace.of("alpha"), "after the deadlines") {
		t.Fatalf("after the new pass the task is %s err=%v steps=%v", task.State, err, g.trace.of("alpha"))
	}
	if reads := slices.DeleteFunc(g.forge.seen(), func(request string) bool { return request != gateChecks+"/check-runs" }); len(reads) != 1 {
		t.Fatalf("%d check reads after the restore, want 1", len(reads))
	}
}

// An issue that waits for another one's intake through a whole archive and
// restore creates no task and moves no label, whether a delivery or a poll
// brought it. A fresh delivery takes it in once.
func TestArchiveIssueWait(t *testing.T) {
	for name, start := range map[string]func(*gateRig){
		"delivery": func(g *gateRig) { g.deliver("issues", readyIssue(7)) },
		"poll": func(g *gateRig) {
			g.lifecycle.pollIssues(g.d.PollOnce)(store.WithWorkspace(g.ctx, "alpha"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, gateHead)
			g.awaitRunning()
			// The first issue holds the intake while GitHub creates its label:
			// a token, two pages of repositories, and the label.
			g.forge.hold(4)
			ended := make(chan struct{}, 2)
			run := func(work func(*gateRig)) {
				go func() {
					work(g)
					ended <- struct{}{}
				}()
			}
			run(func(g *gateRig) { g.deliver("issues", readyIssue(8)) })
			received(t, "the label of the first issue", g.forge.held)
			run(start)
			reached(t, "the second issue does not wait for the intake", func() bool { return stackCount("dispatch.(*Dispatcher).TakeInReadyIssue(") == 2 })
			before := g.forge.seen()
			g.archive("alpha", "alpha")
			g.restore("alpha")
			g.release()
			received(t, "the end of the first issue", ended)
			received(t, "the end of the second issue", ended)
			if got, tasks := g.forge.seen(), g.issueTasks(); !slices.Equal(got, before) || len(tasks) != 1 || tasks["github:acme/app#8"] == "" {
				t.Fatalf("after the restore the old work sent %v and left the tasks %v, want no request and only the first issue's task", got[len(before):], tasks)
			}
			g.deliver("issues", readyIssue(7))
			if tasks := g.issueTasks(); tasks["github:acme/app#7"] != core.TaskQueued || len(tasks) != 2 {
				t.Fatalf("after a fresh delivery the tasks are %v, want the second issue taken in once", tasks)
			}
		})
	}
}

func stackCount(frame string) int {
	buffer := make([]byte, 4<<20)
	return strings.Count(string(buffer[:runtime.Stack(buffer, true)]), frame)
}

// A delivery belongs to the run in which the receiver took it, before it
// recorded it. A whole archive and restore between the record and the work
// therefore ends it. It stays recorded, and a new delivery works.
func TestArchiveDeliveryRun(t *testing.T) {
	g := newGateRig(t, gateHead)
	g.awaitRunning()
	deliveries := g.server.GitHubWebhooks
	g.server.GitHubWebhooks = heldDeliveries{deliveries, func() {
		g.archive("alpha", "alpha")
		g.restore("alpha")
	}}
	if code := g.deliverAs("old", "issues", readyIssue(7)); code != http.StatusAccepted || len(g.forge.seen()) != 0 || len(g.issueTasks()) != 0 {
		t.Fatalf("the old delivery: status=%d requests=%v tasks=%v, want 202 and no work", code, g.forge.seen(), g.issueTasks())
	}
	g.server.GitHubWebhooks = deliveries
	if code := g.deliverAs("old", "issues", readyIssue(7)); code != http.StatusOK || len(g.issueTasks()) != 0 {
		t.Fatalf("the old delivery again: status=%d tasks=%v, want 200 for a recorded one and no work", code, g.issueTasks())
	}
	if code := g.deliverAs("new", "issues", readyIssue(7)); code != http.StatusAccepted || g.issueTasks()["github:acme/app#7"] != core.TaskQueued {
		t.Fatalf("a new delivery: status=%d tasks=%v, want the issue taken in", code, g.issueTasks())
	}

	// An unreadable state is neither live nor archived. A delivery that comes
	// then is not recorded, and one whose work meets it is forgotten after its
	// attempts, so GitHub can send both again.
	for name, during := range map[string]func(){
		"before":      func() { g.unread.Store(true) },
		"at the work": func() { g.server.GitHubWebhooks = heldDeliveries{deliveries, func() { g.unread.Store(true) }} },
	} {
		sent := len(g.forge.seen())
		during()
		want := http.StatusInternalServerError
		if name != "before" {
			want = http.StatusAccepted
		}
		if code := g.deliverAs(name, "issues", readyIssue(9)); code != want || len(g.forge.seen()) != sent || len(g.issueTasks()) != 1 {
			t.Fatalf("unreadable %s: status=%d requests=%v tasks=%v, want %d and no work", name, code, g.forge.seen()[sent:], g.issueTasks(), want)
		}
		g.unread.Store(false)
		g.server.GitHubWebhooks = deliveries
		if code := g.deliverAs(name, "ping", `{}`); code != http.StatusAccepted {
			t.Fatalf("unreadable %s: the same delivery sent again answers %d, want 202", name, code)
		}
	}
}

// A push whose monitor poll waits for its retry sends nothing more after an
// archive, also when a restore follows. An unreadable state is no failure of
// GitHub.
func TestArchiveMonitorPoll(t *testing.T) {
	const push = `{"ref":"refs/heads/main","repository":{"full_name":"acme/app"}}`
	for name, change := range map[string]func(*gateRig){
		"live":                func(*gateRig) {},
		"archive":             func(g *gateRig) { g.archive("alpha", "alpha") },
		"archive and restore": func(g *gateRig) { g.archive("alpha", "alpha"); g.restore("alpha") },
		"unreadable state":    func(g *gateRig) { g.unread.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, gateHead)
			g.awaitRunning()
			failures := 1
			g.forge.answer = func(request string) *httptest.ResponseRecorder {
				if request != "GET /repos/acme/app/commits/main" || failures == 0 {
					return nil
				}
				failures--
				w := httptest.NewRecorder()
				w.WriteHeader(http.StatusBadGateway)
				return w
			}
			waited := 0
			g.polls.Sleep = func(ctx context.Context, _ time.Duration) error {
				if ctx.Err() == nil {
					waited++
					change(g)
				}
				return ctx.Err()
			}
			g.deliver("push", push)
			want := []string{"POST /app/installations/12/access_tokens", "GET /installation/repositories", "GET /installation/repositories page 2", "GET /repos/acme/app/commits/main"}
			if name == "live" {
				want = append(want, "GET /repos/acme/app/commits/main", "GET /repos/acme/app/commits page 1")
			}
			recorded := g.record()
			if got := g.forge.seen(); waited != 1 || !slices.Equal(got, want) {
				t.Fatalf("after %d waits the push sent %v, want %v after one", waited, got, want)
			}
			// The one failure that GitHub did give stays recorded.
			if retries := slices.DeleteFunc(recorded, func(kind string) bool { return kind != "monitor.retry" && kind != "monitor.terminal_failure" }); len(retries) != 1 {
				t.Fatalf("recorded failures=%v, want the one that GitHub gave", retries)
			}
		})
	}
}

// An archive in the middle of an issue's intake loses no issue, although its
// notice cancels the poll. Once GitHub was asked to move the labels, no later
// poll lists the issue, so its task finishes its intake during the archive.
// Before that the issue stays ready, and the first poll after the restore takes
// it in. Each way ends with one task, one finish, and one dispatch, and no
// GitHub request starts after the archive.
func TestArchiveIssueFinish(t *testing.T) {
	testArchiveIssueFinish(t, func(t *testing.T) rigOptions { return rigOptions{} })
}

func testArchiveIssueFinish(t *testing.T, options func(*testing.T) rigOptions) {
	const label, move, comment = "POST /repos/acme/app/labels", "PATCH /repos/acme/app/issues/%d", "POST /repos/acme/app/issues/%d/comments"
	for i, c := range []struct {
		// held is the request whose answer waits while the workspace is
		// archived.
		name, held string
		delivery   bool
		// during is the state of the task in the archived workspace.
		during core.TaskState
	}{
		{"poll, held comment", comment, false, core.TaskQueued},
		{"poll, held label move", move, false, core.TaskQueued},
		{"poll, labels not moved", label, false, core.TaskClaiming},
		{"delivery, held comment", comment, true, core.TaskQueued},
		{"delivery, labels not moved", label, true, core.TaskClaiming},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Cases that share a database have an issue each.
			number := 7 + i
			source := fmt.Sprintf("github:acme/app#%d", number)
			g := newGateRigOn(t, gateHead, options(t))
			g.awaitRunning()
			known := len(g.issueTasks())
			// GitHub lists the issue until its labels moved.
			moved := false
			g.forge.answer = func(request string) *httptest.ResponseRecorder {
				moved = moved || request == fmt.Sprintf(move, number)
				if request != "GET /repos/acme/app/issues" {
					return nil
				}
				listed := []any{}
				if !moved {
					listed = append(listed, map[string]any{"number": number, "title": "Ready", "body": "Text", "html_url": fmt.Sprintf("https://github.com/acme/app/issues/%d", number)})
				}
				w := httptest.NewRecorder()
				_ = json.NewEncoder(w).Encode(listed)
				return w
			}
			ticks, ended := make(chan time.Time), make(chan struct{}, 16)
			// The daemon's own issue poll. It starts with a poll at once.
			poll := func() {
				startIssueIntakePoll(g.ctx, time.Minute, g.lifecycle.polled, g.lifecycle.pollIssues(func(ctx context.Context) {
					g.d.PollOnce(ctx)
					if workspace, _ := store.WorkspaceFromContext(ctx); workspace == "alpha" {
						ended <- struct{}{}
					}
				}), func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }, t.Logf)
			}
			held := c.held
			if strings.Contains(held, "%d") {
				held = fmt.Sprintf(held, number)
			}
			g.forge.holdRequest(held)
			if c.delivery {
				go func() {
					g.deliverAs(fmt.Sprintf("issue-%d", number), "issues", readyIssue(number))
					ended <- struct{}{}
				}()
			} else {
				poll()
			}
			received(t, "the held request", g.forge.held)
			sent := g.forge.seen()
			g.archive("alpha", "alpha")
			// The notice has cancelled the run and all that derives from it.
			reached(t, "the notice does not stop the workspace", func() bool {
				g.lifecycle.mu.Lock()
				defer g.lifecycle.mu.Unlock()
				return g.lifecycle.runs["alpha"] == nil
			})
			g.release()
			received(t, "the end of the intake", ended)
			if got := g.forge.seen(); !slices.Equal(got, sent) {
				t.Fatalf("after the archive the intake sent %v", got[len(sent):])
			}
			if tasks := g.issueTasks(); len(tasks) != known+1 || tasks[source] != c.during {
				t.Fatalf("during the archive the tasks are %v, want the issue's task %s", tasks, c.during)
			}
			g.awaitStopped()
			g.restore("alpha")
			g.awaitRunning()
			if c.delivery {
				poll()
			} else {
				ticks <- time.Now()
			}
			received(t, "the first poll after the restore", ended)
			ticks <- time.Now()
			received(t, "the second poll after the restore", ended)
			if tasks := g.issueTasks(); len(tasks) != known+1 || tasks[source] != core.TaskQueued {
				t.Fatalf("after the restore the tasks are %v, want the issue's task taken in once", tasks)
			}
			finishes, dispatches := g.intakes(source)
			if want := g.dispatchesPerIntake(); finishes != 1 || dispatches != want {
				t.Fatalf("the intake finished %d times with %d dispatches, want 1 and %d", finishes, dispatches, want)
			}
		})
	}
}

// intakes counts the finished intakes of the tasks of one source and the
// dispatch jobs that they queued.
func (g *gateRig) intakes(source string) (finishes, dispatches int) {
	g.t.Helper()
	ctx := store.WithWorkspace(g.ctx, "alpha")
	tasks, err := scopedTasks{g.st}.ListTasksFiltered(ctx, store.TaskFilter{})
	if err != nil {
		g.t.Fatal(err)
	}
	for _, task := range tasks {
		if task.Source != source {
			continue
		}
		for _, event := range g.events("alpha", task.ID) {
			if event.Kind == "task.state_changed" && strings.Contains(string(event.Payload), string(core.TaskIntakeFinalize)) {
				finishes++
			}
		}
		args := queue.DispatchTaskArgs{WorkspaceID: "alpha", TaskID: task.ID}
		jobs, err := g.st.Log().Read(ctx, "alpha", logqueue.StreamFor(args.Kind(), args.UniqueKey()), 0, 0)
		if err != nil {
			g.t.Fatal(err)
		}
		dispatches += len(jobs)
	}
	return finishes, dispatches
}

// dispatchesPerIntake is one for a database, which queues the dispatch with the
// finish. The in-memory store has no durable dispatch job.
func (g *gateRig) dispatchesPerIntake() int {
	if g.st.IsDurable() {
		return 1
	}
	return 0
}

// Background work ends at the caller's own time limit, although its workspace
// still runs, and the caller learns that it did not finish.
func TestBackgroundWorkKeepsTheCallersLimit(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.awaitRunning()
	limited, cancel := context.WithTimeout(r.ctx, 10*time.Millisecond)
	defer cancel()
	err := r.lifecycle.background(limited, "alpha", func(ctx context.Context) error {
		if workspace, _ := store.WorkspaceFromContext(ctx); workspace != "alpha" {
			t.Errorf("workspace=%q", workspace)
		}
		received(t, "the end of the limited work", ctx.Done())
		return ctx.Err()
	})
	if err == nil || store.WorkspaceWorkOver(err) {
		t.Fatalf("err=%v, want the ended limit and no archive", err)
	}
	if err := r.lifecycle.background(r.ctx, "alpha", func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Fatalf("the workspace stopped with the work: %v", err)
	}
}
