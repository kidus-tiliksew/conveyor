package dispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// fakeClock drives the fallback's timers; no test waits real minutes.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	at      time.Time
	c       chan time.Time
	stopped bool
	fired   bool
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Timer(d time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{at: c.now.Add(d), c: make(chan time.Time, 1)}
	c.timers = append(c.timers, t)
	return t.c, func() {
		c.mu.Lock()
		t.stopped = true
		c.mu.Unlock()
	}
}

// Advance moves time and fires every live timer that falls due, reporting
// how many fired.
func (c *fakeClock) Advance(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	fired := 0
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.at.After(c.now) {
			t.fired = true
			t.c <- c.now
			fired++
		}
	}
	return fired
}

type fallbackStep struct {
	event string
	armed bool
	due   time.Time
}

// failingTasksStore fails task listing while fail is set. Its task and
// event reads wait while a fixture write holds write, so a fixture write
// that spans several store calls is seen whole, as one production
// transaction is.
type failingTasksStore struct {
	store.Store
	fail atomic.Bool
	// failEvents, when set, fails the event reads of the task it names, or of
	// every task when it is empty.
	failEvents atomic.Pointer[string]
	// failTask and failHolds fail the task row reads and the check status reads
	// in the same way, and failWith, when set, is the error of every such read.
	failTask, failHolds atomic.Pointer[string]
	failWith            atomic.Pointer[error]
	// failedTasks, failedHolds, and failedEvents count the reads that failed.
	failedTasks, failedHolds, failedEvents atomic.Int32
	// blockTask, when set, receives a value when a task row read starts. That
	// read then waits until its context ends.
	blockTask atomic.Pointer[chan struct{}]
	// lists counts the task lists that were read, and taskReads every task and
	// event read.
	lists, taskReads atomic.Int32
	// write is held by a fixture write that spans several store calls.
	write sync.RWMutex
	// observed, when set before the fallback starts, receives each read
	// that waited for a fixture write and each finished event read.
	observed chan gatedRead
}

// gatedRead is one read the store reports on observed: waited is true when
// the read waited for a fixture write, and false when an event read of the
// task finished.
type gatedRead struct {
	taskID string
	waited bool
}

// read takes the read side of write for one task or event read.
func (s *failingTasksStore) read(taskID string) func() {
	s.taskReads.Add(1)
	if !s.write.TryRLock() {
		s.observe(gatedRead{taskID: taskID, waited: true})
		s.write.RLock()
	}
	return s.write.RUnlock
}

// refuse returns the error of a read that failed covers, and counts it.
func (s *failingTasksStore) refuse(failed *atomic.Pointer[string], count *atomic.Int32, what string, taskIDs ...string) error {
	id := failed.Load()
	if id == nil || (*id != "" && !slices.Contains(taskIDs, *id)) {
		return nil
	}
	count.Add(1)
	if with := s.failWith.Load(); with != nil {
		return *with
	}
	return errors.New(what + " unavailable")
}

// eventsFail returns the error of an event read that failEvents covers.
func (s *failingTasksStore) eventsFail(taskID string) error {
	return s.refuse(&s.failEvents, &s.failedEvents, "events", taskID)
}

func (s *failingTasksStore) observe(r gatedRead) {
	if s.observed == nil {
		return
	}
	select {
	case s.observed <- r:
	default:
	}
}

func (s *failingTasksStore) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	defer s.read("")()
	s.lists.Add(1)
	if s.fail.Load() {
		return nil, errors.New("database unavailable")
	}
	return s.Store.ListTasksFiltered(ctx, filter)
}

func (s *failingTasksStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	if blocked := s.blockTask.Load(); blocked != nil {
		*blocked <- struct{}{}
		<-ctx.Done()
		return core.Task{}, ctx.Err()
	}
	defer s.read(id)()
	if err := s.refuse(&s.failTask, &s.failedTasks, "task", id); err != nil {
		return core.Task{}, err
	}
	return s.Store.GetTask(ctx, id)
}

func (s *failingTasksStore) ListCheckStatusEvents(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	if err := s.refuse(&s.failHolds, &s.failedHolds, "check status", taskIDs...); err != nil {
		return nil, err
	}
	return s.Store.ListCheckStatusEvents(ctx, taskIDs)
}

func (s *failingTasksStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	defer s.observe(gatedRead{taskID: taskID})
	defer s.read(taskID)()
	if err := s.eventsFail(taskID); err != nil {
		return nil, err
	}
	return s.Store.ListCompactEvents(ctx, taskID)
}

func (s *failingTasksStore) ListEventsAfter(ctx context.Context, taskID string, afterID int64) ([]core.Event, error) {
	defer s.observe(gatedRead{taskID: taskID})
	defer s.read(taskID)()
	if err := s.eventsFail(taskID); err != nil {
		return nil, err
	}
	return s.Store.ListEventsAfter(ctx, taskID, afterID)
}

type fallbackFixture struct {
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	st       *failingTasksStore
	hub      *changes.Hub
	clock    *fakeClock
	fallback *GitHubFallback
	steps    chan fallbackStep
	reads    atomic.Int32
	polls    atomic.Int32
	// pullRequests numbers the pull requests createWaitingTask records.
	pullRequests atomic.Int32
	// readMu guards readBranches, the branches ViewPullRequest read.
	readMu       sync.Mutex
	readBranches []string
	// limited, when set, makes ViewPullRequest answer rate limited with the
	// reset time it holds; a zero time names no reset time.
	limited atomic.Pointer[time.Time]
	webhook atomic.Bool
	// delivery, when set, is the stored last accepted delivery time the
	// Webhooks read reports; it takes precedence over webhook.
	delivery atomic.Pointer[time.Time]
	// statusFails makes the Webhooks read fail, and statusReads counts every
	// such read.
	statusFails atomic.Bool
	statusReads atomic.Int32
	monitor     atomic.Bool
	interval    atomic.Int64
	// monitorReads counts the reads of the monitor setting.
	monitorReads atomic.Int32
	// onMonitor runs inside the Monitor settings read, which a fire makes
	// after its merge-readiness read.
	onMonitor atomic.Pointer[func()]
	// betweenApprovalWrites, when set, runs in approveTask after the task
	// write and before its approval event.
	betweenApprovalWrites func()
	logMu                 sync.Mutex
	lines                 []string
	start                 time.Time
}

func newFallbackFixture(t *testing.T) *fallbackFixture {
	t.Helper()
	return newFallbackFixtureOn(t, store.NewMemory())
}

func newFallbackFixtureOn(t *testing.T, memory store.Store) *fallbackFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test"))
	hub := memory.(interface{ Changes() *changes.Hub }).Changes()
	f := &fallbackFixture{t: t, ctx: ctx, cancel: cancel, st: &failingTasksStore{Store: memory}, hub: hub, steps: make(chan fallbackStep, 64)}
	f.start = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	f.clock = &fakeClock{now: f.start}
	d := New(f.st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	forbidMergeCalls(t, d)
	d.ViewPullRequest = func(_ context.Context, _, branch string) (githubtrigger.PullRequest, error) {
		f.reads.Add(1)
		f.readMu.Lock()
		f.readBranches = append(f.readBranches, branch)
		f.readMu.Unlock()
		if reset := f.limited.Load(); reset != nil {
			return githubtrigger.PullRequest{}, fmt.Errorf("view pull request for branch %s: %w", branch, githubtrigger.RateLimitedError(*reset, errors.New("GitHub REST status 403: API rate limit exceeded for installation")))
		}
		return githubtrigger.PullRequest{}, fmt.Errorf("%w for branch %s", githubtrigger.ErrPullRequestNotFound, branch)
	}
	f.fallback = &GitHubFallback{
		Dispatcher: d, Hub: hub,
		Workspaces: func(context.Context) ([]string, error) { return []string{"test"}, nil },
		Webhooks: func(context.Context, string) (core.GitHubWebhookStatus, error) {
			f.statusReads.Add(1)
			if f.statusFails.Load() {
				return core.GitHubWebhookStatus{}, errors.New("status unavailable")
			}
			if at := f.delivery.Load(); at != nil {
				delivered := *at
				return core.GitHubWebhookStatus{LastDeliveryAt: &delivered}, nil
			}
			if f.webhook.Load() {
				at := f.clock.Now()
				return core.GitHubWebhookStatus{LastDeliveryAt: &at}, nil
			}
			return core.GitHubWebhookStatus{}, nil
		},
		Monitor: func(context.Context, string) (bool, time.Duration, error) {
			f.monitorReads.Add(1)
			if hook := f.onMonitor.Swap(nil); hook != nil {
				(*hook)()
			}
			return f.monitor.Load(), time.Duration(f.interval.Load()), nil
		},
		PollMonitor: func(context.Context, string) error {
			f.polls.Add(1)
			return nil
		},
		Now: f.clock.Now, Timer: f.clock.Timer,
		Logf: func(format string, args ...any) {
			f.logMu.Lock()
			f.lines = append(f.lines, fmt.Sprintf(format, args...))
			f.logMu.Unlock()
		},
		Stepped: func(_, event string, armed bool, due time.Time) { f.steps <- fallbackStep{event, armed, due} },
	}
	t.Cleanup(func() {
		cancel()
		f.fallback.Wait()
	})
	return f
}

func (f *fallbackFixture) run() fallbackStep {
	f.t.Helper()
	f.fallback.Start(f.ctx, []string{"test"})
	return f.await("start")
}

// await waits for the workspace goroutine to finish handling an event of
// the kind. One write can raise several task notices, so earlier steps of
// other kinds are skipped; none of them calls GitHub.
func (f *fallbackFixture) await(event string) fallbackStep {
	f.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-f.steps:
			if s.event == event {
				return s
			}
		case <-deadline:
			f.t.Fatalf("fallback did not handle a %s event", event)
			return fallbackStep{}
		}
	}
}

// awaitTask waits for a handled task notice that leaves the timer armed or
// stopped as wanted. A write such as a close raises several notices, and
// one handled after a fire may report an earlier state, so other task
// steps are skipped; the call fails if none matches within five seconds.
func (f *fallbackFixture) awaitTask(armed bool) fallbackStep {
	f.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-f.steps:
			if s.event == "task" && s.armed == armed {
				return s
			}
			if s.event == "fire" {
				f.t.Fatalf("unexpected fire %+v while waiting for a task notice", s)
			}
		case <-deadline:
			f.t.Fatalf("no task notice left the timer armed=%t", armed)
			return fallbackStep{}
		}
	}
}

