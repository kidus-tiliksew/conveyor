package main

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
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
	r.d = dispatch.New(scopedTasks{r.st}, deployment, nil)
	r.d.DisableMemoryQueueForTest()
	r.d.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		r.reads.Add(1)
		return r.st.RuntimeConfig(ctx, deployment)
	}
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
		return &dispatch.StartupChecks{Dispatcher: r.d, Store: r.checks, Logf: t.Logf, Open: r.lifecycle.open, Sleep: func(ctx context.Context, _ time.Duration) error {
			// A retry waits until its workspace stops.
			<-ctx.Done()
			return ctx.Err()
		}}
	}
	r.d.WorkspaceOpen, r.d.ArchivedWorkspaceOf = r.lifecycle.open, r.lifecycle.archivedOf
	reader, ok := jobindex.ReaderOf(r.st.Log())
	if !ok {
		t.Fatal("the store's log keeps no job index")
	}
	queueOptions := logqueue.Options{WorkerID: "server", Changes: r.hub, Deadlines: r.observer.deadlines(dispatch.StoreDeadlines(r.st)), Admit: r.lifecycle.open}
	if options.noticeOnly {
		queueOptions.Admit = nil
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
	r.lifecycle.runtime = &tracedRuntime{r.runtime, r.trace}
	r.fallback = &dispatch.GitHubFallback{Dispatcher: r.d, Hub: r.hub, Webhooks: r.st.GitHubWebhookStatus, Accept: r.lifecycle.accept, Logf: t.Logf}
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

// A poll of the repository monitor asks the stored state before each GitHub
// request, so an archive during a request or during the wait for a retry ends
// the poll. A restore during that wait does not bring it back.
func TestArchiveMonitorPoll(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.awaitRunning()
	cfg := rigSettings("alpha")
	cfg.Monitor = config.MonitorConfig{Enabled: true, Repositories: []string{"app"}, PollInterval: time.Minute, StartupWindow: time.Hour}
	var requests, tokens int
	var answer func() error
	var sleeps func()
	records := &monitorRecords{Backend: r.st}
	polls := &monitorPoller{Store: r.st, Dispatcher: r.d, Open: r.lifecycle.open,
		Service: &monitor.Service{Store: records, WorkspaceID: "alpha", Enabled: true, Repositories: map[string]struct{}{"app": {}}},
		Config:  func(context.Context) (*config.Config, error) { return cfg, nil },
		Runner: func(context.Context, string, string) (func(context.Context, ...string) ([]byte, error), error) {
			tokens++
			return func(_ context.Context, args ...string) ([]byte, error) {
				requests++
				if err := answer(); err != nil {
					return nil, err
				}
				return quietMonitorRead(args...), nil
			}, nil
		},
		Sleep: func(ctx context.Context, _ time.Duration) error {
			if act := sleeps; act != nil && ctx.Err() == nil {
				sleeps = nil
				act()
			}
			return ctx.Err()
		},
	}
	failed := errors.New("GitHub does not answer")
	none := func() {}
	cycle := func() {
		r.archive("alpha", "alpha")
		r.restore("alpha")
	}
	for _, c := range []struct {
		name string
		// answer runs at each request, and sleeps during the first wait for a
		// retry.
		answer func() error
		sleeps func()
		// requests is the number of requests that reach GitHub.
		requests int
		failures int
		archived bool
	}{
		{"live after one failure", func() error {
			if requests == 1 {
				return failed
			}
			return nil
		}, none, 3, 1, false},
		{"archive during the wait for a retry", func() error { return failed }, func() { r.archive("alpha", "alpha") }, 1, 1, true},
		{"archive and restore during the wait for a retry", func() error { return failed }, cycle, 1, 1, false},
		{"archive during a request", func() error {
			if requests == 1 {
				r.archive("alpha", "alpha")
			}
			return nil
		}, none, 1, 0, true},
	} {
		requests, tokens, answer, sleeps, records.failures = 0, 0, c.answer, c.sleeps, 0
		ctx, open, err := r.lifecycle.accept(store.WithWorkspace(r.ctx, "alpha"), "alpha")
		if err != nil || !open {
			t.Fatalf("%s: the push is not accepted: open=%t err=%v", c.name, open, err)
		}
		err = polls.PushedRef(ctx, "acme/app", "refs/heads/main")
		if requests != c.requests || tokens != 1 {
			t.Fatalf("%s: %d GitHub requests with %d tokens, want %d and 1", c.name, requests, tokens, c.requests)
		}
		if err != nil {
			t.Fatalf("%s: err=%v, want none, so nothing tries the push again", c.name, err)
		}
		if records.failures != c.failures {
			t.Fatalf("%s: %d recorded failures, want the %d that GitHub gave", c.name, records.failures, c.failures)
		}
		if c.archived {
			r.restore("alpha")
		}
	}

	// An unreadable state sends no request, records no failure of GitHub, and
	// is an error, so the push is tried again. The first read is the poll's own
	// check.
	requests, answer = 0, func() error { return nil }
	records.failures = 0
	reads := 0
	polls.Open = func(ctx context.Context, id string) (bool, error) {
		if reads++; reads == 2 {
			return false, errors.New("state unavailable")
		}
		return r.lifecycle.open(ctx, id)
	}
	push := func() error {
		return polls.PushedRef(store.WithWorkspace(r.ctx, "alpha"), "acme/app", "refs/heads/main")
	}
	if err := push(); !errors.Is(err, errMonitorStateRead) || requests != 0 || records.failures != 0 {
		t.Fatalf("unreadable state: err=%v requests=%d recorded failures=%d, want the read error and neither", err, requests, records.failures)
	}
	if err := push(); err != nil || requests == 0 {
		t.Fatalf("the push tried again: err=%v requests=%d, want the poll", err, requests)
	}
}

// monitorRecords counts the failures that a poll records. A database refuses a
// write under a cancelled context, and the in-memory store does not.
type monitorRecords struct {
	store.Backend
	failures int
}

func (m *monitorRecords) RecordMonitorFailure(ctx context.Context, repository, category, detail string, until time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.failures++
	return m.Backend.RecordMonitorFailure(ctx, repository, category, detail, until)
}

// Work that was accepted while the state was unreadable carries the last count
// that the server read. It runs when that count still holds and never when the
// workspace was restored since, and nobody takes it as archived either.
func TestArchiveUnreadAcceptance(t *testing.T) {
	r := newLifecycleRig(t, rigOptions{})
	r.awaitRunning()
	unreadable := failedStates{errors.New("states unavailable")}
	accept := func(id string) context.Context {
		t.Helper()
		l := &workspaceLifecycle{state: unreadable, recheck: make(chan struct{}, 1)}
		l.observed.Store(r.lifecycle.observed.Load())
		ctx, open, err := l.accept(r.ctx, id)
		if open || err == nil || len(l.recheck) != 1 {
			t.Fatalf("open=%t err=%v rechecks=%d, want an error and one recheck", open, err, len(l.recheck))
		}
		return ctx
	}
	known, unknown := accept("alpha"), accept("other")
	if open, err := r.lifecycle.open(known, "alpha"); err != nil || !open {
		t.Fatalf("in the same run: open=%t err=%v, want open", open, err)
	}
	r.archive("alpha", "alpha")
	if open, err := r.lifecycle.open(known, "alpha"); err != nil || open {
		t.Fatalf("during the archive: open=%t err=%v, want closed", open, err)
	}
	r.restore("alpha")
	if open, err := r.lifecycle.open(known, "alpha"); open || !errors.Is(err, store.ErrWorkspaceRunUnknown) {
		t.Fatalf("after the restore: open=%t err=%v, want ErrWorkspaceRunUnknown", open, err)
	}
	if _, err := r.st.CreateWorkspace(r.owner, "other", "Other", rigSettings("other")); err != nil {
		t.Fatal(err)
	}
	if open, err := r.lifecycle.open(unknown, "other"); open || !errors.Is(err, store.ErrWorkspaceRunUnknown) {
		t.Fatalf("a workspace that the server had not read: open=%t err=%v, want ErrWorkspaceRunUnknown", open, err)
	}
}

type failedStates struct{ err error }

func (f failedStates) WorkspaceArchived(context.Context, string) (bool, error) { return false, f.err }

func (f failedStates) WorkspaceRunStates(context.Context, ...string) (map[string]store.WorkspaceRunState, error) {
	return nil, f.err
}