// quiet asserts the goroutine handles no fire.
func (f *fallbackFixture) quiet() {
	f.t.Helper()
	for {
		select {
		case s := <-f.steps:
			if s.event == "fire" {
				f.t.Fatalf("unexpected fire %+v", s)
			}
		case <-time.After(20 * time.Millisecond):
			return
		}
	}
}

// advance moves the clock; when a timer falls due it waits for the fire.
func (f *fallbackFixture) advance(d time.Duration) (fallbackStep, bool) {
	f.t.Helper()
	if f.clock.Advance(d) == 0 {
		return fallbackStep{}, false
	}
	return f.await("fire"), true
}

func (f *fallbackFixture) createTask(id string, state core.TaskState) {
	f.t.Helper()
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		f.t.Fatal(err)
	}
	// Creation records a task event in production; raise its notice.
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: "task.note", Payload: core.JSONPayload(map[string]any{"note": "created"})}); err != nil {
		f.t.Fatal(err)
	}
}

// createWaitingTask creates a task with a recorded pull request, so it
// waits on GitHub in any open state (waitsOnGitHub).
func (f *fallbackFixture) createWaitingTask(id string, state core.TaskState) {
	f.t.Helper()
	f.createTask(id, state)
	openPullRequest(f.t, f.st, f.ctx, id, 100+int(f.pullRequests.Add(1)), "head-"+id)
}

func (f *fallbackFixture) closeTask(id string) {
	f.t.Helper()
	if _, err := taskops.New(f.st.Store).Perform(f.ctx, id, taskops.Command{Kind: core.TaskCancel}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fallbackFixture) errorLines(substr string) []string {
	f.logMu.Lock()
	defer f.logMu.Unlock()
	var out []string
	for _, line := range f.lines {
		if strings.Contains(line, substr) {
			out = append(out, line)
		}
	}
	return out
}

// TestGitHubFallbackWebhookWorkspaceMakesNoTimedCall: a workspace with
// webhook delivery arms no timer, so a waiting task and an enabled monitor
// cause no GitHub call across ten minutes beyond the one start-up monitor
// poll (req-quiet-idle-runtime AC-3.5; component-runtime, Timed GitHub
// fallback).
func TestGitHubFallbackWebhookWorkspaceMakesNoTimedCall(t *testing.T) {
	f := newFallbackFixture(t)
	f.webhook.Store(true)
	f.monitor.Store(true)
	f.createWaitingTask("waiting", core.TaskQueued)
	if s := f.run(); s.armed {
		t.Fatalf("webhook workspace armed: %+v", s)
	}
	f.createWaitingTask("another", core.TaskRunning)
	if s := f.awaitTask(false); s.armed {
		t.Fatalf("task notice armed a webhook workspace: %+v", s)
	}
	for range 10 {
		if _, fired := f.advance(time.Minute); fired {
			t.Fatal("a timer fired for a webhook workspace")
		}
	}
	if f.reads.Load() != 0 || f.polls.Load() != 1 {
		t.Fatalf("reads=%d polls=%d, want no timed call and one start-up poll", f.reads.Load(), f.polls.Load())
	}
}

// TestGitHubFallbackRunsOnlyWhileATaskWaits: without webhook delivery, an
// idle workspace arms nothing; the task notice that makes a task wait arms
// the timer and the first read comes one minute later; reads repeat at most
// once a minute; the timer stops once no task waits and restarts on a later
// notice.
func TestGitHubFallbackRunsOnlyWhileATaskWaits(t *testing.T) {
	f := newFallbackFixture(t)
	if s := f.run(); s.armed {
		t.Fatalf("idle workspace armed: %+v", s)
	}
	if _, fired := f.advance(10 * time.Minute); fired || f.reads.Load() != 0 {
		t.Fatalf("idle workspace fired or read: reads=%d", f.reads.Load())
	}
	notice := f.clock.Now()
	f.createWaitingTask("waiting", core.TaskQueued)
	s := f.awaitTask(true)
	if !s.armed || !s.due.Equal(notice.Add(time.Minute)) {
		t.Fatalf("notice step=%+v, want armed for %s", s, notice.Add(time.Minute))
	}
	if _, fired := f.advance(59 * time.Second); fired {
		t.Fatal("fired before one minute")
	}
	if s, fired := f.advance(time.Second); !fired || !s.armed || f.reads.Load() != 1 {
		t.Fatalf("first fire=%+v fired=%t reads=%d", s, fired, f.reads.Load())
	}
	if _, fired := f.advance(30 * time.Second); fired {
		t.Fatal("fired twice within a minute")
	}
	if _, fired := f.advance(30 * time.Second); !fired || f.reads.Load() != 2 {
		t.Fatalf("second fire reads=%d", f.reads.Load())
	}
	f.closeTask("waiting")
	if s := f.awaitTask(true); !s.armed {
		t.Fatalf("closing notice while armed=%+v", s)
	}
	if s, fired := f.advance(time.Minute); !fired || s.armed || f.reads.Load() != 2 {
		t.Fatalf("fire after the task closed=%+v fired=%t reads=%d, want stopped without a read", s, fired, f.reads.Load())
	}
	if _, fired := f.advance(10 * time.Minute); fired {
		t.Fatal("stopped timer fired")
	}
	f.createWaitingTask("again", core.TaskRunning)
	if s := f.awaitTask(true); !s.armed {
		t.Fatalf("restart step=%+v", s)
	}
	if _, fired := f.advance(time.Minute); !fired || f.reads.Load() != 3 {
		t.Fatalf("restarted timer reads=%d", f.reads.Load())
	}
}

// TestGitHubFallbackArmsForTaskWaitingAtStart: a task already waiting when
// the daemon starts arms the timer; the first timed read follows the
// start-up read by one minute.
func TestGitHubFallbackArmsForTaskWaitingAtStart(t *testing.T) {
	f := newFallbackFixture(t)
	f.createTask("parked-with-pr", core.TaskParked)
	openPullRequest(t, f.st, f.ctx, "parked-with-pr", 51, "parked-head")
	s := f.run()
	if !s.armed || !s.due.Equal(f.start.Add(time.Minute)) {
		t.Fatalf("start step=%+v", s)
	}
	if _, fired := f.advance(time.Minute); !fired || f.reads.Load() != 1 {
		t.Fatalf("reads=%d", f.reads.Load())
	}
}

// TestGitHubFallbackNoticeDuringFireRearms: a task that starts waiting while
// a fire runs, after the fire found no waiting task, re-arms the stopped
// timer from its buffered notice instead of being lost.
func TestGitHubFallbackNoticeDuringFireRearms(t *testing.T) {
	f := newFallbackFixture(t)
	f.createWaitingTask("first", core.TaskQueued)
	if s := f.run(); !s.armed {
		t.Fatalf("start step=%+v", s)
	}
	f.closeTask("first")
	f.awaitTask(true)
	hook := func() { f.createWaitingTask("during-fire", core.TaskQueued) }
	f.onMonitor.Store(&hook)
	if s, fired := f.advance(time.Minute); !fired || s.armed {
		t.Fatalf("fire step=%+v fired=%t, want stopped", s, fired)
	}
	if s := f.awaitTask(true); !s.armed {
		t.Fatalf("buffered notice step=%+v, want re-armed", s)
	}
	if _, fired := f.advance(time.Minute); !fired || f.reads.Load() != 1 {
		t.Fatalf("re-armed timer reads=%d", f.reads.Load())
	}
}

// TestGitHubFallbackFailedReadKeepsTimer: a failed merge-readiness read
// writes one error line and keeps the timer armed; the next minute reads
// again.
func TestGitHubFallbackFailedReadKeepsTimer(t *testing.T) {
	f := newFallbackFixture(t)
	f.createWaitingTask("waiting", core.TaskQueued)
	if s := f.run(); !s.armed {
		t.Fatalf("start step=%+v", s)
	}
	f.st.fail.Store(true)
	if s, fired := f.advance(time.Minute); !fired || !s.armed {
		t.Fatalf("failed fire=%+v fired=%t, want still armed", s, fired)
	}
	if lines := f.errorLines(`level=error msg="timed GitHub check failed" workspace=test step=merge_readiness`); len(lines) != 1 || !strings.Contains(lines[0], "database unavailable") {
		t.Fatalf("lines=%v", f.lines)
	}
	f.st.fail.Store(false)
	if _, fired := f.advance(time.Minute); !fired || f.reads.Load() != 1 {
		t.Fatalf("retry reads=%d", f.reads.Load())
	}
}

// TestGitHubFallbackMonitorCadence: an enabled monitor polls once at start
// and then at its interval, never more than once a minute; a configuration
// notice that enables the monitor arms a stopped timer.
func TestGitHubFallbackMonitorCadence(t *testing.T) {
	f := newFallbackFixture(t)
	f.monitor.Store(true)
	f.interval.Store(int64(5 * time.Minute))
	s := f.run()
	if !s.armed || !s.due.Equal(f.start.Add(5*time.Minute)) || f.polls.Load() != 1 {
		t.Fatalf("start step=%+v polls=%d", s, f.polls.Load())
	}
	if _, fired := f.advance(4 * time.Minute); fired {
		t.Fatal("polled before the interval")
	}
	if _, fired := f.advance(time.Minute); !fired || f.polls.Load() != 2 || f.reads.Load() != 0 {
		t.Fatalf("interval poll polls=%d reads=%d", f.polls.Load(), f.reads.Load())
	}
	f.interval.Store(int64(10 * time.Second))
	f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Workspace})
	if s := f.await("settings"); !s.armed || !s.due.Equal(f.start.Add(6*time.Minute)) {
		t.Fatalf("short interval step=%+v, want one minute after the last poll", s)
	}
	if _, fired := f.advance(time.Minute); !fired || f.polls.Load() != 3 {
		t.Fatalf("clamped poll polls=%d", f.polls.Load())
	}
	f.monitor.Store(false)
	f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Workspace})
	if s := f.await("settings"); s.armed {
		t.Fatalf("disabled monitor step=%+v", s)
	}
	f.monitor.Store(true)
	f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Workspace})
	if s := f.await("settings"); !s.armed {
		t.Fatalf("enabling configuration notice step=%+v", s)
	}
	if _, fired := f.advance(time.Minute); !fired || f.polls.Load() != 4 {
		t.Fatalf("re-enabled poll polls=%d", f.polls.Load())
	}
}

// TestGitHubFallbackStopsOnWebhookDelivery: a delivery accepted on a peer
// stops the timer at the next fire with no GitHub call, and a local
// delivery stops it at once.
func TestGitHubFallbackStopsOnWebhookDelivery(t *testing.T) {
	f := newFallbackFixture(t)
	f.createWaitingTask("waiting", core.TaskQueued)
	if s := f.run(); !s.armed {
		t.Fatalf("start step=%+v", s)
	}
	f.webhook.Store(true)
	if s, fired := f.advance(time.Minute); !fired || s.armed || f.reads.Load() != 0 {
		t.Fatalf("peer delivery fire=%+v reads=%d", s, f.reads.Load())
	}
	f.createWaitingTask("later", core.TaskQueued)
	if s := f.awaitTask(false); s.armed {
		t.Fatalf("notice after delivery armed: %+v", s)
	}

	g := newFallbackFixture(t)
	g.createWaitingTask("waiting", core.TaskQueued)
	if s := g.run(); !s.armed {
		t.Fatalf("start step=%+v", s)
	}
	g.webhook.Store(true)
	g.fallback.WebhookDelivered("test")
	if s := g.await("delivered"); s.armed {
		t.Fatalf("local delivery step=%+v", s)
	}
	if _, fired := g.advance(time.Minute); fired || g.reads.Load() != 0 {
		t.Fatalf("timer fired after a local delivery: reads=%d", g.reads.Load())
	}
	g.quiet()
}

// TestGitHubFallbackWorkspaceNoticesMakeNoForgeRead proves the new
// workspace notices wake the fallback's settings read only: they make no
// GitHub read and never bring the armed timer forward (DEC-140(3); task
// 261118-aeb309 item 3). It drives two real producers, a decision proposal
// and its confirmation through the store's shared workspace event writer,
// and publishes the workspace notice the httpapi merge-readiness cache
// raises directly, because dispatch cannot import httpapi. A membership
// write raises the same notice kind through the same writer; the
// WorkspaceNotices conformance suite proves that producer. The fallback
// reads only the notice kind and workspace, never its source.
func TestGitHubFallbackWorkspaceNoticesMakeNoForgeRead(t *testing.T) {
	f := newFallbackFixture(t)
	f.run()
	f.createWaitingTask("waiting", core.TaskQueued)
	armed := f.awaitTask(true)
	if !armed.armed {
		t.Fatalf("waiting task did not arm the timer: %+v", armed)
	}
	reads := f.reads.Load()
	operator := store.WithActor(f.ctx, store.Actor{ID: "user:fallback-operator", Role: core.ActorHuman})
	expectSettings := func(what string) {
		t.Helper()
		s := f.await("settings")
		if !s.armed || !s.due.Equal(armed.due) {
			t.Fatalf("%s moved the timer: %+v, want armed for %s", what, s, armed.due)
		}
		if got := f.reads.Load(); got != reads {
			t.Fatalf("%s made %d GitHub reads", what, got-reads)
		}
	}
	decision, err := f.st.ProposeDecision(operator, core.Decision{Statement: "Fallback notice decision.", Context: "Fallback fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	expectSettings("a decision proposal")
	if _, err := f.st.ConfirmDecision(operator, decision.ID); err != nil {
		t.Fatal(err)
	}
	expectSettings("a decision confirmation")
	// The notice a merge-readiness change or expiry publishes, as
	// mergeReadinessCache.announceLocked sends it: kind workspace, no task.
	f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Workspace})
	expectSettings("a merge-readiness notice")
	f.quiet()
	if _, fired := f.advance(armed.due.Sub(f.clock.Now()) - time.Second); fired {
		t.Fatal("the timer fired before its due time")
	}
	if s, fired := f.advance(time.Second); !fired || f.reads.Load() != reads+1 {
		t.Fatalf("due fire=%+v fired=%t reads=%d, want one read at the unchanged due time", s, fired, f.reads.Load()-reads)
	}
}

// fallbackApp is a connected App on the store that the fallback of f reads, so
// a replacement raises the real notice and the real status answers.
type fallbackApp struct {
	*fallbackFixture
	backend store.Backend
	// verified is the connection of the current App.
	verified time.Time
}

func newFallbackAppFixture(t *testing.T) *fallbackApp {
	t.Helper()
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	a := &fallbackApp{fallbackFixture: newFallbackFixtureOn(t, backend), backend: backend}
	if _, err := backend.BootstrapWorkspaceConfig(a.ctx, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}); err != nil {
		t.Fatal(err)
	}
	backend.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{49}, 32))
	a.fallback.Webhooks = func(ctx context.Context, workspace string) (core.GitHubWebhookStatus, error) {
		a.statusReads.Add(1)
		return backend.GitHubWebhookStatus(ctx, workspace)
	}
	a.connect()
	return a
}

func (a *fallbackApp) connect() {
	a.t.Helper()
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 7, AppSlug: "fallback", ClientID: "client"}, PrivateKey: "fallback-app-private-key", WebhookSecret: "fallback-webhook-secret-material"}
	status, err := a.backend.StoreWorkspaceGitHubApp(a.ctx, "test", app)
	if err != nil {
		a.t.Fatal(err)
	}
	a.verified = status.ConnectedAt
}

// deliver records a delivery received after the current connection and verified
// under verified, and requires whether the status then shows it.
func (a *fallbackApp) deliver(id string, verified time.Time, counts bool) {
	a.t.Helper()
	received := a.verified.Add(time.Millisecond)
	accepted, err := a.backend.RecordGitHubWebhookDelivery(a.ctx, "test", id, "push", received, verified)
	if err != nil || !accepted {
		a.t.Fatalf("delivery %s accepted=%t err=%v", id, accepted, err)
	}
	status, err := a.backend.GitHubWebhookStatus(a.ctx, "test")
	if err != nil || status.HasWebhookDelivery() != counts {
		a.t.Fatalf("delivery %s: last delivery=%v err=%v, want counted=%t", id, status.LastDeliveryAt, err, counts)
	}
}

// startReset starts a worker that believes in webhook delivery beside a
// waiting task, replaces the App, and returns the connection of the replaced
// one. The same worker then has an armed timer.
func (a *fallbackApp) startReset() (old time.Time) {
	a.t.Helper()
	old = a.verified
	a.deliver("before", old, true)
	a.createWaitingTask("waiting", core.TaskQueued)
	if s := a.run(); s.armed {
		a.t.Fatalf("start step=%+v, want no timer while webhooks arrive", s)
	}
	a.connect()
	replaced := a.clock.Now()
	if s := a.await("settings"); !s.armed || !s.due.Equal(replaced.Add(time.Minute)) {
		a.t.Fatalf("replacement step=%+v, want armed for %s", s, replaced.Add(time.Minute))
	}
	if a.reads.Load() != 0 {
		a.t.Fatalf("the replacement notice read GitHub %d times", a.reads.Load())
	}
	return old
}

// poll moves one minute on and requires a fire that reads GitHub.
func (f *fallbackFixture) poll(label string) {
	f.t.Helper()
	before := f.reads.Load()
	if s, fired := f.advance(time.Minute); !fired || !s.armed || f.reads.Load() == before {
		f.t.Fatalf("%s: fire=%+v fired=%t reads=%d, want a read and an armed timer", label, s, fired, f.reads.Load()-before)
	}
}

// requireStopped moves ten minutes on and requires that no timer fires.
func (f *fallbackFixture) requireStopped(label string) {
	f.t.Helper()
	before := f.reads.Load()
	if _, fired := f.advance(10 * time.Minute); fired || f.reads.Load() != before {
		f.t.Fatalf("%s: fired=%t reads=%d, want no timer", label, fired, f.reads.Load()-before)
	}
}

// TestGitHubFallbackAppReset: a running worker learns of a replaced App from
// the store's own notice. It polls until the new App sends a delivery.
func TestGitHubFallbackAppReset(t *testing.T) {
	a := newFallbackAppFixture(t)
	a.startReset()
	a.poll("after the replacement")
	a.poll("a minute later")
	a.deliver("fresh", a.verified, true)
	a.fallback.WebhookDelivered("test")
	if s := a.await("delivered"); s.armed {
		t.Fatalf("delivery step=%+v, want stopped", s)
	}
	a.requireStopped("after a delivery of the new App")
}

// TestGitHubFallbackLateSignal: a signal for a delivery of the replaced App
// does not stop the polling, and a delivery of the new App does.
func TestGitHubFallbackLateSignal(t *testing.T) {
	a := newFallbackAppFixture(t)
	old := a.startReset()
	a.poll("after the replacement")
	a.deliver("late", old, false)
	a.fallback.WebhookDelivered("test")
	if s := a.await("delivered"); !s.armed {
		t.Fatalf("late signal step=%+v, want still armed", s)
	}
	a.poll("after the late signal")
	a.deliver("fresh", a.verified, true)
	a.fallback.WebhookDelivered("test")
	if s := a.await("delivered"); s.armed {
		t.Fatalf("delivery step=%+v, want stopped", s)
	}
	a.requireStopped("after a delivery of the new App")
}

// TestGitHubFallbackResetStates crosses each state of a worker with each event
// that reads the webhook status. Every case counts the status reads, and no
// notice or signal reads GitHub.
func TestGitHubFallbackResetStates(t *testing.T) {
	const monitorEvery = 5 * time.Minute
	settings := func(f *fallbackFixture) fallbackStep {
		f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Workspace})
		return f.await("settings")
	}
	signal := func(f *fallbackFixture) fallbackStep {
		f.fallback.WebhookDelivered("test")
		return f.await("delivered")
	}
	empty := func(f *fallbackFixture) { f.webhook.Store(false); f.delivery.Store(nil) }
	same := func(*fallbackFixture) {}
	fresh := func(f *fallbackFixture) { f.deliveredAt(f.clock.Now()) }

	// Each state returns a running worker and the time its timer is due, zero
	// without a timer. The clock is past the start, so a due time that moved
	// shows.
	type state struct {
		name  string
		start func(*testing.T) (*fallbackFixture, time.Time)
	}
	webhook := state{"webhook", func(t *testing.T) (*fallbackFixture, time.Time) {
		f := newFallbackFixture(t)
		f.deliveredAt(f.start.Add(-time.Hour))
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		due := f.start.Add(GitHubSilenceWindow)
		if s := f.run(); !s.armed || !s.due.Equal(due) {
			t.Fatalf("start step=%+v, want armed for the silence at %s", s, due)
		}
		f.clock.Advance(2 * time.Minute)
		return f, due
	}}
	silent := state{"silent", func(t *testing.T) (*fallbackFixture, time.Time) {
		f := silentFixture(t)
		due := f.clock.Now().Add(time.Minute)
		f.clock.Advance(20 * time.Second)
		return f, due
	}}
	polling := state{"polling", func(t *testing.T) (*fallbackFixture, time.Time) {
		f := newFallbackFixture(t)
		f.createWaitingTask("waiting", core.TaskQueued)
		due := f.start.Add(time.Minute)
		if s := f.run(); !s.armed || !s.due.Equal(due) {
			t.Fatalf("start step=%+v, want armed for %s", s, due)
		}
		f.clock.Advance(20 * time.Second)
		return f, due
	}}
	paused := state{"rate paused", func(t *testing.T) (*fallbackFixture, time.Time) {
		f := silentFixture(t)
		reset := f.clock.Now().Add(11 * time.Minute)
		f.limited.Store(&reset)
		if s, fired := f.advance(time.Minute); !fired || !s.armed || !s.due.Equal(reset) {
			t.Fatalf("rate-limited fire=%+v fired=%t, want armed for the reset %s", s, fired, reset)
		}
		f.limited.Store(nil)
		f.clock.Advance(time.Minute)
		return f, reset
	}}
	monitored := state{"no waiting task", func(t *testing.T) (*fallbackFixture, time.Time) {
		f := newFallbackFixture(t)
		f.deliveredAt(f.start.Add(-time.Hour))
		f.monitor.Store(true)
		f.interval.Store(int64(monitorEvery))
		if s := f.run(); s.armed || f.polls.Load() != 1 {
			t.Fatalf("start step=%+v polls=%d, want no timer after the start-up poll", s, f.polls.Load())
		}
		f.clock.Advance(2 * time.Minute)
		return f, time.Time{}
	}}

	for _, c := range []struct {
		state  state
		event  string
		status func(*fallbackFixture)
		act    func(*fallbackFixture) fallbackStep
		// due is the expected due time from the state's own due time and the
		// time of the event. Zero is no timer.
		due func(due, now time.Time) time.Time
		// silent is whether the silence fallback runs afterwards.
		silent bool
		// monitorReads and lists are the reads of one event.
		monitorReads, lists int32
	}{
		{webhook, "empty settings", empty, settings, func(_, now time.Time) time.Time { return now.Add(time.Minute) }, false, 1, 2},
		{webhook, "unchanged settings", same, settings, func(due, _ time.Time) time.Time { return due }, false, 0, 0},
		{webhook, "late signal", same, signal, func(due, _ time.Time) time.Time { return due }, false, 0, 0},
		{webhook, "counting signal", fresh, signal, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 1},
		{webhook, "counting settings", fresh, settings, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 1},
		{silent, "empty settings", empty, settings, func(due, _ time.Time) time.Time { return due }, false, 1, 2},
		{silent, "unchanged settings", same, settings, func(due, _ time.Time) time.Time { return due }, true, 1, 0},
		{silent, "late signal", same, signal, func(due, _ time.Time) time.Time { return due }, true, 0, 0},
		{silent, "counting signal", fresh, signal, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 1},
		{polling, "empty settings", same, settings, func(due, _ time.Time) time.Time { return due }, false, 1, 0},
		{polling, "late signal", same, signal, func(due, _ time.Time) time.Time { return due }, false, 0, 0},
		{polling, "counting signal", fresh, signal, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 1},
		{polling, "counting settings", fresh, settings, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 1},
		{paused, "empty settings", empty, settings, func(due, _ time.Time) time.Time { return due }, false, 1, 2},
		{paused, "unchanged settings", same, settings, func(due, _ time.Time) time.Time { return due }, true, 1, 0},
		{paused, "late signal", same, signal, func(due, _ time.Time) time.Time { return due }, true, 0, 0},
		{paused, "counting signal", fresh, signal, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 1},
		{monitored, "empty settings", empty, settings, func(_, now time.Time) time.Time { return now.Add(3 * time.Minute) }, false, 1, 2},
		{monitored, "unchanged settings", same, settings, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 0},
		{monitored, "late signal", same, signal, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 0},
		{monitored, "counting signal", fresh, signal, func(_, _ time.Time) time.Time { return time.Time{} }, false, 0, 0},
	} {
		t.Run(c.state.name+"/"+c.event, func(t *testing.T) {
			f, due := c.state.start(t)
			c.status(f)
			now, want := f.clock.Now(), c.due(due, f.clock.Now())
			reads, polls, statusReads, monitorReads, lists := f.reads.Load(), f.polls.Load(), f.statusReads.Load(), f.monitorReads.Load(), f.st.lists.Load()
			s := c.act(f)
			if s.armed == want.IsZero() || !s.due.Equal(want) {
				t.Fatalf("step=%+v, want due %s", s, want)
			}
			if got := f.fallback.SilenceActive("test"); got != c.silent {
				t.Fatalf("silence active=%t, want %t", got, c.silent)
			}
			if f.reads.Load() != reads || f.polls.Load() != polls {
				t.Fatalf("the event made %d reads and %d polls of GitHub", f.reads.Load()-reads, f.polls.Load()-polls)
			}
			if got := f.statusReads.Load() - statusReads; got != 1 {
				t.Fatalf("status reads=%d, want 1", got)
			}
			if got := f.monitorReads.Load() - monitorReads; got != c.monitorReads {
				t.Fatalf("monitor reads=%d, want %d", got, c.monitorReads)
			}
			if got := f.st.lists.Load() - lists; got != c.lists {
				t.Fatalf("task lists=%d, want %d", got, c.lists)
			}
			if lines := f.errorLines(silenceStoppedLine); len(lines) != 0 && c.event != "counting signal" {
				t.Fatalf("stop lines=%v, want none", lines)
			}
			if want.IsZero() {
				// A second signal brings no news, so it logs nothing either.
				lines := len(f.errorLines(silenceStoppedLine))
				if s := signal(f); s.armed || len(f.errorLines(silenceStoppedLine)) != lines {
					t.Fatalf("second signal step=%+v lines=%d, want %d", s, len(f.errorLines(silenceStoppedLine)), lines)
				}
				f.requireStopped("after the event")
				return
			}
			// The due fire comes exactly then, with one more status read.
			if _, fired := f.advance(want.Sub(now) - time.Second); fired {
				t.Fatal("fired before the due time")
			}
			statusReads = f.statusReads.Load()
			if _, fired := f.advance(time.Second); !fired || f.statusReads.Load() != statusReads+1 {
				t.Fatalf("due fire=%t status reads=%d, want one", fired, f.statusReads.Load()-statusReads)
			}
			if c.state.name == monitored.name {
				if f.polls.Load() != polls+1 || f.reads.Load() != reads {
					t.Fatalf("due fire polls=%d reads=%d, want one poll and no read", f.polls.Load()-polls, f.reads.Load()-reads)
				}
			} else if f.reads.Load() == reads || f.polls.Load() != polls {
				t.Fatalf("due fire reads=%d polls=%d, want a read and no poll", f.reads.Load()-reads, f.polls.Load()-polls)
			}
		})
	}

	// A stored delivery that no signal announced is found by the fire itself,
	// before any GitHub read.
	for _, s := range []state{webhook, silent, polling, paused} {
		t.Run(s.name+"/fire", func(t *testing.T) {
			f, due := s.start(t)
			fresh(f)
			reads, statusReads := f.reads.Load(), f.statusReads.Load()
			step, fired := f.advance(due.Sub(f.clock.Now()))
			if !fired || step.armed || f.fallback.SilenceActive("test") {
				t.Fatalf("fire=%+v fired=%t silent=%t, want stopped", step, fired, f.fallback.SilenceActive("test"))
			}
			if f.reads.Load() != reads || f.statusReads.Load() != statusReads+1 {
				t.Fatalf("reads=%d status reads=%d, want none and one", f.reads.Load()-reads, f.statusReads.Load()-statusReads)
			}
			f.requireStopped("after the fire")
		})
	}

	t.Run("no work and no monitor", func(t *testing.T) {
		f := newFallbackFixture(t)
		f.deliveredAt(f.start)
		f.run()
		empty(f)
		if s := settings(f); s.armed {
			t.Fatalf("reset step=%+v, want no timer without work", s)
		}
		f.requireStopped("after the reset")
		f.createWaitingTask("waiting", core.TaskQueued)
		if s := f.awaitTask(true); !s.armed {
			t.Fatalf("task step=%+v, want the timer of a workspace without webhooks", s)
		}
		f.poll("after the task began to wait")
	})

	t.Run("the pause outlasts a delivery", func(t *testing.T) {
		f, reset := paused.start(t)
		fresh(f)
		if s := signal(f); s.armed {
			t.Fatalf("delivery step=%+v, want stopped", s)
		}
		empty(f)
		if s := settings(f); !s.armed || !s.due.Equal(reset) {
			t.Fatalf("reset step=%+v, want due when the pause ends at %s", s, reset)
		}
	})

	t.Run("later approval", func(t *testing.T) {
		f, due := webhook.start(t)
		// A peer accepted this delivery before the task was approved, so the
		// task is still waiting in silence.
		f.deliveredAt(f.start.Add(-time.Second))
		if s := settings(f); !s.armed || !s.due.Equal(due) {
			t.Fatalf("settings step=%+v, want the silence still due at %s", s, due)
		}
	})

	t.Run("failed read", func(t *testing.T) {
		const line = `level=error msg="timed GitHub check failed" workspace=test step=webhook_status`
		f, due := webhook.start(t)
		empty(f)
		f.statusFails.Store(true)
		if s := settings(f); !s.armed || !s.due.Equal(due) || len(f.errorLines(line)) != 1 {
			t.Fatalf("settings with a failed read=%+v lines=%v, want the silence still due at %s and one line", s, f.errorLines(line), due)
		}
		f.statusFails.Store(false)
		now := f.clock.Now()
		if s := settings(f); !s.armed || !s.due.Equal(now.Add(time.Minute)) {
			t.Fatalf("settings with an empty status=%+v, want armed for %s", s, now.Add(time.Minute))
		}
		f.poll("after the reset")
		fresh(f)
		f.statusFails.Store(true)
		if s := signal(f); !s.armed {
			t.Fatalf("signal with a failed read=%+v, want still armed", s)
		}
		f.poll("after the failed signal")
		f.statusFails.Store(false)
		if s := signal(f); s.armed {
			t.Fatalf("signal with a stored delivery=%+v, want stopped", s)
		}
		f.requireStopped("after the delivery")
	})

	t.Run("idle", func(t *testing.T) {
		f, _ := monitored.start(t)
		statusReads := f.statusReads.Load()
		f.createWaitingTask("waiting", core.TaskQueued)
		f.awaitTask(false)
		f.requireStopped("a webhook workspace")
		if got := f.statusReads.Load() - statusReads; got != 0 {
			t.Fatalf("a task notice and idle time read the status %d times", got)
		}
	})
}

// TestGitHubFallbackSignalKeepsSilence: a delivery signal never costs a task its
// timed check. A task that began waiting after the delivery is checked 15
// minutes after its own approval, whatever the order of the signal and the
// approval.
func TestGitHubFallbackSignalKeepsSilence(t *testing.T) {
	signal := func(f *fallbackFixture) fallbackStep {
		f.fallback.WebhookDelivered("test")
		return f.await("delivered")
	}
	// requireDue requires the step's due time, then that the timer fires exactly
	// then and that the timed checks run.
	requireDue := func(t *testing.T, f *fallbackFixture, s fallbackStep, due time.Time) {
		t.Helper()
		if !s.armed || !s.due.Equal(due) || f.fallback.SilenceActive("test") {
			t.Fatalf("step=%+v silence active=%t, want the silence due at %s", s, f.fallback.SilenceActive("test"), due)
		}
		reads := f.reads.Load()
		if _, fired := f.advance(due.Sub(f.clock.Now()) - time.Second); fired || f.reads.Load() != reads {
			t.Fatalf("fired=%t reads=%d before the deadline", fired, f.reads.Load()-reads)
		}
		if _, fired := f.advance(time.Second); !fired || f.reads.Load() == reads || !f.fallback.SilenceActive("test") {
			t.Fatalf("at the deadline fired=%t reads=%d silence active=%t, want a timed check", fired, f.reads.Load()-reads, f.fallback.SilenceActive("test"))
		}
	}
	// webhook starts a worker with an old delivery and a task approved at start.
	webhook := func(t *testing.T) *fallbackFixture {
		f := newFallbackFixture(t)
		f.deliveredAt(f.start.Add(-time.Hour))
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		if s := f.run(); !s.armed || !s.due.Equal(f.start.Add(GitHubSilenceWindow)) {
			t.Fatalf("start step=%+v, want armed for the silence", s)
		}
		f.clock.Advance(2 * time.Minute)
		return f
	}

	t.Run("approval before the signal", func(t *testing.T) {
		f := webhook(t)
		f.deliveredAt(f.start.Add(-time.Second))
		requireDue(t, f, signal(f), f.start.Add(GitHubSilenceWindow))
	})
	t.Run("signal before the approval", func(t *testing.T) {
		f := newFallbackFixture(t)
		f.deliveredAt(f.start.Add(-time.Hour))
		if s := f.run(); s.armed {
			t.Fatalf("start step=%+v, want no timer", s)
		}
		f.deliveredAt(f.start)
		if s := signal(f); s.armed {
			t.Fatalf("signal step=%+v, want no timer", s)
		}
		f.clock.Advance(time.Minute)
		approved := f.clock.Now()
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), approved)
		requireDue(t, f, f.awaitTask(true), approved.Add(GitHubSilenceWindow))
	})
	t.Run("first delivery", func(t *testing.T) {
		f := newFallbackFixture(t)
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		if s := f.run(); !s.armed || !s.due.Equal(f.start.Add(time.Minute)) {
			t.Fatalf("start step=%+v, want the timer of a workspace without webhooks", s)
		}
		f.clock.Advance(20 * time.Second)
		f.deliveredAt(f.start.Add(-time.Second))
		requireDue(t, f, signal(f), f.start.Add(GitHubSilenceWindow))
	})
	t.Run("first delivery beside an unseen approval", func(t *testing.T) {
		// The approval is written after the fire found no waiting task, so the
		// worker handles the first delivery and the approval's notice in either
		// order. Fresh fixtures run until both orders were seen.
		seen := map[string]bool{}
		for try := 0; len(seen) < 2; try++ {
			if try == 100 {
				t.Fatalf("only the order %v was seen", seen)
			}
			f := newFallbackFixture(t)
			f.createWaitingTask("first", core.TaskQueued)
			f.run()
			f.closeTask("first")
			f.awaitTask(true)
			approved := f.start.Add(time.Minute)
			hook := func() {
				f.approveTask("approved", false, f.start, approved)
				f.deliveredAt(approved.Add(-time.Second))
				f.fallback.WebhookDelivered("test")
			}
			f.onMonitor.Store(&hook)
			if s, fired := f.advance(time.Minute); !fired || s.armed {
				t.Fatalf("fire=%+v fired=%t, want no waiting task", s, fired)
			}
			first := <-f.steps
			last := <-f.steps
			if first.event == last.event {
				t.Fatalf("steps=%+v and %+v, want one signal and one notice", first, last)
			}
			seen[first.event] = true
			if !last.armed || !last.due.Equal(approved.Add(GitHubSilenceWindow)) {
				t.Fatalf("%s first: step=%+v, want the silence due at %s", first.event, last, approved.Add(GitHubSilenceWindow))
			}
			f.cancel()
		}
	})
	t.Run("running silence", func(t *testing.T) {
		f := silentFixture(t)
		approved := f.clock.Now()
		f.approveTask("later", false, f.start.Add(-2*time.Hour), approved)
		f.clock.Advance(20 * time.Second)
		f.deliveredAt(approved.Add(-time.Second))
		requireDue(t, f, signal(f), approved.Add(GitHubSilenceWindow))
	})
	// Without an earlier delivery, the first signal of the loop is the first
	// delivery of the workspace.
	nothingWaiting := func(t *testing.T, delivered bool) {
		f := newFallbackFixture(t)
		if delivered {
			f.deliveredAt(f.start.Add(-time.Hour))
		}
		if s := f.run(); s.armed {
			t.Fatalf("start step=%+v, want no timer", s)
		}
		for range 3 {
			f.clock.Advance(time.Minute)
			f.deliveredAt(f.clock.Now())
			statusReads, taskReads := f.statusReads.Load(), f.st.taskReads.Load()
			if s := signal(f); s.armed {
				t.Fatalf("signal step=%+v, want no timer", s)
			}
			if status, tasks := f.statusReads.Load()-statusReads, f.st.taskReads.Load()-taskReads; status != 1 || tasks != 0 {
				t.Fatalf("a signal with nothing waiting made %d status reads and %d task reads, want 1 and 0", status, tasks)
			}
		}
		// The counter sees the read that a waiting task causes.
		taskReads := f.st.taskReads.Load()
		f.approveTask("approved", false, f.start, f.clock.Now().Add(time.Second))
		f.awaitTask(true)
		f.clock.Advance(2 * time.Second)
		f.deliveredAt(f.clock.Now())
		if s := signal(f); s.armed || f.st.taskReads.Load() == taskReads {
			t.Fatalf("signal beside a waiting task=%+v task reads=%d, want a read and no timer", s, f.st.taskReads.Load()-taskReads)
		}
	}
	t.Run("nothing waiting", func(t *testing.T) { nothingWaiting(t, true) })
	t.Run("nothing waiting at the first delivery", func(t *testing.T) { nothingWaiting(t, false) })
	t.Run("fire spacing", func(t *testing.T) {
		f := silentFixture(t)
		fired := f.clock.Now()
		// This task's deadline has already passed when the late signal comes.
		f.approveTask("later", false, f.start.Add(-2*time.Hour), f.start.Add(5*time.Second))
		f.clock.Advance(20 * time.Second)
		f.deliveredAt(f.start.Add(time.Second))
		requireDue(t, f, signal(f), fired.Add(GitHubFallbackInterval))
	})
	t.Run("rate-limit pause", func(t *testing.T) {
		f := silentFixture(t)
		reset := f.clock.Now().Add(11 * time.Minute)
		f.limited.Store(&reset)
		if s, fired := f.advance(time.Minute); !fired || !s.due.Equal(reset) {
			t.Fatalf("rate-limited fire=%+v fired=%t, want armed for the reset %s", s, fired, reset)
		}
		f.limited.Store(nil)
		f.approveTask("later", false, f.start.Add(-2*time.Hour), f.start.Add(5*time.Minute))
		f.deliveredAt(f.start.Add(time.Minute))
		requireDue(t, f, signal(f), reset)
	})
	t.Run("failed read", func(t *testing.T) {
		f := webhook(t)
		f.deliveredAt(f.start.Add(-time.Second))
		f.st.fail.Store(true)
		s := signal(f)
		if lines := f.errorLines(`level=error msg="timed GitHub check failed" workspace=test step=watched_tasks`); len(lines) != 1 {
			t.Fatalf("lines=%v, want one failed read", f.errorLines("level=error"))
		}
		f.st.fail.Store(false)
		requireDue(t, f, s, f.start.Add(GitHubSilenceWindow))
	})
}

// TestGitHubFallbackSilenceRereads: a failed database read never costs a
// waiting task its timed check. The worker reads again at the remembered
// deadline, or after one minute, and the check still comes 15 minutes after the
// approval.
func TestGitHubFallbackSilenceRereads(t *testing.T) {
	failEvents := func(f *fallbackFixture) { f.st.failEvents.Store(new(string)) }
	failLists := func(f *fallbackFixture) { f.st.fail.Store(true) }
	recover := func(f *fallbackFixture) { f.st.failEvents.Store(nil); f.st.fail.Store(false) }
	signal := func(f *fallbackFixture) fallbackStep {
		f.fallback.WebhookDelivered("test")
		return f.await("delivered")
	}
	settings := func(f *fallbackFixture) fallbackStep {
		f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Workspace})
		return f.await("settings")
	}
	fire := func(f *fallbackFixture) fallbackStep {
		s, fired := f.advance(40 * time.Second)
		if !fired {
			f.t.Fatal("the timed checks did not fire")
		}
		return s
	}
	// approved seeds an approval at start, with an old delivery when delivered.
	approved := func(t *testing.T, delivered bool) *fallbackFixture {
		f := newFallbackFixture(t)
		if delivered {
			f.deliveredAt(f.start.Add(-time.Hour))
		}
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		return f
	}
	running := func(delivered bool) func(*testing.T) (*fallbackFixture, time.Time) {
		return func(t *testing.T) (*fallbackFixture, time.Time) {
			f := approved(t, delivered)
			if s := f.run(); !s.armed {
				t.Fatalf("start step=%+v, want armed", s)
			}
			f.clock.Advance(20 * time.Second)
			f.deliveredAt(f.start.Add(-time.Second))
			return f, f.start
		}
	}
	// checking approves a task while the timed checks run, so the worker never
	// read when it began waiting.
	checking := func(t *testing.T) (*fallbackFixture, time.Time) {
		f := silentFixture(t)
		at := f.clock.Now()
		f.approveTask("later", false, f.start.Add(-2*time.Hour), at)
		f.clock.Advance(20 * time.Second)
		f.deliveredAt(at.Add(-time.Second))
		return f, at
	}
	starting := func(t *testing.T) (*fallbackFixture, time.Time) {
		f := approved(t, true)
		return f, f.start
	}
	// joined handles the approval's own notice with a failed read, which sets the
	// second read, and then handles a notice that names no task.
	joined := func(t *testing.T) (*fallbackFixture, time.Time) {
		f := newNoticeFixture(t)
		failEvents(f)
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		if s := f.notice("approved"); !s.armed || !s.due.Equal(f.start.Add(time.Minute)) {
			t.Fatalf("step after the approval's failed read=%+v, want due one minute later", s)
		}
		return f, f.start
	}
	// The timer is already armed, so only the task list shows that the notice
	// reads every task again.
	notice := func(f *fallbackFixture) fallbackStep {
		lists := f.st.lists.Load()
		s := f.notice("")
		if got := f.st.lists.Load() - lists; got != 1 {
			f.t.Fatalf("a notice without a task read the task list %d times, want 1", got)
		}
		return s
	}
	for _, c := range []struct {
		name string
		// start returns the fixture and when its task was approved.
		start func(*testing.T) (*fallbackFixture, time.Time)
		fail  func(*fallbackFixture)
		act   func(*fallbackFixture) fallbackStep
		// remembered is whether the worker read the approval before.
		remembered bool
	}{
		{"signal", running(true), failEvents, signal, true},
		{"signal, task list", running(true), failLists, signal, true},
		{"first delivery", running(false), failEvents, signal, false},
		{"first delivery, task list", running(false), failLists, signal, false},
		{"approved during timed checks", checking, failEvents, signal, false},
		{"settings", running(true), failEvents, settings, true},
		{"timer", checking, failEvents, fire, false},
		{"timer, task list", checking, failLists, fire, false},
		{"server start", starting, failEvents, (*fallbackFixture).run, false},
		{"server start, task list", starting, failLists, (*fallbackFixture).run, false},
		{"notice without a task", joined, failEvents, notice, false},
		{"notice without a task, task list", joined, failLists, notice, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, at := c.start(t)
			deadline := at.Add(GitHubSilenceWindow)
			c.fail(f)
			reads := f.reads.Load()
			s := c.act(f)
			due := deadline
			if !c.remembered {
				due = f.clock.Now().Add(time.Minute)
			}
			if !s.armed || !s.due.Equal(due) || f.fallback.SilenceActive("test") {
				t.Fatalf("step after the failed read=%+v silence active=%t, want due %s", s, f.fallback.SilenceActive("test"), due)
			}
			if len(f.errorLines("unavailable")) == 0 {
				t.Fatal("no read failed")
			}
			recover(f)
			if !c.remembered {
				again, fired := f.advance(time.Minute)
				if !fired || !again.armed || !again.due.Equal(deadline) || f.fallback.SilenceActive("test") {
					t.Fatalf("second read=%+v fired=%t silence active=%t, want due at the deadline %s", again, fired, f.fallback.SilenceActive("test"), deadline)
				}
			}
			if _, fired := f.advance(deadline.Sub(f.clock.Now()) - time.Second); fired || f.reads.Load() != reads {
				t.Fatalf("fired=%t reads=%d before the deadline", fired, f.reads.Load()-reads)
			}
			if _, fired := f.advance(time.Second); !fired || f.reads.Load() == reads || !f.fallback.SilenceActive("test") {
				t.Fatalf("at the deadline fired=%t reads=%d silence active=%t, want a timed check", fired, f.reads.Load()-reads, f.fallback.SilenceActive("test"))
			}
		})
	}

	t.Run("past the deadline", func(t *testing.T) {
		f, at := running(true)(t)
		failEvents(f)
		signal(f)
		reads := f.reads.Load()
		s, fired := f.advance(at.Add(GitHubSilenceWindow).Sub(f.clock.Now()))
		for try := range 5 {
			due := f.clock.Now().Add(time.Minute)
			if !fired || !s.armed || !s.due.Equal(due) || f.reads.Load() != reads || f.fallback.SilenceActive("test") {
				t.Fatalf("try %d=%+v fired=%t reads=%d silence active=%t, want due %s and no GitHub read", try, s, fired, f.reads.Load()-reads, f.fallback.SilenceActive("test"), due)
			}
			if _, early := f.advance(59 * time.Second); early {
				t.Fatalf("try %d came again within a minute", try)
			}
			lists := f.st.lists.Load()
			s, fired = f.advance(time.Second)
			if got := f.st.lists.Load() - lists; got != 1 {
				t.Fatalf("try %d read the task list %d times, want 1", try, got)
			}
		}
		recover(f)
		if _, fired := f.advance(time.Minute); !fired || f.reads.Load() == reads || !f.fallback.SilenceActive("test") {
			t.Fatalf("after the recovery fired=%t reads=%d silence active=%t, want the timed checks", fired, f.reads.Load()-reads, f.fallback.SilenceActive("test"))
		}
	})
	t.Run("another task", func(t *testing.T) {
		f := approved(t, true)
		f.approveTask("unread", false, f.start.Add(-2*time.Hour), f.start.Add(-time.Minute))
		unread := "unread"
		f.st.failEvents.Store(&unread)
		if s := f.run(); !s.armed || !s.due.Equal(f.start.Add(time.Minute)) {
			t.Fatalf("start step=%+v, want the second read after one minute", s)
		}
		// The deadline of the unread task passes first and starts nothing. The
		// deadline of the task that was read starts the timed checks.
		for minute := 1; minute < 15; minute++ {
			if s, fired := f.advance(time.Minute); !fired || !s.armed || f.reads.Load() != 0 || f.fallback.SilenceActive("test") {
				t.Fatalf("minute %d=%+v fired=%t reads=%d silence active=%t, want no timed check", minute, s, fired, f.reads.Load(), f.fallback.SilenceActive("test"))
			}
		}
		if _, fired := f.advance(time.Minute); !fired || f.reads.Load() == 0 || !f.fallback.SilenceActive("test") {
			t.Fatalf("at the read deadline fired=%t reads=%d silence active=%t, want the timed checks", fired, f.reads.Load(), f.fallback.SilenceActive("test"))
		}
	})
	t.Run("nothing waits after the recovery", func(t *testing.T) {
		f, _ := starting(t)
		failLists(f)
		if s := f.run(); !s.armed {
			t.Fatalf("start step=%+v, want a second read", s)
		}
		f.closeTask("approved")
		recover(f)
		if s, fired := f.advance(time.Minute); !fired || s.armed || f.reads.Load() != 0 {
			t.Fatalf("second read=%+v fired=%t reads=%d, want no timer and no GitHub read", s, fired, f.reads.Load())
		}
		f.requireStopped("after the recovery")
	})
}

// newNoticeFixture starts the worker of a webhook workspace whose last delivery
// is an hour old and where no task waits. The worker listens on a hub of its
// own, so it handles only the notices that the test publishes.
func newNoticeFixture(t *testing.T) *fallbackFixture {
	t.Helper()
	f := newFallbackFixture(t)
	f.hub = changes.NewHub()
	f.fallback.Hub = f.hub
	f.deliveredAt(f.start.Add(-time.Hour))
	if s := f.run(); s.armed {
		t.Fatalf("start step=%+v, want no timer", s)
	}
	f.requireTimers("after the start")
	return f
}

// notice publishes one task notice and returns its step.
func (f *fallbackFixture) notice(id string) fallbackStep {
	f.t.Helper()
	f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Task, TaskID: id})
	return f.await("task")
}

// requireTimers requires live timers for exactly the wanted times.
func (f *fallbackFixture) requireTimers(label string, want ...time.Time) {
	f.t.Helper()
	f.clock.mu.Lock()
	defer f.clock.mu.Unlock()
	var live []time.Time
	for _, timer := range f.clock.timers {
		if !timer.stopped && !timer.fired {
			live = append(live, timer.at)
		}
	}
	if !slices.EqualFunc(live, want, time.Time.Equal) {
		f.t.Fatalf("%s: live timers=%v, want %v", label, live, want)
	}
}

// requireNoCheck requires that GitHub was not read and that no timed checks run.
func (f *fallbackFixture) requireNoCheck(label string) {
	f.t.Helper()
	if reads := f.reads.Load(); reads != 0 || f.fallback.SilenceActive("test") {
		f.t.Fatalf("%s: GitHub reads=%d silence active=%t, want none", label, reads, f.fallback.SilenceActive("test"))
	}
}

// requireCheckAt moves to deadline. It requires no GitHub read one second before
// it, and at it one fire that starts the timed checks and reads the branch of id.
// It proves that the counters of requireNoCheck see a read.
func (f *fallbackFixture) requireCheckAt(deadline time.Time, id string) fallbackStep {
	f.t.Helper()
	f.requireTimers("before the deadline", deadline)
	if s, fired := f.advance(deadline.Sub(f.clock.Now()) - time.Second); fired {
		f.t.Fatalf("fire=%+v one second before the deadline", s)
	}
	f.requireNoCheck("one second before the deadline")
	s, fired := f.advance(time.Second)
	f.readMu.Lock()
	defer f.readMu.Unlock()
	if !fired || !f.fallback.SilenceActive("test") || !slices.Contains(f.readBranches, "conveyor/"+id) {
		f.t.Fatalf("at the deadline fire=%+v fired=%t silence active=%t branches=%v, want a read of %s", s, fired, f.fallback.SilenceActive("test"), f.readBranches, id)
	}
	return s
}

// requireNextCheck approves one more task and requires its timed check.
func (f *fallbackFixture) requireNextCheck(id string) {
	f.t.Helper()
	f.requireTimers("before the next approval")
	f.clock.Advance(time.Second)
	at := f.clock.Now()
	f.approveTask(id, false, f.start.Add(-2*time.Hour), at)
	if s := f.notice(id); !s.armed || !s.due.Equal(at.Add(GitHubSilenceWindow)) {
		f.t.Fatalf("next approval step=%+v, want due %s", s, at.Add(GitHubSilenceWindow))
	}
	f.requireCheckAt(at.Add(GitHubSilenceWindow), id)
}

// TestGitHubFallbackSilenceNoticeRetry: a failed read of a noticed task is tried
// again after one minute without another notice. The retry reads only the
// database, and GitHub is read when the task's own 15 minutes end.
func TestGitHubFallbackSilenceNoticeRetry(t *testing.T) {
	// noticeRead is one of the three reads that a task notice makes.
	type noticeRead struct {
		name   string
		failed func(*failingTasksStore) (*atomic.Pointer[string], *atomic.Int32)
		line   string
	}
	const failedLine = `level=error msg="timed GitHub check failed" workspace=test step=`
	reads := []noticeRead{
		{"Task", func(s *failingTasksStore) (*atomic.Pointer[string], *atomic.Int32) {
			return &s.failTask, &s.failedTasks
		}, failedLine + "watched_tasks err=task unavailable"},
		{"Holds", func(s *failingTasksStore) (*atomic.Pointer[string], *atomic.Int32) {
			return &s.failHolds, &s.failedHolds
		}, failedLine + "watched_tasks err=check status unavailable"},
		{"Events", func(s *failingTasksStore) (*atomic.Pointer[string], *atomic.Int32) {
			return &s.failEvents, &s.failedEvents
		}, failedLine + "waiting_since task="},
	}
	taskRead := reads[0]
	// failNotice publishes a notice of id whose read r fails once, and returns its
	// step. The read works again afterwards.
	failNotice := func(f *fallbackFixture, r noticeRead, id string) fallbackStep {
		f.t.Helper()
		failed, count := r.failed(f.st)
		counted, lines := count.Load(), len(f.errorLines(r.line))
		failed.Store(&id)
		s := f.notice(id)
		failed.Store(nil)
		if got, logged := count.Load()-counted, len(f.errorLines(r.line))-lines; got != 1 || logged != 1 {
			f.t.Fatalf("%s: failed reads=%d error lines=%d, want 1 and 1", r.name, got, logged)
		}
		return s
	}
	requireDue := func(f *fallbackFixture, label string, s fallbackStep, due time.Time) {
		f.t.Helper()
		if !s.armed || !s.due.Equal(due) {
			f.t.Fatalf("%s: step=%+v, want due %s", label, s, due)
		}
		f.requireTimers(label, due)
	}
	// pending approves a task at the start and loses its notice, 20 seconds
	// later, to a failed read. The retry is due one minute after the notice.
	pending := func(t *testing.T, r noticeRead) (f *fallbackFixture, approved, retry time.Time) {
		t.Helper()
		f = newNoticeFixture(t)
		approved = f.start
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), approved)
		f.clock.Advance(20 * time.Second)
		retry = f.clock.Now().Add(time.Minute)
		requireDue(f, "after the failed read", failNotice(f, r, "approved"), retry)
		f.requireNoCheck("after the failed read")
		return f, approved, retry
	}
	// runRetry moves to the retry and requires one evaluation there and none
	// before it.
	runRetry := func(f *fallbackFixture, retry time.Time) fallbackStep {
		f.t.Helper()
		lists := f.st.lists.Load()
		if s, fired := f.advance(retry.Sub(f.clock.Now()) - time.Second); fired || f.st.lists.Load() != lists {
			f.t.Fatalf("fire=%+v fired=%t task lists=%d before the retry", s, fired, f.st.lists.Load()-lists)
		}
		s, fired := f.advance(time.Second)
		f.requireNoCheck("at the retry")
		if got := f.st.lists.Load() - lists; !fired || got != 1 {
			f.t.Fatalf("at the retry fire=%+v fired=%t task lists=%d, want one evaluation", s, fired, got)
		}
		return s
	}

	for _, r := range reads {
		t.Run(r.name, func(t *testing.T) {
			f, approved, retry := pending(t, r)
			deadline := approved.Add(GitHubSilenceWindow)
			requireDue(f, "after the retry", runRetry(f, retry), deadline)
			f.requireCheckAt(deadline, "approved")
		})
		t.Run(r.name+"/one GitHub call", func(t *testing.T) {
			f, approved, retry := pending(t, r)
			deadline := approved.Add(GitHubSilenceWindow)
			reset := deadline.Add(11 * time.Minute)
			f.limited.Store(&reset)
			requireDue(f, "after the retry", runRetry(f, retry), deadline)
			s := f.requireCheckAt(deadline, "approved")
			if got := f.reads.Load(); got != 1 {
				t.Fatalf("GitHub reads at the deadline=%d, want 1", got)
			}
			requireDue(f, "after the rate-limited read", s, reset)
		})
		// Every task of a workspace shares one timer, so a failed read of one
		// task must keep the due time of another.
		t.Run("Earlier/"+r.name, func(t *testing.T) {
			f := newNoticeFixture(t)
			deadline := f.start.Add(GitHubSilenceWindow)
			f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
			requireDue(f, "the other task", f.notice("approved"), deadline)
			f.clock.Advance(GitHubSilenceWindow - 30*time.Second)
			f.approveTask("later", false, f.start.Add(-2*time.Hour), f.clock.Now())
			requireDue(f, "after the failed read", failNotice(f, r, "later"), deadline)
			f.requireCheckAt(deadline, "approved")
		})
		t.Run("Later/"+r.name, func(t *testing.T) {
			f := newNoticeFixture(t)
			deadline := f.start.Add(GitHubSilenceWindow)
			f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
			requireDue(f, "the other task", f.notice("approved"), deadline)
			f.clock.Advance(20 * time.Second)
			f.approveTask("later", false, f.start.Add(-2*time.Hour), f.clock.Now())
			retry := f.clock.Now().Add(time.Minute)
			requireDue(f, "after the failed read", failNotice(f, r, "later"), retry)
			requireDue(f, "after the retry", runRetry(f, retry), deadline)
			f.requireCheckAt(deadline, "approved")
		})
	}

	// direct is a worker state without a goroutine, so a test can compare all of
	// it. The state has read the approval of one task.
	direct := func(t *testing.T) (*fallbackFixture, *fallbackState) {
		t.Helper()
		f := newFallbackFixture(t)
		f.deliveredAt(f.start.Add(-time.Hour))
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		st := &fallbackState{webhook: true, lastDelivery: f.start.Add(-time.Hour), lastFire: f.start, since: map[string]waitingSince{}}
		t.Cleanup(st.disarm)
		f.fallback.onSilenceTask(f.ctx, "test", st, changes.Notice{Workspace: "test", Kind: changes.Task, TaskID: "approved"})
		if memo := st.since["approved"]; !memo.at.Equal(f.start) || memo.lastEventID == 0 || !st.due.Equal(f.start.Add(GitHubSilenceWindow)) {
			t.Fatalf("memo=%+v due=%s, want the approval, its event, and its deadline", memo, st.due)
		}
		return f, st
	}
	// snapshot copies the state without its stop function, which has no equality.
	snapshot := func(st *fallbackState) fallbackState {
		c := *st
		c.stop, c.since = nil, maps.Clone(st.since)
		return c
	}
	failDirect := func(f *fallbackFixture, st *fallbackState, r noticeRead, id string) {
		f.t.Helper()
		failed, count := r.failed(f.st)
		counted := count.Load()
		failed.Store(&id)
		f.fallback.onSilenceTask(f.ctx, "test", st, changes.Notice{Workspace: "test", Kind: changes.Task, TaskID: id})
		failed.Store(nil)
		if got := count.Load() - counted; got != 1 {
			f.t.Fatalf("%s: failed reads=%d, want 1", r.name, got)
		}
	}
	// checkDirect moves to the approved task's deadline and requires the read.
	checkDirect := func(f *fallbackFixture, st *fallbackState) {
		f.t.Helper()
		deadline := f.start.Add(GitHubSilenceWindow)
		f.requireTimers("before the deadline", deadline)
		if f.reads.Load() != 0 {
			f.t.Fatalf("GitHub reads=%d before the deadline", f.reads.Load())
		}
		if got := f.clock.Advance(deadline.Sub(f.clock.Now())); got != 1 {
			f.t.Fatalf("%d timers fired at the deadline, want 1", got)
		}
		f.fallback.fire(f.ctx, "test", st)
		if !st.silent || f.reads.Load() == 0 {
			f.t.Fatalf("at the deadline silent=%t GitHub reads=%d, want a read", st.silent, f.reads.Load())
		}
	}
	t.Run("Memo", func(t *testing.T) {
		for _, r := range reads {
			f, st := direct(t)
			st.endSilence()
			st.disarm()
			f.requireTimers(r.name + ": before the failed read")
			f.clock.Advance(20 * time.Second)
			before := maps.Clone(st.since)
			failDirect(f, st, r, "approved")
			if deadline := f.start.Add(GitHubSilenceWindow); !st.armed || !st.due.Equal(deadline) || !st.silenceDue.Equal(deadline) {
				t.Fatalf("%s: due=%s silence due=%s, want the remembered deadline %s", r.name, st.due, st.silenceDue, deadline)
			}
			if !reflect.DeepEqual(st.since, before) {
				t.Fatalf("%s: memos=%+v, want %+v", r.name, st.since, before)
			}
			// The remembered time gives only the time of the retry. While the
			// approval cannot be read, that retry reads no GitHub.
			f.st.failEvents.Store(new(string))
			deadline, failed := f.start.Add(GitHubSilenceWindow), f.st.failedEvents.Load()
			if got := f.clock.Advance(deadline.Sub(f.clock.Now())); got != 1 {
				t.Fatalf("%s: %d timers fired at the remembered deadline, want 1", r.name, got)
			}
			f.fallback.fire(f.ctx, "test", st)
			if got := f.st.failedEvents.Load() - failed; got != 1 || st.silent || f.reads.Load() != 0 {
				t.Fatalf("%s: unreadable approval at the remembered deadline: failed reads=%d silent=%t GitHub reads=%d, want 1, false, and 0", r.name, got, st.silent, f.reads.Load())
			}
			f.requireTimers(r.name+": after the unreadable approval", deadline.Add(time.Minute))
			f.st.failEvents.Store(nil)
			f.clock.Advance(time.Minute)
			f.fallback.fire(f.ctx, "test", st)
			if !st.silent || f.reads.Load() == 0 {
				t.Fatalf("%s: after the recovery silent=%t GitHub reads=%d, want a read", r.name, st.silent, f.reads.Load())
			}
		}
	})

	// Two fires stay one minute apart, also when the retry finds a deadline that
	// is only 30 seconds away.
	t.Run("Floor", func(t *testing.T) {
		f := newNoticeFixture(t)
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		f.clock.Advance(GitHubSilenceWindow - 90*time.Second)
		retry := f.clock.Now().Add(time.Minute)
		requireDue(f, "after the failed read", failNotice(f, taskRead, "approved"), retry)
		requireDue(f, "30 seconds before the deadline", runRetry(f, retry), retry.Add(time.Minute))
		f.requireCheckAt(retry.Add(time.Minute), "approved")
	})

	t.Run("Tie", func(t *testing.T) {
		f := newNoticeFixture(t)
		deadline := f.start.Add(GitHubSilenceWindow)
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		requireDue(f, "the older task", f.notice("approved"), deadline)
		f.clock.Advance(GitHubSilenceWindow - time.Minute)
		requireDue(f, "after the failed read of an unknown task", failNotice(f, taskRead, "unknown"), deadline)
		reset := deadline.Add(11 * time.Minute)
		f.limited.Store(&reset)
		f.requireCheckAt(deadline, "approved")
		if got := f.reads.Load(); got != 1 {
			t.Fatalf("GitHub reads at the shared time=%d, want 1", got)
		}
	})

	t.Run("Repeat", func(t *testing.T) {
		f := newNoticeFixture(t)
		idle := func(label string) {
			t.Helper()
			f.requireTimers(label)
			lists := f.st.lists.Load()
			if s, fired := f.advance(10 * time.Minute); fired || f.st.lists.Load() != lists {
				t.Fatalf("%s: fire=%+v fired=%t task lists=%d, want an idle worker", label, s, fired, f.st.lists.Load()-lists)
			}
		}
		idle("before the notice")
		retry := f.clock.Now().Add(time.Minute)
		requireDue(f, "after the failed read of an unknown task", failNotice(f, taskRead, "unknown"), retry)
		f.st.fail.Store(true)
		for try := range 5 {
			next := retry.Add(time.Minute)
			requireDue(f, fmt.Sprintf("failed retry %d", try), runRetry(f, retry), next)
			retry = next
		}
		f.st.fail.Store(false)
		if s := runRetry(f, retry); s.armed {
			t.Fatalf("step after the recovery=%+v, want no timer when no task waits", s)
		}
		idle("after the recovery")
		f.requireNoCheck("after the recovery")
		f.requireNextCheck("approved")

		g, st := direct(t)
		st.endSilence()
		st.disarm()
		clear(st.since)
		for i := range 20 {
			failDirect(g, st, taskRead, fmt.Sprintf("unknown-%d", i))
		}
		if len(st.since) != 0 {
			t.Fatalf("memos after 20 unknown tasks=%+v, want none", st.since)
		}
		g.requireTimers("after 20 unknown tasks", g.start.Add(time.Minute))
	})

	t.Run("Missing", func(t *testing.T) {
		notFound := fmt.Errorf("read the task: %w", store.ErrNotFound)
		f, st := direct(t)
		f.clock.Advance(20 * time.Second)
		st.since["gone"] = waitingSince{at: f.start, lastEventID: 7}
		before := snapshot(st)
		delete(before.since, "gone")
		f.st.failWith.Store(&notFound)
		failDirect(f, st, taskRead, "gone")
		if after := snapshot(st); !reflect.DeepEqual(after, before) {
			t.Fatalf("state after a missing task=%+v, want %+v", after, before)
		}
		checkDirect(f, st)

		for _, r := range reads[1:] {
			f, st := direct(t)
			st.endSilence()
			st.disarm()
			f.clock.Advance(20 * time.Second)
			before := snapshot(st)
			f.st.failWith.Store(&notFound)
			failDirect(f, st, r, "approved")
			if after := snapshot(st); !reflect.DeepEqual(after, before) {
				t.Fatalf("%s: state after a missing nested read=%+v, want %+v", r.name, after, before)
			}
			f.requireTimers(r.name + ": after a missing nested read")
			if len(f.errorLines("err=read the task: "+store.ErrNotFound.Error())) != 1 {
				t.Fatalf("%s: lines=%v, want one error line", r.name, f.errorLines("level=error"))
			}
			// The same read with another error arms the timer.
			f.st.failWith.Store(nil)
			failDirect(f, st, r, "approved")
			checkDirect(f, st)
		}
	})

	t.Run("Delivery", func(t *testing.T) {
		signal := func(f *fallbackFixture, at time.Time) fallbackStep {
			t.Helper()
			f.clock.Advance(10 * time.Second)
			f.deliveredAt(at)
			statusReads := f.statusReads.Load()
			f.fallback.WebhookDelivered("test")
			s := f.await("delivered")
			if got := f.statusReads.Load() - statusReads; got != 1 {
				t.Fatalf("the signal read the delivery status %d times, want 1", got)
			}
			return s
		}
		f, approved, _ := pending(t, taskRead)
		if s := signal(f, approved.Add(30*time.Second)); s.armed {
			t.Fatalf("step after a delivery that follows the approval=%+v, want no timer", s)
		}
		f.requireTimers("after the delivery")
		// Neither the retry nor the old deadline does anything any more.
		f.requireStopped("after the delivery")
		f.requireStopped("after the old deadline")
		f.requireNoCheck("after the delivery")
		f.requireNextCheck("next")

		f, approved, _ = pending(t, taskRead)
		deadline := approved.Add(GitHubSilenceWindow)
		requireDue(f, "after a delivery that came before the approval", signal(f, approved.Add(-time.Second)), deadline)
		f.requireCheckAt(deadline, "approved")
	})

	t.Run("Peer", func(t *testing.T) {
		f, approved, retry := pending(t, taskRead)
		// Another server accepted the delivery, so this one gets no signal.
		f.deliveredAt(approved.Add(30 * time.Second))
		statusReads := f.statusReads.Load()
		if s := runRetry(f, retry); s.armed {
			t.Fatalf("retry after a peer's delivery=%+v, want no timer", s)
		}
		if got := f.statusReads.Load() - statusReads; got != 1 {
			t.Fatalf("the retry read the delivery status %d times, want 1", got)
		}
		f.requireTimers("after the retry")
		f.requireStopped("after the retry")
		f.requireStopped("after the old deadline")
		f.requireNextCheck("next")
	})

	// drop ends the worker and returns after its goroutine has ended.
	drop := func(f *fallbackFixture) {
		f.t.Helper()
		arrives(f.t, "the end of the worker", f.fallback.Drop("test"))
	}
	// restored adds the worker again and requires the timed check of the task.
	restored := func(f *fallbackFixture, approved time.Time) {
		f.t.Helper()
		deadline := approved.Add(GitHubSilenceWindow)
		f.fallback.Add("test")
		requireDue(f, "after the restore", f.await("start"), deadline)
		f.requireCheckAt(deadline, "approved")
	}
	t.Run("Drop", func(t *testing.T) {
		f := newNoticeFixture(t)
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		blocked := make(chan struct{}, 1)
		f.st.blockTask.Store(&blocked)
		f.hub.Publish(changes.Notice{Workspace: "test", Kind: changes.Task, TaskID: "approved"})
		arrives(t, "the task read", blocked)
		drop(f)
		f.st.blockTask.Store(nil)
		if s := f.await("task"); s.armed {
			t.Fatalf("step of a read that the end of the worker cancelled=%+v, want no timer", s)
		}
		if lines := f.errorLines("err=" + context.Canceled.Error()); len(lines) != 1 {
			t.Fatalf("lines=%v, want one cancelled read", f.errorLines("level=error"))
		}
		f.requireTimers("after the cancelled read")
		restored(f, f.start)

		f, approved, _ := pending(t, taskRead)
		drop(f)
		f.requireTimers("after the worker with a pending retry ended")
		if fired := f.clock.Advance(2 * time.Minute); fired != 0 {
			t.Fatalf("%d timers fired after the worker ended", fired)
		}
		restored(f, approved)
	})

	t.Run("Archive", func(t *testing.T) {
		f := newFallbackFixture(t)
		f.hub = changes.NewHub()
		f.fallback.Hub = f.hub
		states := newArchiveStates()
		f.fallback.Accept = states.accept
		f.deliveredAt(f.start.Add(-time.Hour))
		f.run()
		f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
		retry := f.clock.Now().Add(time.Minute)
		requireDue(f, "after the failed read", failNotice(f, taskRead, "approved"), retry)
		states.set("test", true, nil)
		asked, lists := len(states.asked), f.st.lists.Load()
		s, fired := f.advance(time.Minute)
		if got := len(states.asked) - asked; !fired || got != 1 {
			t.Fatalf("fire=%+v fired=%t archive state reads=%d, want one at the retry", s, fired, got)
		}
		if got := f.st.lists.Load() - lists; s.armed || got != 0 {
			t.Fatalf("retry in an archived workspace=%+v task lists=%d, want no timer and no read", s, got)
		}
		f.requireTimers("after the retry in an archived workspace")
		f.requireStopped("in the archived workspace")
		f.requireNoCheck("in the archived workspace")
		drop(f)
		states.set("test", false, nil)
		restored(f, f.start)
	})
}
