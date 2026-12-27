package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/docsconfig"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// driftStore wraps the volatile backend. Each store pass reports one repair
// for its task on its first successful call and nothing afterwards; failures
// makes a pass fail that many times first. appendErr fails drift.repaired
// appends.
type driftStore struct {
	store.Backend
	mu        sync.Mutex
	calls     map[string]int
	failures  map[string]int
	tasks     map[string]string
	appendErr error
	// deliveries, when set, is the verification delivery pass.
	deliveries func(context.Context) error
}

func (s *driftStore) pass(ctx context.Context, name string) (int, error) {
	s.mu.Lock()
	s.calls[name]++
	if s.failures[name] > 0 {
		s.failures[name]--
		s.mu.Unlock()
		return 0, fmt.Errorf("%s: database unavailable", name)
	}
	repaired := 0
	taskID, drifted := s.tasks[name]
	if drifted {
		delete(s.tasks, name)
		repaired = 1
	}
	s.mu.Unlock()
	if drifted {
		store.ReportDriftRepair(ctx, store.DriftRepair{TaskID: taskID, Pass: name, Mismatch: name + " mismatch", Repair: name + " repair"})
	}
	return repaired, nil
}

func (s *driftStore) ReconcileGitHubLifecycles(ctx context.Context) (int, error) {
	return s.pass(ctx, store.DriftPassGitHubIssuePublications)
}
func (s *driftStore) ReconcileQueuedTasks(ctx context.Context) (int, error) {
	return s.pass(ctx, store.DriftPassQueuedTasks)
}
func (s *driftStore) ReconcileBlueprintClosures(ctx context.Context) (int, error) {
	return s.pass(ctx, store.DriftPassBlueprintClosures)
}
func (s *driftStore) ReconcileReviewPublications(ctx context.Context) (int, error) {
	return s.pass(ctx, store.DriftPassReviewPublications)
}
func (s *driftStore) ReconcileVerificationDeliveries(ctx context.Context) error {
	if store.ActorFromContext(ctx).ID != "verification-publication" {
		return errors.New("verification deliveries reconciled without the verification-publication actor")
	}
	if s.deliveries != nil {
		return s.deliveries(ctx)
	}
	_, err := s.pass(ctx, store.DriftPassVerificationDeliveries)
	return err
}
func (s *driftStore) AppendEvent(ctx context.Context, event core.Event) error {
	if event.Kind == store.DriftRepairedEvent && s.appendErr != nil {
		return s.appendErr
	}
	return s.Backend.AppendEvent(ctx, event)
}

type lines struct {
	mu    sync.Mutex
	items []string
}

func (l *lines) logf(format string, args ...any) {
	l.mu.Lock()
	l.items = append(l.items, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *lines) matching(substrings ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.items {
		ok := true
		for _, s := range substrings {
			ok = ok && strings.Contains(line, s)
		}
		if ok {
			out = append(out, line)
		}
	}
	return out
}

func newDriftFixture(t *testing.T, drifted ...string) (context.Context, *driftStore, *StartupChecks, *lines) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := &driftStore{Backend: store.NewVolatileBackend(), calls: map[string]int{}, failures: map[string]int{}, tasks: map[string]string{}}
	for _, pass := range drifted {
		taskID := "task-" + strings.ReplaceAll(pass, "_", "-")
		if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		st.tasks[pass] = taskID
	}
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	log := &lines{}
	checks := &StartupChecks{Dispatcher: d, Store: st, Logf: log.logf, Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	return ctx, st, checks, log
}

func driftEvents(t *testing.T, st store.Store, ctx context.Context, taskID string) []core.Event {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var out []core.Event
	for _, event := range events {
		if event.Kind == store.DriftRepairedEvent {
			out = append(out, event)
		}
	}
	return out
}

var storeDriftPasses = []string{
	store.DriftPassGitHubIssuePublications, store.DriftPassQueuedTasks, store.DriftPassBlueprintClosures,
	store.DriftPassReviewPublications, store.DriftPassVerificationDeliveries,
}

// TestStartupChecksRecordEachRepairOnce: every drift pass's repair appends
// one system drift.repaired event naming the pass, mismatch, and repair, and
// writes one error-level line naming the workspace, task, and pass; a second
// start repairs, appends, and writes nothing (req-quiet-idle-runtime AC-4.1
// to AC-4.3; component-runtime, Start-up checks and background loops).
func TestStartupChecksRecordEachRepairOnce(t *testing.T) {
	ctx, st, checks, log := newDriftFixture(t, storeDriftPasses...)
	checks.RunDrift(ctx, []string{"test"})
	checks.Wait()
	for _, pass := range storeDriftPasses {
		taskID := "task-" + strings.ReplaceAll(pass, "_", "-")
		events := driftEvents(t, st, ctx, taskID)
		if len(events) != 1 || events[0].ActorRole != core.ActorSystem || !strings.Contains(string(events[0].Payload), `"pass":"`+pass+`"`) ||
			!strings.Contains(string(events[0].Payload), pass+" mismatch") || !strings.Contains(string(events[0].Payload), pass+" repair") {
			t.Fatalf("pass %s events=%+v", pass, events)
		}
		if got := log.matching("level=error", "start-up check repaired drift", "workspace=test", "task="+taskID, "pass="+pass); len(got) != 1 {
			t.Fatalf("pass %s error lines=%v", pass, got)
		}
	}
	if acts, err := st.ListFactoryActs(ctx, time.Now().Add(-time.Hour), 100); err != nil || len(acts) != len(storeDriftPasses) {
		t.Fatalf("factory acts=%+v err=%v, want one per repair", acts, err)
	}
	before := len(log.matching(""))
	checks.RunDrift(ctx, []string{"test"})
	checks.Wait()
	if after := len(log.matching("")); after != before {
		t.Fatalf("second start wrote %v", log.matching("")[before:])
	}
	for _, pass := range storeDriftPasses {
		if events := driftEvents(t, st, ctx, "task-"+strings.ReplaceAll(pass, "_", "-")); len(events) != 1 {
			t.Fatalf("second start appended for %s: %+v", pass, events)
		}
	}
}

// TestStartupChecksNoDriftWritesNothing: a start with no drift appends no
// event and writes no line.
func TestStartupChecksNoDriftWritesNothing(t *testing.T) {
	ctx, st, checks, log := newDriftFixture(t)
	if err := st.CreateTask(ctx, core.Task{ID: "quiet", Workspace: "test", Repo: "app", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	checks.RunDrift(ctx, []string{"test"})
	checks.RunGitHub(ctx, []string{"test"})
	checks.Wait()
	if got := log.matching(""); len(got) != 0 {
		t.Fatalf("lines=%v", got)
	}
	if events := driftEvents(t, st, ctx, "quiet"); len(events) != 0 {
		t.Fatalf("events=%+v", events)
	}
	for _, pass := range storeDriftPasses {
		if st.calls[pass] != 1 {
			t.Fatalf("pass %s ran %d times", pass, st.calls[pass])
		}
	}
}

// TestStartupChecksRetryFailedPass: a failed pass writes an error line, never
// skips the later passes, and is retried after the doubling delay until it
// repairs and reports; no retry runs once it completes.
func TestStartupChecksRetryFailedPass(t *testing.T) {
	ctx, st, checks, log := newDriftFixture(t, store.DriftPassQueuedTasks, store.DriftPassReviewPublications)
	st.failures[store.DriftPassQueuedTasks] = 2
	var delays []time.Duration
	var mu sync.Mutex
	checks.Sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		delays = append(delays, d)
		mu.Unlock()
		return ctx.Err()
	}
	checks.RunDrift(ctx, []string{"test"})
	checks.Wait()
	if got := log.matching("level=error", "start-up check failed", "workspace=test", "pass=queued_tasks", "database unavailable"); len(got) != 2 ||
		!strings.Contains(got[0], "attempt=1 retry_in=5s") || !strings.Contains(got[1], "attempt=2 retry_in=10s") {
		t.Fatalf("failure lines=%v", got)
	}
	if len(delays) != 2 || delays[0] != 5*time.Second || delays[1] != 10*time.Second {
		t.Fatalf("retry delays=%v", delays)
	}
	if st.calls[store.DriftPassQueuedTasks] != 3 || st.calls[store.DriftPassReviewPublications] != 1 || st.calls[store.DriftPassVerificationDeliveries] != 1 {
		t.Fatalf("calls=%v", st.calls)
	}
	for _, taskID := range []string{"task-queued-tasks", "task-review-publications"} {
		if events := driftEvents(t, st, ctx, taskID); len(events) != 1 {
			t.Fatalf("task %s events=%+v", taskID, events)
		}
		if got := log.matching("start-up check repaired drift", "task="+taskID); len(got) != 1 {
			t.Fatalf("task %s repair lines=%v", taskID, got)
		}
	}
}

// TestStartupChecksRetryStopsWithService: a pass that keeps failing stops
// retrying when the service context ends.
func TestStartupChecksRetryStopsWithService(t *testing.T) {
	ctx, st, checks, _ := newDriftFixture(t)
	st.failures[store.DriftPassBlueprintClosures] = 1 << 20
	service, cancel := context.WithCancel(ctx)
	sleeps := 0
	checks.Sleep = func(ctx context.Context, _ time.Duration) error {
		sleeps++
		if sleeps == 3 {
			cancel()
		}
		return ctx.Err()
	}
	checks.RunDrift(service, []string{"test"})
	checks.Wait()
	if st.calls[store.DriftPassBlueprintClosures] != 3 {
		t.Fatalf("blueprint pass ran %d times, want three attempts before the service stopped", st.calls[store.DriftPassBlueprintClosures])
	}
}

// TestStartupChecksReportFailedAppend: a repair whose drift.repaired append
// fails writes the repair line and a second error line naming the task.
func TestStartupChecksReportFailedAppend(t *testing.T) {
	ctx, st, checks, log := newDriftFixture(t, store.DriftPassBlueprintClosures)
	st.appendErr = errors.New("events table unavailable")
	checks.RunDrift(ctx, []string{"test"})
	checks.Wait()
	if got := log.matching("level=error", "could not record drift.repaired", "task=task-blueprint-closures", "pass=blueprint_closures", "events table unavailable"); len(got) != 1 {
		t.Fatalf("lines=%v", log.matching(""))
	}
	if got := log.matching("start-up check repaired drift", "task=task-blueprint-closures"); len(got) != 1 {
		t.Fatalf("repair lines=%v", got)
	}
}

// TestStartupGitHubReadAppliesMergedPullRequest: the start-up GitHub read
// reads a task waiting on GitHub against a fake forge that reports its
// pull request merged, and the task ends merged with no drift.repaired event
// (req-quiet-idle-runtime AC-3.4).
func TestStartupGitHubReadAppliesMergedPullRequest(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, task.ID, 41, "approved-head")
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{Number: 41, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "approved-head", HeadRef: task.Branch, MergeCommitSHA: "landed", MergedBy: "github-operator"}, nil
	}
	forbidMergeCalls(t, d)
	log := &lines{}
	checks := &StartupChecks{Dispatcher: d, Logf: log.logf}
	checks.RunGitHub(ctx, []string{"test"})
	checks.Wait()
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || views != 1 {
		t.Fatalf("task=%+v views=%d err=%v", current, views, err)
	}
	if events := driftEvents(t, st, ctx, task.ID); len(events) != 0 {
		t.Fatalf("drift events=%+v", events)
	}
	if got := log.matching(""); len(got) != 0 {
		t.Fatalf("lines=%v", got)
	}
}

// TestStartupPullRequestReadCoversWaitingTasks: the start-up pull_requests
// pass reads, against a fake forge, the pull request of a parked task with
// an open recorded pull request that GitHub reports merged, of a running
// task with a recorded pull request and no approved review, and of a queued
// task bounced back after it opened a pull request. Each observation goes
// through ReconcileObservedPullRequest, so no task changes state and no
// merge is requested. A closed task, and a parked, running, or queued task
// without a recorded pull request, are not read: none of them waits on
// GitHub (waitsOnGitHub). A branch without a pull request writes nothing; a
// failed read writes one error line and is not retried
// (req-quiet-idle-runtime AC-3.4; component-runtime, Start-up checks and
// background loops).
func TestStartupPullRequestReadCoversWaitingTasks(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	create := func(id string, state core.TaskState) core.Task {
		t.Helper()
		task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	parked := create("parked-open-pr", core.TaskParked)
	openPullRequest(t, st, ctx, parked.ID, 51, "parked-head")
	running := create("running-unreviewed", core.TaskRunning)
	openPullRequest(t, st, ctx, running.ID, 53, "running-head")
	queued := create("queued-bounced", core.TaskQueued)
	openPullRequest(t, st, ctx, queued.ID, 54, "queued-head")
	failing := create("running-forge-error", core.TaskRunning)
	openPullRequest(t, st, ctx, failing.ID, 55, "failing-head")
	closed := create("closed-with-pr", core.TaskClosed)
	openPullRequest(t, st, ctx, closed.ID, 52, "closed-head")
	create("parked-no-pr", core.TaskParked)
	create("running-no-pr", core.TaskRunning)
	create("queued-no-pr", core.TaskQueued)
	for _, task := range []core.Task{parked, running, queued, failing, closed} {
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != task.State {
			t.Fatalf("seeded task %s=%+v err=%v", task.ID, current, err)
		}
	}

	d := newForgeDispatcher(st)
	forbidMergeCalls(t, d)
	var mu sync.Mutex
	reads := map[string]int{}
	d.ViewPullRequest = func(_ context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		mu.Lock()
		reads[branch]++
		mu.Unlock()
		if repo != "acme/app" {
			t.Errorf("read repository %s", repo)
		}
		switch branch {
		case parked.Branch:
			return mergedPull(parked, 51, "parked-head", "landed-outside", "github-operator"), nil
		case running.Branch:
			return githubtrigger.PullRequest{Number: 53, State: "open", Mergeable: "MERGEABLE", HeadSHA: "running-head", HeadRef: running.Branch}, nil
		case queued.Branch:
			return githubtrigger.PullRequest{}, &githubtrigger.Error{Category: githubtrigger.ForgeStatus, Err: fmt.Errorf("%w for branch %s", githubtrigger.ErrPullRequestNotFound, branch)}
		default:
			return githubtrigger.PullRequest{}, errors.New("GitHub unavailable")
		}
	}
	log := &lines{}
	sleeps := 0
	checks := &StartupChecks{Dispatcher: d, Logf: log.logf, Sleep: func(ctx context.Context, _ time.Duration) error {
		sleeps++
		return ctx.Err()
	}}
	checks.RunGitHub(ctx, []string{"test"})
	checks.Wait()

	want := map[string]int{parked.Branch: 1, running.Branch: 1, queued.Branch: 1, failing.Branch: 1}
	mu.Lock()
	if len(reads) != len(want) {
		t.Fatalf("reads=%v, want %v", reads, want)
	}
	for branch, n := range want {
		if reads[branch] != n {
			t.Fatalf("reads=%v, want %v", reads, want)
		}
	}
	mu.Unlock()
	for _, task := range []core.Task{parked, running, queued, failing} {
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != task.State {
			t.Fatalf("task %s after the start-up read=%+v err=%v, want state %s", task.ID, current, err, task.State)
		}
		events, err := st.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if strings.HasPrefix(event.Kind, "merge.") || event.Kind == store.DriftRepairedEvent {
				t.Fatalf("task %s recorded %s from a start-up read", task.ID, event.Kind)
			}
		}
	}
	if got := log.matching("level=error", "start-up GitHub read failed", "workspace=test", "task="+failing.ID, "GitHub unavailable"); len(got) != 1 {
		t.Fatalf("failure lines=%v", log.matching(""))
	}
	if all := log.matching(""); len(all) != 1 || sleeps != 0 {
		t.Fatalf("lines=%v sleeps=%d, want only the failed read and no retry", all, sleeps)
	}
}

// TestStartupPullRequestReadStopsOnRateLimit: a rate-limited start-up read
// stops the pull_requests pass after that read, writes one error line naming
// the workspace and GitHub's reset time, and is not retried, because every
// later read would fail until the reset (component-runtime, Start-up checks
// and background loops).
func TestStartupPullRequestReadStopsOnRateLimit(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	for i, id := range []string{"first", "second", "third"} {
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		openPullRequest(t, st, ctx, id, 60+i, "head-"+id)
	}
	d := newForgeDispatcher(st)
	forbidMergeCalls(t, d)
	reset := time.Date(2026, 11, 3, 7, 0, 0, 0, time.UTC)
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{}, githubtrigger.RateLimitedError(reset, errors.New("GitHub REST status 403: API rate limit exceeded for installation"))
	}
	log := &lines{}
	sleeps := 0
	checks := &StartupChecks{Dispatcher: d, Logf: log.logf, Sleep: func(ctx context.Context, _ time.Duration) error {
		sleeps++
		return ctx.Err()
	}}
	checks.RunGitHub(ctx, []string{"test"})
	checks.Wait()
	if views != 1 || sleeps != 0 {
		t.Fatalf("views=%d sleeps=%d, want one read and no retry", views, sleeps)
	}
	if got := log.matching("level=error", "start-up GitHub reads stopped: GitHub rate limit exhausted", "workspace=test", "reset_at="+reset.Format(time.RFC3339)); len(got) != 1 {
		t.Fatalf("lines=%v", log.matching(""))
	}
	if all := log.matching(""); len(all) != 1 {
		t.Fatalf("lines=%v, want only the rate-limit line", all)
	}
}

// startupPRTrace records, in order, what one start selects, locks, and asks
// GitHub. The queue's own bookkeeping after a read is left out.
type startupPRTrace struct {
	mu     sync.Mutex
	items  []string
	views  map[string]int
	sleeps int
}

func (r *startupPRTrace) add(format string, args ...any) {
	r.mu.Lock()
	r.items = append(r.items, fmt.Sprintf(format, args...))
	r.mu.Unlock()
}

// take returns the trace, the views per task, and the retry sleeps since the
// last take, and starts a new trace.
func (r *startupPRTrace) take() ([]string, map[string]int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	items, views, sleeps := r.items, r.views, r.sleeps
	r.items, r.views, r.sleeps = nil, map[string]int{}, 0
	return items, views, sleeps
}

type startupPRLockKey struct{}

// startupPRStore records each selection and each task lock taken before that
// task's read. It can fail lookups of the merge-ready and of the open tasks,
// and refuse one task lock.
type startupPRStore struct {
	mergeIdentityStore
	trace       *startupPRTrace
	mu          sync.Mutex
	failLookups int
	failOpen    int
	refuseLock  string
	onLookup    func()
}

var (
	errStartupPRLookup = errors.New("task lookup unavailable")
	errStartupPRLock   = errors.New("task lock unavailable")
)

func startupPRIDs(tasks []core.Task) string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return strings.Join(ids, " ")
}

// inWorkspace keeps the context's workspace, as the durable stores do. The
// memory store returns every workspace's tasks.
func (s *startupPRStore) inWorkspace(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	tasks, err := s.Store.ListTasksFiltered(ctx, filter)
	return slices.DeleteFunc(tasks, func(task core.Task) bool { return task.Workspace != workspace }), err
}

func (s *startupPRStore) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	if len(filter.States) == 0 {
		s.mu.Lock()
		failed := s.failOpen > 0
		if failed {
			s.failOpen--
		}
		s.mu.Unlock()
		if failed {
			s.trace.add("%s open failed", workspace)
			return nil, errStartupPRLookup
		}
		tasks, err := s.inWorkspace(ctx, filter)
		s.trace.add("%s open [%s]", workspace, startupPRIDs(tasks))
		return tasks, err
	}
	s.mu.Lock()
	failed := s.failLookups > 0
	if failed {
		s.failLookups--
	}
	onLookup := s.onLookup
	s.mu.Unlock()
	if failed {
		s.trace.add("%s states failed", workspace)
		return nil, errStartupPRLookup
	}
	tasks, err := s.inWorkspace(ctx, filter)
	s.trace.add("%s states [%s]", workspace, startupPRIDs(tasks))
	if onLookup != nil {
		onLookup()
	}
	return tasks, err
}

func (s *startupPRStore) ListMonitorPullRequestEventsForTasks(ctx context.Context, ids []string) (map[string][]core.Event, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.trace.add("%s events [%s]", workspace, strings.Join(ids, " "))
	return s.Store.ListMonitorPullRequestEventsForTasks(ctx, ids)
}

func (s *startupPRStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	s.mu.Lock()
	refused := s.refuseLock == taskID
	if refused {
		s.refuseLock = ""
	}
	s.mu.Unlock()
	if refused {
		s.trace.add("lock refused %s", taskID)
		return errStartupPRLock
	}
	return s.Store.WithTaskSideEffectLock(ctx, taskID, func(lockedCtx context.Context) error {
		s.trace.mu.Lock()
		if s.trace.views[taskID] == 0 {
			s.trace.items = append(s.trace.items, "lock "+taskID)
		}
		s.trace.mu.Unlock()
		return fn(context.WithValue(lockedCtx, startupPRLockKey{}, taskID))
	})
}

type startupPRAnswer struct {
	pr  githubtrigger.PullRequest
	err error
}

// startupPRTask is one seeded task and the answers its pull request gets.
// confirm answers a view that follows a merge request.
type startupPRTask struct {
	id, workspace string
	// kind is gate, approved, accepted, or recorded: at the merge gate,
	// approved with the gate off, accepted but knocked out of approved, or
	// queued with only a recorded pull request.
	kind          string
	view, confirm startupPRAnswer
	checks        githubtrigger.CheckStatus
	checksErr     error
	requestErr    error
}

func (s startupPRTask) head() string   { return "head-" + s.id }
func (s startupPRTask) branch() string { return "conveyor/" + s.id }

func startupPROpen(id, mergeable string) startupPRAnswer {
	return startupPRAnswer{pr: githubtrigger.PullRequest{State: "open", Mergeable: mergeable, HeadSHA: "head-" + id}}
}

func startupPRMerged(id string) startupPRAnswer {
	return startupPRAnswer{pr: githubtrigger.PullRequest{State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "head-" + id, MergeCommitSHA: "landed-" + id, MergedBy: "github-operator"}}
}

type startupPRLogWriter struct{ lines *lines }

func (w startupPRLogWriter) Write(p []byte) (int, error) {
	w.lines.logf("%s", strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

type startupPRFixture struct {
	ctx    context.Context
	raw    mergeIdentityStore
	st     *startupPRStore
	d      *Dispatcher
	trace  *startupPRTrace
	checks *StartupChecks
	// logged holds the start-up lines and standard the process log's lines.
	logged, standard *lines
	// onView runs inside each view, before it answers.
	onView func(context.Context, string)
}

// newStartupPRFixture seeds the tasks so that every store list returns them in
// the given order, which is newest first, and wires a forge that knows each
// task by its own branch, number, and head.
func newStartupPRFixture(t *testing.T, tasks ...startupPRTask) *startupPRFixture {
	t.Helper()
	f := &startupPRFixture{ctx: forgeReconcileCtx(), raw: mergeIdentityStore{store.NewMemory()}, trace: &startupPRTrace{views: map[string]int{}}, logged: &lines{}, standard: &lines{}}
	f.st = &startupPRStore{mergeIdentityStore: f.raw, trace: f.trace}
	for i := len(tasks) - 1; i >= 0; i-- {
		f.seed(t, i+1, tasks[i])
	}
	f.d = newForgeDispatcher(f.st)
	var mu sync.Mutex
	requested := map[string]bool{}
	find := func(call string, match func(int, startupPRTask) bool) startupPRTask {
		for i, task := range tasks {
			if match(i+1, task) {
				return task
			}
		}
		t.Errorf("unexpected %s", call)
		return startupPRTask{}
	}
	f.d.ViewPullRequest = func(ctx context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		number := 0
		task := find("view of "+repo+" "+branch, func(n int, task startupPRTask) bool {
			number = n
			return repo == "acme/app" && branch == task.branch() && workspace == startupPRWorkspace(task)
		})
		mu.Lock()
		answer, name := task.view, "view"
		if requested[task.id] {
			answer, name = task.confirm, "confirm"
		}
		mu.Unlock()
		pass := "pull_requests"
		if ctx.Value(startupPRLockKey{}) == task.id {
			pass = "readiness"
		}
		f.trace.mu.Lock()
		f.trace.views[task.id]++
		f.trace.items = append(f.trace.items, pass+" "+name+" "+task.id)
		f.trace.mu.Unlock()
		if f.onView != nil {
			f.onView(ctx, task.id)
		}
		if answer.err != nil {
			return githubtrigger.PullRequest{}, answer.err
		}
		answer.pr.Number, answer.pr.HeadRef, answer.pr.BaseSHA = number, task.branch(), "base"
		return answer.pr, nil
	}
	f.d.ReadCommitChecks = func(_ context.Context, _, sha string) (githubtrigger.CheckStatus, error) {
		task := find("check read of "+sha, func(_ int, task startupPRTask) bool { return sha == task.head() })
		f.trace.add("checks %s", task.id)
		return task.checks, task.checksErr
	}
	f.d.RequestMerge = func(ctx context.Context, _ string, number int) error {
		task := find(fmt.Sprintf("merge request %d", number), func(n int, _ startupPRTask) bool { return n == number })
		f.trace.add("request %s at %s", task.id, githubtrigger.ExpectedHead(ctx))
		mu.Lock()
		requested[task.id] = true
		mu.Unlock()
		return task.requestErr
	}
	f.checks = &StartupChecks{Dispatcher: f.d, Logf: f.logged.logf, Sleep: f.sleep}
	startupPRProcessLog(t, f.standard)
	return f
}

// startupPRProcessLog sends the process log to lines until the test ends.
func startupPRProcessLog(t *testing.T, standard *lines) {
	output, flags := log.Writer(), log.Flags()
	log.SetOutput(startupPRLogWriter{standard})
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(output)
		log.SetFlags(flags)
	})
}

func startupPRWorkspace(task startupPRTask) string {
	if task.workspace != "" {
		return task.workspace
	}
	return "test"
}

func (f *startupPRFixture) workspace(name string) context.Context {
	return store.WithWorkspace(f.ctx, name)
}

func (f *startupPRFixture) seed(t *testing.T, number int, seeded startupPRTask) {
	t.Helper()
	ctx := f.workspace(startupPRWorkspace(seeded))
	if seeded.kind == "gate" { // always in workspace test
		enterMergeGate(t, f.raw, ctx, seeded.id, seeded.head(), "", true)
		return
	}
	task := core.Task{
		ID: seeded.id, Workspace: startupPRWorkspace(seeded), Repo: "app", BaseBranch: "main", Branch: seeded.branch(),
		State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(),
	}
	switch seeded.kind {
	case "approved":
		task.State, task.ReviewedHeadSHA, task.ApprovedHeadSHA = core.TaskApproved, seeded.head(), seeded.head()
	case "accepted":
		task.State, task.NextStage, task.ApprovedHeadSHA = core.TaskRunning, core.StageReview, seeded.head()
	case "recorded":
	default:
		t.Fatalf("unknown kind %q", seeded.kind)
	}
	if err := f.raw.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	switch seeded.kind {
	case "accepted":
		if err := f.raw.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 1, "verdict": "approve", "approved_head_sha": seeded.head()})}); err != nil {
			t.Fatal(err)
		}
	case "recorded":
		openPullRequest(t, f.raw, ctx, task.ID, number, seeded.head())
	}
}

func (f *startupPRFixture) sleep(ctx context.Context, _ time.Duration) error {
	f.trace.mu.Lock()
	f.trace.sleeps++
	f.trace.mu.Unlock()
	return ctx.Err()
}

func (f *startupPRFixture) task(t *testing.T, id string) core.Task {
	t.Helper()
	task, err := f.raw.GetTask(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// start runs one start to its end and returns its trace.
func (f *startupPRFixture) start(workspaces ...string) ([]string, map[string]int, int) {
	f.checks.RunGitHub(f.ctx, workspaces)
	f.checks.Wait()
	return f.trace.take()
}

func requireStartupPRTrace(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("trace:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// startupPRSelection is the pull_requests pass's three store reads.
func startupPRSelection(workspace, states, open string) []string {
	return []string{workspace + " states [" + states + "]", workspace + " open [" + open + "]", workspace + " events [" + open + "]"}
}

// TestStartupPROneObservation counts the pull request views of one start. Each
// waiting task gets one view whatever GitHub answers, readiness reads first,
// and a rate limit ends the workspace's reads with one line and no pass retry.
// Only a merge that readiness requests adds a view, to confirm it.
func TestStartupPROneObservation(t *testing.T) {
	const (
		failedLine = `level=error msg="start-up GitHub read failed" workspace=test task=%s repository=acme/app err=%s`
		limitLine  = `level=error msg="start-up GitHub reads stopped: GitHub rate limit exhausted" workspace=test reset_at=%s err=%s`
	)
	missing := &githubtrigger.Error{Category: githubtrigger.ForgeStatus, Err: fmt.Errorf("%w for the branch", githubtrigger.ErrPullRequestNotFound)}
	resetAt := time.Date(2026, 11, 3, 9, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))
	const resetText = "2026-11-03T07:00:00Z"
	limited := githubtrigger.RateLimitedError(resetAt, errors.New("API rate limit exceeded"))
	pending := githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "e2e", State: githubtrigger.CheckPending}}}
	bothSelections := func(ids string, reads ...string) []string {
		return append(append([]string{"test states [" + ids + "]"}, reads...), startupPRSelection("test", ids, ids)...)
	}
	for _, tc := range []struct {
		name       string
		tasks      []startupPRTask
		workspaces []string
		refuseLock string
		want       []string
		views      map[string]int
		logged     []string
		standard   []string
		// merged tasks end merged; every other task must be unchanged unless
		// it is listed in recorded with the last merge event its read left.
		merged   []string
		recorded map[string]string
		// restart runs a second start, which reads each task again.
		restart []string
	}{
		{
			name:    "open",
			tasks:   []startupPRTask{{id: "gate", kind: "gate", view: startupPROpen("gate", "MERGEABLE")}},
			want:    bothSelections("gate", "lock gate", "readiness view gate"),
			views:   map[string]int{"gate": 1},
			restart: bothSelections("gate", "lock gate", "readiness view gate"),
		},
		{
			name:  "unknown",
			tasks: []startupPRTask{{id: "gate", kind: "gate", view: startupPROpen("gate", "UNKNOWN")}},
			want:  bothSelections("gate", "lock gate", "readiness view gate"),
			views: map[string]int{"gate": 1},
		},
		{
			name:     "pending",
			tasks:    []startupPRTask{{id: "approved", kind: "approved", view: startupPROpen("approved", "MERGEABLE"), checks: pending}},
			want:     bothSelections("approved", "lock approved", "readiness view approved", "checks approved"),
			views:    map[string]int{"approved": 1},
			recorded: map[string]string{"approved": store.EventCheckPending},
		},
		{
			// The one row that merges, so the same spies do see a request.
			name:   "automatic merge",
			tasks:  []startupPRTask{{id: "approved", kind: "approved", view: startupPROpen("approved", "MERGEABLE"), confirm: startupPRMerged("approved")}},
			want:   append([]string{"test states [approved]", "lock approved", "readiness view approved", "checks approved", "request approved at head-approved", "readiness confirm approved"}, startupPRSelection("test", "", "")...),
			views:  map[string]int{"approved": 2},
			merged: []string{"approved"},
		},
		{
			name:     "accepted review",
			tasks:    []startupPRTask{{id: "accepted", kind: "accepted", view: startupPROpen("accepted", "MERGEABLE"), checks: pending}},
			want:     bothSelections("accepted", "lock accepted", "readiness view accepted", "checks accepted"),
			views:    map[string]int{"accepted": 1},
			recorded: map[string]string{"accepted": store.EventCheckPending},
		},
		{
			name:  "recorded",
			tasks: []startupPRTask{{id: "recorded", kind: "recorded", view: startupPROpen("recorded", "MERGEABLE")}},
			want:  bothSelectionsThen("recorded", "pull_requests view recorded"),
			views: map[string]int{"recorded": 1},
		},
		{
			name:       "lockFailure",
			tasks:      []startupPRTask{{id: "gate", kind: "gate", view: startupPROpen("gate", "MERGEABLE")}},
			refuseLock: "gate",
			want:       append(bothSelections("gate", "lock refused gate"), "pull_requests view gate"),
			views:      map[string]int{"gate": 1},
			standard:   []string{"[task gate] gate-on merge readiness: task lock unavailable"},
		},
		{
			name: "missing",
			tasks: []startupPRTask{
				{id: "gate", kind: "gate", view: startupPRAnswer{err: missing}},
				{id: "recorded", kind: "recorded", view: startupPRAnswer{err: missing}},
			},
			want:     append(bothSelections("gate recorded", "lock gate", "readiness view gate"), "pull_requests view recorded"),
			views:    map[string]int{"gate": 1, "recorded": 1},
			standard: []string{"[task gate] gate-on merge readiness: " + string(githubtrigger.ForgeStatus) + ": " + missing.Error()},
		},
		{
			name: "failure",
			tasks: []startupPRTask{
				{id: "gate", kind: "gate", view: startupPRAnswer{err: errors.New("gate read broke")}},
				{id: "approved", kind: "approved", view: startupPRAnswer{err: errors.New("approved read broke")}},
				{id: "recorded", kind: "recorded", view: startupPRAnswer{err: errors.New("recorded read broke")}},
				{id: "healthy", kind: "gate", view: startupPROpen("healthy", "MERGEABLE")},
			},
			want: append(bothSelections("gate approved recorded healthy", "lock gate", "readiness view gate", "lock healthy", "readiness view healthy",
				"lock approved", "readiness view approved"), "pull_requests view recorded"),
			views: map[string]int{"gate": 1, "approved": 1, "recorded": 1, "healthy": 1},
			logged: []string{
				fmt.Sprintf(failedLine, "gate", "gate read broke"),
				fmt.Sprintf(failedLine, "approved", "approved read broke"),
				fmt.Sprintf(failedLine, "recorded", "recorded read broke"),
			},
			recorded: map[string]string{"approved": "merge.failed"},
		},
		{
			name:   "merged by readiness",
			tasks:  []startupPRTask{{id: "gate", kind: "gate", view: startupPRMerged("gate")}, {id: "recorded", kind: "recorded", view: startupPROpen("recorded", "MERGEABLE")}},
			want:   append([]string{"test states [gate recorded]", "lock gate", "readiness view gate"}, append(startupPRSelection("test", "recorded", "recorded"), "pull_requests view recorded")...),
			views:  map[string]int{"gate": 1, "recorded": 1},
			merged: []string{"gate"},
		},
		{
			name: "limited",
			tasks: []startupPRTask{
				{id: "first", kind: "gate", view: startupPRAnswer{err: limited}},
				{id: "second", kind: "gate", view: startupPROpen("second", "MERGEABLE")},
			},
			want:   []string{"test states [first second]", "lock first", "readiness view first"},
			views:  map[string]int{"first": 1},
			logged: []string{fmt.Sprintf(limitLine, resetText, "API rate limit exceeded")},
		},
		{
			name: "limited automatic",
			tasks: []startupPRTask{
				{id: "first", kind: "approved", view: startupPRAnswer{err: limited}},
				{id: "second", kind: "approved", view: startupPROpen("second", "MERGEABLE")},
			},
			want:     []string{"test states [first second]", "lock first", "readiness view first"},
			views:    map[string]int{"first": 1},
			logged:   []string{fmt.Sprintf(limitLine, resetText, "API rate limit exceeded")},
			recorded: map[string]string{"first": ""},
		},
		{
			name: "limited checks",
			tasks: []startupPRTask{
				{id: "first", kind: "approved", view: startupPROpen("first", "MERGEABLE"), checksErr: limited},
				{id: "second", kind: "approved", view: startupPROpen("second", "MERGEABLE")},
			},
			want:     []string{"test states [first second]", "lock first", "readiness view first", "checks first"},
			views:    map[string]int{"first": 1},
			logged:   []string{fmt.Sprintf(limitLine, resetText, "API rate limit exceeded")},
			recorded: map[string]string{"first": ""},
		},
		{
			name: "pullLimited",
			tasks: []startupPRTask{
				{id: "first", kind: "recorded", view: startupPRAnswer{err: limited}},
				{id: "second", kind: "recorded", view: startupPROpen("second", "MERGEABLE")},
			},
			want:   bothSelectionsThen("first second", "pull_requests view first"),
			views:  map[string]int{"first": 1},
			logged: []string{fmt.Sprintf(limitLine, resetText, "API rate limit exceeded")},
		},
		{
			name: "workspaces",
			tasks: []startupPRTask{
				{id: "first", kind: "gate", view: startupPRAnswer{err: limited}},
				{id: "second", kind: "gate", view: startupPROpen("second", "MERGEABLE")},
				{id: "other", workspace: "other", kind: "recorded", view: startupPROpen("other", "MERGEABLE")},
			},
			workspaces: []string{"test", "other"},
			want: append([]string{"test states [first second]", "lock first", "readiness view first", "other states [other]"},
				append(startupPRSelection("other", "other", "other"), "pull_requests view other")...),
			views:  map[string]int{"first": 1, "other": 1},
			logged: []string{fmt.Sprintf(limitLine, resetText, "API rate limit exceeded")},
		},
		{
			name:   "reset",
			tasks:  []startupPRTask{{id: "first", kind: "gate", view: startupPRAnswer{err: limited}}},
			want:   []string{"test states [first]", "lock first", "readiness view first"},
			views:  map[string]int{"first": 1},
			logged: []string{fmt.Sprintf(limitLine, resetText, "API rate limit exceeded")},
		},
		{
			name:   "reset unknown",
			tasks:  []startupPRTask{{id: "first", kind: "gate", view: startupPRAnswer{err: githubtrigger.RateLimitedError(time.Time{}, errors.New("API rate limit exceeded"))}}},
			want:   []string{"test states [first]", "lock first", "readiness view first"},
			views:  map[string]int{"first": 1},
			logged: []string{fmt.Sprintf(limitLine, "unknown", "API rate limit exceeded")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartupPRFixture(t, tc.tasks...)
			if tc.name == "merged by readiness" {
				// A start completes a task only from its recorded pull request.
				openPullRequest(t, f.raw, f.ctx, "gate", 1, "head-gate")
			}
			workspaces := tc.workspaces
			if workspaces == nil {
				workspaces = []string{"test"}
			}
			before := map[string]core.Task{}
			for _, workspace := range workspaces {
				var want []string
				for _, task := range tc.tasks {
					if startupPRWorkspace(task) == workspace {
						want = append(want, task.id)
						before[task.id] = f.task(t, task.id)
					}
				}
				candidates, err := startupPullRequestCandidates(f.workspace(workspace), f.st)
				if err != nil || startupPRIDs(candidates) != strings.Join(want, " ") {
					t.Errorf("workspace %s waits on [%s] err=%v, want %v", workspace, startupPRIDs(candidates), err, want)
				}
			}

			f.trace.take()

			f.st.refuseLock = tc.refuseLock
			trace, views, sleeps := f.start(workspaces...)
			if !maps.Equal(views, tc.views) || sleeps != 0 {
				t.Errorf("views=%v sleeps=%d, want %v and no retry", views, sleeps, tc.views)
			}
			requireStartupPRTrace(t, trace, tc.want...)
			if got := f.logged.matching(""); !slices.Equal(got, tc.logged) {
				t.Fatalf("start-up lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.logged, "\n"))
			}
			if got := f.standard.matching(""); !slices.Equal(got, tc.standard) {
				t.Fatalf("process log lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.standard, "\n"))
			}
			for id, was := range before {
				current := f.task(t, id)
				if slices.Contains(tc.merged, id) {
					if current.State != core.TaskMerged {
						t.Fatalf("task %s=%+v, want merged", id, current)
					}
					continue
				}
				event, changed := tc.recorded[id]
				if !changed && !reflect.DeepEqual(current, was) {
					t.Fatalf("task %s=%+v, want unchanged %+v", id, current, was)
				}
				if current.State != was.State {
					t.Fatalf("task %s state=%s, want %s", id, current.State, was.State)
				}
				kinds := mergeEventKinds(t, f.raw, f.ctx, id)
				if !changed && len(kinds) != 0 {
					t.Fatalf("task %s recorded %v", id, kinds)
				}
				if event != "" && (len(kinds) == 0 || kinds[len(kinds)-1] != event) {
					t.Fatalf("task %s recorded %v, want %s last", id, kinds, event)
				}
			}

			switch {
			case tc.name == "failure":
				// The unread automatic merge keeps its evidence and its job.
				if pending := lastPayload(t, f.raw, f.ctx, "approved", store.EventCheckPending); pending["read_failed"] != true {
					t.Fatalf("merge.check_pending=%v", pending)
				}
				select {
				case queued := <-f.d.memoryQueue:
					if queued.TaskID != "approved" {
						t.Fatalf("queued=%+v", queued)
					}
				default:
					t.Fatal("the unread automatic merge queued no job")
				}
			case strings.HasPrefix(tc.name, "limited"), tc.name == "pullLimited":
				// The same spies see a retry and the second task's lock once
				// the pass really fails, so their silence above is no accident.
				f.st.failLookups = 1
				if again, _, slept := f.start("test"); slept != 1 || again[0] != "test states failed" {
					t.Fatalf("control start slept %d times:\n%s", slept, strings.Join(again, "\n"))
				}
			}
			if tc.restart != nil {
				again, views, _ := f.start(workspaces...)
				requireStartupPRTrace(t, again, tc.restart...)
				if !maps.Equal(views, tc.views) {
					t.Fatalf("second start views=%v, want %v", views, tc.views)
				}
			}
		})
	}
}

// bothSelectionsThen is the trace of a start in which readiness finds nothing
// to act on and the pull_requests pass makes the reads.
func bothSelectionsThen(ids string, reads ...string) []string {
	return append(append([]string{"test states [" + ids + "]"}, startupPRSelection("test", ids, ids)...), reads...)
}

// startupPRRetry runs one start in which a pass fails its lookup, and holds that
// pass's retry in its sleep. release lets the retry go on.
func startupPRRetry(t *testing.T, f *startupPRFixture) (release func()) {
	t.Helper()
	sleeping, wake := make(chan struct{}), make(chan struct{})
	f.checks.Sleep = func(ctx context.Context, d time.Duration) error {
		if err := f.sleep(ctx, d); err != nil {
			return err
		}
		close(sleeping)
		<-wake
		return ctx.Err()
	}
	f.checks.RunGitHub(f.ctx, []string{"test"})
	<-sleeping
	return func() { close(wake) }
}

// TestStartupPRRetryAfterLookup: one pass's lookup fails, the other pass reads
// the task, and the later successful attempt finds the task and does not read
// it again, whatever GitHub answered. After a rate limit it looks up nothing.
func TestStartupPRRetryAfterLookup(t *testing.T) {
	const (
		retryLine  = `level=error msg="start-up check failed" workspace=test pass=%s attempt=1 retry_in=5s err=task lookup unavailable`
		failedLine = `level=error msg="start-up GitHub read failed" workspace=test task=%s repository=acme/app err=read broke`
		limitLine  = `level=error msg="start-up GitHub reads stopped: GitHub rate limit exhausted" workspace=test reset_at=2026-11-03T07:00:00Z err=API rate limit exceeded`
	)
	missing := &githubtrigger.Error{Category: githubtrigger.ForgeStatus, Err: githubtrigger.ErrPullRequestNotFound}
	limited := githubtrigger.RateLimitedError(time.Date(2026, 11, 3, 7, 0, 0, 0, time.UTC), errors.New("API rate limit exceeded"))
	for _, tc := range []struct {
		id, kind string
		view     startupPRAnswer
		// pullFails fails the pull_requests pass's lookup, not readiness's.
		pullFails bool
		first     []string
		retry     []string
		state     core.TaskState
		lines     []string
	}{
		{id: "gate", kind: "gate", view: startupPROpen("gate", "MERGEABLE"), state: core.TaskAwaiting, retry: []string{"test states [gate]"}},
		{id: "automatic", kind: "approved", view: startupPROpen("automatic", "MERGEABLE"), state: core.TaskApproved, retry: []string{"test states [automatic]"}},
		{id: "merged", kind: "gate", view: startupPRMerged("merged"), state: core.TaskMerged, retry: []string{"test states []"}},
		{id: "missing", kind: "gate", view: startupPRAnswer{err: missing}, state: core.TaskAwaiting, retry: []string{"test states [missing]"}},
		{id: "failed", kind: "gate", view: startupPRAnswer{err: errors.New("read broke")}, state: core.TaskAwaiting, retry: []string{"test states [failed]"}, lines: []string{fmt.Sprintf(failedLine, "failed")}},
		{id: "limited", kind: "gate", view: startupPRAnswer{err: limited}, state: core.TaskAwaiting, lines: []string{limitLine}},
		{
			id: "pull", kind: "gate", view: startupPROpen("pull", "MERGEABLE"), pullFails: true, state: core.TaskAwaiting,
			first: []string{"test states [pull]", "lock pull", "readiness view pull", "test states [pull]", "test open failed"},
			retry: startupPRSelection("test", "pull", "pull"),
		},
	} {
		t.Run(tc.id, func(t *testing.T) {
			f := newStartupPRFixture(t, startupPRTask{id: tc.id, kind: tc.kind, view: tc.view, confirm: startupPRMerged(tc.id)})
			// The pull_requests pass applies a merge only to a recorded pull request.
			openPullRequest(t, f.raw, f.ctx, tc.id, 1, "head-"+tc.id)
			failing := fmt.Sprintf(retryLine, StartupMergeReadinessPass)
			lines := append([]string{failing}, tc.lines...)
			if tc.first == nil {
				tc.first = append(append([]string{"test states failed"}, startupPRSelection("test", tc.id, tc.id)...), "pull_requests view "+tc.id)
			}
			if tc.pullFails {
				f.st.failOpen = 1
				lines = []string{fmt.Sprintf(retryLine, StartupPullRequestsPass)}
			} else {
				f.st.failLookups = 1
			}
			release := startupPRRetry(t, f)
			trace, views, sleeps := f.trace.take()
			requireStartupPRTrace(t, trace, tc.first...)
			if views[tc.id] != 1 || sleeps != 1 {
				t.Fatalf("before the retry views=%v sleeps=%d, want one of each", views, sleeps)
			}
			if got := f.task(t, tc.id).State; got != tc.state {
				t.Fatalf("state=%s before the retry, want %s", got, tc.state)
			}

			release()
			f.checks.Wait()
			trace, views, sleeps = f.trace.take()
			if total := 1 + views[tc.id]; total != 1 || sleeps != 0 {
				t.Errorf("task %s has %d views in total and the retry slept %d times, want one view and no sleep", tc.id, total, sleeps)
			}
			requireStartupPRTrace(t, trace, tc.retry...)
			if got := f.task(t, tc.id).State; got != tc.state {
				t.Fatalf("state=%s, want %s", got, tc.state)
			}
			if got := f.logged.matching(""); !slices.Equal(got, lines) {
				t.Fatalf("start-up lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(lines, "\n"))
			}
			if got := f.standard.matching(""); len(got) != 0 {
				t.Fatalf("process log lines=%v", got)
			}
			if tc.id != "automatic" {
				return
			}
			// A later check delivery still merges the approved task, with its
			// own read and confirmation.
			if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", "head-automatic", nil); err != nil {
				t.Fatal(err)
			}
			trace, _, _ = f.trace.take()
			requireStartupPRTrace(t, trace, "test states [automatic]", "lock automatic", "readiness view automatic", "checks automatic",
				"request automatic at head-automatic", "readiness confirm automatic")
			if got := f.task(t, "automatic").State; got != core.TaskMerged {
				t.Fatalf("state=%s after the delivery, want merged", got)
			}
		})
	}
}

// TestStartupPRMergeConfirmation: a merge readiness requests at start keeps
// its own confirmation read, which is no second observation, and a rate limit
// on that read still ends the start-up reads.
func TestStartupPRMergeConfirmation(t *testing.T) {
	passed := githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "e2e", State: githubtrigger.CheckPassed}}}
	lost := &githubtrigger.Error{Category: githubtrigger.ForgeRequest, Err: errors.New("connection reset")}
	limited := githubtrigger.RateLimitedError(time.Date(2026, 11, 3, 7, 0, 0, 0, time.UTC), errors.New("API rate limit exceeded"))
	merge := []string{"lock landing", "readiness view landing", "checks landing", "request landing at head-landing", "readiness confirm landing"}
	for _, tc := range []struct {
		name       string
		requestErr error
		confirm    startupPRAnswer
		limited    bool
	}{
		{name: "accepted", confirm: startupPRMerged("landing")},
		{name: "uncertain", requestErr: lost, confirm: startupPRMerged("landing")},
		{name: "limited", requestErr: lost, confirm: startupPRAnswer{err: limited}, limited: true},
		{name: "limited after acceptance", confirm: startupPRAnswer{err: limited}, limited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartupPRFixture(t,
				startupPRTask{id: "landing", kind: "approved", view: startupPROpen("landing", "MERGEABLE"), checks: passed, requestErr: tc.requestErr, confirm: tc.confirm},
				startupPRTask{id: "later", kind: "recorded", view: startupPROpen("later", "MERGEABLE")},
			)
			trace, views, sleeps := f.start("test")
			want := append([]string{"test states [landing later]"}, merge...)
			wantViews := map[string]int{"landing": 2}
			if !tc.limited {
				want = append(append(want, startupPRSelection("test", "later", "later")...), "pull_requests view later")
				wantViews["later"] = 1
			}
			requireStartupPRTrace(t, trace, want...)
			if !maps.Equal(views, wantViews) || sleeps != 0 {
				t.Fatalf("views=%v sleeps=%d, want %v and no retry", views, sleeps, wantViews)
			}
			if got := f.standard.matching(""); len(got) != 0 {
				t.Fatalf("process log lines=%v", got)
			}
			kinds := strings.Join(mergeEventKinds(t, f.raw, f.ctx, "landing"), ",")
			state := f.task(t, "landing").State
			if !tc.limited {
				if state != core.TaskMerged || kinds != "merge.requested,merge.confirmed" || len(f.logged.matching("")) != 0 {
					t.Fatalf("state=%s events=%s lines=%v", state, kinds, f.logged.matching(""))
				}
				return
			}
			if state != core.TaskApproved || kinds != "merge.requested,merge.failed" {
				t.Fatalf("state=%s events=%s", state, kinds)
			}
			if got := f.logged.matching(""); len(got) != 1 || len(f.logged.matching("start-up GitHub reads stopped: GitHub rate limit exhausted", "workspace=test reset_at=2026-11-03T07:00:00Z", "API rate limit exceeded")) != 1 {
				t.Fatalf("lines=%v, want one line naming the reset", got)
			}
		})
	}
}

// startupPRDoneContext reports the first Done call after it is armed. A pass
// calls Done when it has to wait for the other pass.
type startupPRDoneContext struct {
	context.Context
	armed   atomic.Bool
	once    sync.Once
	waiting chan struct{}
}

func (c *startupPRDoneContext) Done() <-chan struct{} {
	if c.armed.Load() {
		c.once.Do(func() { close(c.waiting) })
	}
	return c.Context.Done()
}

// TestStartupPRPassExclusion: a readiness retry that wakes while the
// pull_requests pass is inside a GitHub read waits for that pass. It then
// skips the task, or ends without a lookup when the server stops.
func TestStartupPRPassExclusion(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		name := "waits"
		if stopped {
			name = "stops while waiting"
		}
		t.Run(name, func(t *testing.T) {
			f := newStartupPRFixture(t, startupPRTask{id: "gate", kind: "gate", view: startupPROpen("gate", "MERGEABLE")})
			service, cancel := context.WithCancel(f.ctx)
			defer cancel()
			done := &startupPRDoneContext{Context: service, waiting: make(chan struct{})}
			f.ctx = done
			reading, answer := make(chan struct{}), make(chan struct{})
			var first sync.Once
			f.onView = func(context.Context, string) {
				first.Do(func() { close(reading) })
				<-answer
			}
			entered := make(chan struct{}, 8)
			f.st.failLookups = 1
			sleeping, wake := make(chan struct{}), make(chan struct{})
			f.checks.Sleep = func(ctx context.Context, _ time.Duration) error {
				close(sleeping)
				<-wake
				return ctx.Err()
			}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				f.checks.RunGitHub(done, []string{"test"})
			}()
			<-sleeping
			<-reading
			f.st.mu.Lock()
			f.st.onLookup = func() { entered <- struct{}{} }
			f.st.mu.Unlock()
			done.armed.Store(true)
			close(wake)
			waited := false
			select {
			case <-done.waiting:
				waited = true
			case <-entered:
				t.Error("the readiness retry ran while the pull_requests pass was reading")
			}
			if stopped {
				cancel()
			}
			if stopped && waited {
				// The waiting retry ends while the other pass still reads.
				f.checks.Wait()
			}
			close(answer)
			<-returned
			f.checks.Wait()
			trace, views, _ := f.trace.take()
			want := append(append([]string{"test states failed"}, startupPRSelection("test", "gate", "gate")...), "pull_requests view gate")
			if !stopped {
				want = append(want, "test states [gate]")
			}
			if views["gate"] != 1 {
				t.Errorf("views=%v, want one", views)
			}
			requireStartupPRTrace(t, trace, want...)
		})
	}
}

// TestStartupPRCallerIsolation: a start reads an UNKNOWN pull request once,
// and every other caller of the same reader keeps its three tries afterwards.
func TestStartupPRCallerIsolation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
		call func(*testing.T, *startupPRFixture, core.Task)
	}{
		{name: "timed read", want: 4, call: func(t *testing.T, f *startupPRFixture, _ core.Task) {
			timed := &GitHubFallback{Dispatcher: f.d, Logf: f.logged.logf}
			if waiting, err := timed.readWaiting(f.ctx, "test"); err != nil || !waiting {
				t.Fatalf("waiting=%t err=%v", waiting, err)
			}
		}},
		{name: "check delivery", want: 3, call: func(t *testing.T, f *startupPRFixture, _ core.Task) {
			if err := f.d.ApplyChecksDelivery(f.ctx, "acme/app", "head-gate", nil); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "public readiness", want: 3, call: func(t *testing.T, f *startupPRFixture, task core.Task) {
			if readiness, err := f.d.ReadMergeReadiness(f.ctx, task); err != nil || readiness.State != "UNKNOWN" {
				t.Fatalf("readiness=%+v err=%v", readiness, err)
			}
		}},
		{name: "gate merge", want: 3, call: func(t *testing.T, f *startupPRFixture, task core.Task) {
			var notReady *ErrGateMergeNotReady
			if _, err := f.d.MergeAtGate(store.WithActor(f.ctx, gateOperator), task, gateOperator); !errors.As(err, &notReady) || notReady.State != "UNKNOWN" {
				t.Fatalf("err=%v, want UNKNOWN readiness", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartupPRFixture(t, startupPRTask{id: "gate", kind: "gate", view: startupPROpen("gate", "UNKNOWN")})
			if _, views, _ := f.start("test"); views["gate"] != 1 {
				t.Fatalf("start views=%v, want one", views)
			}
			tc.call(t, f, f.task(t, "gate"))
			if _, views, _ := f.trace.take(); views["gate"] != tc.want {
				t.Fatalf("views=%v, want %d", views, tc.want)
			}
		})
	}
}

// startupPRFaultStore fails one kind of store call after GitHub answered.
type startupPRFaultStore struct {
	crateIdentityStore
	// failChecks fails the next read of the check-status events, failLock the
	// next task lock, failStatus every policy status update, enqueueErr every
	// retry job, and failEvent every append of that event kind.
	failChecks, failLock bool
	failStatus           bool
	enqueueErr           error
	failEvent            string
}

func (s *startupPRFaultStore) ListCheckStatusEvents(ctx context.Context, ids []string) (map[string][]core.Event, error) {
	if s.failChecks {
		s.failChecks = false
		return nil, errors.New("events unavailable")
	}
	return s.crateIdentityStore.ListCheckStatusEvents(ctx, ids)
}

func (s *startupPRFaultStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	if s.failLock {
		s.failLock = false
		return errStartupPRLock
	}
	return s.crateIdentityStore.WithTaskSideEffectLock(ctx, taskID, fn)
}

func (s *startupPRFaultStore) UpdateReviewPolicyStatus(ctx context.Context, row core.ReviewPolicyStatus) (core.ReviewPolicyStatus, error) {
	if s.failStatus {
		return core.ReviewPolicyStatus{}, errors.New("status row unavailable")
	}
	return s.crateIdentityStore.UpdateReviewPolicyStatus(ctx, row)
}

func (s *startupPRFaultStore) EnqueueCheckStatusRetry(ctx context.Context, taskID string) (bool, error) {
	if s.enqueueErr != nil {
		return false, s.enqueueErr
	}
	return s.crateIdentityStore.EnqueueCheckStatusRetry(ctx, taskID)
}

func (s *startupPRFaultStore) AppendEvent(ctx context.Context, event core.Event) error {
	if s.failEvent != "" && event.Kind == s.failEvent {
		return errors.New("append unavailable")
	}
	return s.crateIdentityStore.AppendEvent(ctx, event)
}

// startupPRFaultFixture is an approved gate-off task on a crate branch, which a
// start reads first, and an older task that only waits on its pull request.
type startupPRFaultFixture struct {
	*rebaseFixture
	faults           *startupPRFaultStore
	logged, standard *lines
	// view, when set, answers the first task's pull request reads.
	view   func(read int) (githubtrigger.PullRequest, error)
	reads  map[string]int
	sleeps int
}

const startupPRSecondBranch = "conveyor/second"

func newStartupPRFaultFixture(t *testing.T, tc rebaseCase) *startupPRFaultFixture {
	t.Helper()
	f := &startupPRFaultFixture{rebaseFixture: newRebaseFixture(t, tc), logged: &lines{}, standard: &lines{}, reads: map[string]int{}}
	second := core.Task{ID: "second", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: startupPRSecondBranch,
		State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Add(-time.Hour)}
	if err := f.st.CreateTask(f.ctx, second); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, f.st, f.ctx, second.ID, 8, "head-second")
	f.faults = &startupPRFaultStore{crateIdentityStore: f.st}
	f.d.Store = f.faults
	f.d.ViewPullRequest = func(_ context.Context, _, branch string) (githubtrigger.PullRequest, error) {
		f.reads[branch]++
		if branch == startupPRSecondBranch {
			return githubtrigger.PullRequest{Number: 8, State: "open", Mergeable: "MERGEABLE", HeadSHA: "head-second", HeadRef: branch}, nil
		}
		if f.view != nil {
			return f.view(f.reads[branch])
		}
		return f.pr, nil
	}
	startupPRProcessLog(t, f.standard)
	return f
}

func (f *startupPRFaultFixture) start() {
	checks := &StartupChecks{Dispatcher: f.d, Logf: f.logged.logf, Sleep: func(ctx context.Context, _ time.Duration) error {
		f.sleeps++
		return ctx.Err()
	}}
	checks.RunGitHub(f.ctx, []string{"test"})
	checks.Wait()
}

func requireStartupPRLines(t *testing.T, sink string, got *lines, want ...string) {
	t.Helper()
	if all := got.matching(""); !slices.Equal(all, want) {
		t.Errorf("%s lines:\n%s\nwant:\n%s", sink, strings.Join(all, "\n"), strings.Join(want, "\n"))
	}
}

const (
	startupPRLimitLine = `level=error msg="start-up GitHub reads stopped: GitHub rate limit exhausted" workspace=test reset_at=2026-11-03T07:00:00Z err=API rate limit exceeded`
	startupPRSweepLine = "[task rebase-task] merge readiness: "
)

func startupPRLimit() error {
	return githubtrigger.RateLimitedError(time.Date(2026, 11, 3, 7, 0, 0, 0, time.UTC), errors.New("API rate limit exceeded"))
}

// TestStartupPRKeepsEveryLimit rate-limits each GitHub call that a start can
// make besides its pull request views. A wrapper, a stored text, or a store
// failure after the call hides the limit, and it still ends the workspace's
// reads after that task, with one line and no pass retry. The same call without
// a limit, or with another failure whose text names one, ends nothing.
func TestStartupPRKeepsEveryLimit(t *testing.T) {
	refreshed := func(f *startupPRFaultFixture) { f.pr.HeadSHA, f.clean = rebasedHead, false }
	documented := func(f *startupPRFaultFixture) {
		refreshed(f)
		f.d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
			return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "present", Policy: &docsconfig.Config{}}
		}
	}
	files := func(f *startupPRFaultFixture, answer func() error) {
		f.d.ObserveDesignMerge = func(context.Context, monitor.Observation, string) error { return nil }
		f.d.ListPullRequestFiles = func(context.Context, string, int) ([]string, error) { return nil, answer() }
	}
	publish := func(f *startupPRFaultFixture, answer func() error) {
		f.d.PublishPolicyStatus = func(context.Context, githubtrigger.PolicyStatusPublication) (githubtrigger.PolicyStatusResult, error) {
			return githubtrigger.PolicyStatusResult{Written: true}, answer()
		}
	}
	paths := func(f *startupPRFaultFixture, answer func() error) {
		f.d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"app/main.go"}, answer()
		}
	}
	for _, tc := range []struct {
		name  string
		setup rebaseCase
		// call wires the GitHub call that answers with answer's error.
		call func(f *startupPRFaultFixture, answer func() error)
		// fault breaks the store in the rate-limited start.
		fault func(*startupPRFaultStore)
		// standard is the process log of the rate-limited start, and answered
		// that of a start whose call succeeds.
		standard, answered []string
		// event is what the first task records last, whatever the call answers.
		event string
	}{
		{
			name: "check status, then the event read fails",
			call: func(f *startupPRFaultFixture, answer func() error) {
				f.d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
					return githubtrigger.CheckStatus{}, answer()
				}
			},
			fault:    func(st *startupPRFaultStore) { st.failChecks = true },
			standard: []string{startupPRSweepLine + "events unavailable"},
		},
		{
			name: "check status, then the retry job fails",
			call: func(f *startupPRFaultFixture, answer func() error) {
				f.d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
					return githubtrigger.CheckStatus{}, answer()
				}
			},
			fault:    func(st *startupPRFaultStore) { st.enqueueErr = errors.New("queue unavailable") },
			standard: []string{startupPRSweepLine + "arrange check-status retry: queue unavailable"},
			event:    store.EventCheckPending,
		},
		{
			name: "policy status, then the merge.failed write fails", setup: rebaseCase{mode: riskpolicy.ModeEnforce},
			call:     publish,
			fault:    func(st *startupPRFaultStore) { st.failEvent = "merge.failed" },
			standard: []string{startupPRSweepLine + "record merge failure: append unavailable"},
		},
		{
			name: "policy status, then its row write fails", setup: rebaseCase{mode: riskpolicy.ModeEnforce},
			call:     publish,
			fault:    func(st *startupPRFaultStore) { st.failStatus = true },
			standard: []string{startupPRSweepLine + "record policy status failure: status row unavailable"},
			event:    "merge.failed",
		},
		{
			name: "merge request that landed",
			call: func(f *startupPRFaultFixture, answer func() error) {
				merge := f.d.RequestMerge
				f.d.RequestMerge = func(ctx context.Context, repo string, number int) error {
					return errors.Join(merge(ctx, repo, number), answer())
				}
			},
			event: "merge.confirmed",
		},
		{
			name: "merge request that did not land",
			call: func(f *startupPRFaultFixture, answer func() error) {
				merge := f.d.RequestMerge
				f.d.RequestMerge = func(ctx context.Context, repo string, number int) error {
					if err := answer(); err != nil {
						return err
					}
					return merge(ctx, repo, number)
				}
			},
			fault:    func(st *startupPRFaultStore) { st.failEvent = "merge.failed" },
			standard: []string{startupPRSweepLine + "record merge failure: append unavailable"},
			event:    "merge.requested",
		},
		{
			name: "crate branch update", setup: rebaseCase{mergeableState: "behind"},
			call: func(f *startupPRFaultFixture, answer func() error) {
				f.d.UpdatePullRequestBranch = func(context.Context, string, int, string) error { return answer() }
			},
			fault:    func(st *startupPRFaultStore) { st.failEvent = "merge.failed" },
			standard: []string{startupPRSweepLine + "record merge failure: append unavailable"},
			answered: []string{startupPRSweepLine + "GitHub is updating the pull request from its crate branch."},
		},
		{name: "merged files in readiness", call: files, event: "merge.confirmed"},
		{
			name: "merged files in the pull request pass",
			call: func(f *startupPRFaultFixture, answer func() error) {
				// Readiness cannot lock the task, so the other pass applies the merge.
				f.pr.Merged, f.pr.State, f.pr.MergeCommitSHA = true, "closed", "landed"
				f.faults.failLock = true
				files(f, answer)
			},
			standard: []string{startupPRSweepLine + "task lock unavailable"},
			answered: []string{startupPRSweepLine + "task lock unavailable"},
			event:    "merge.reconciled",
		},
		{
			name: "branch deletion",
			call: func(f *startupPRFaultFixture, answer func() error) {
				f.d.Cfg.DeleteMergedTaskBranch = true
				f.d.DeleteBranch = func(context.Context, string, string) error { return answer() }
			},
			event: "merge.branch_delete_failed",
		},
		{
			name: "submission read of a refresh",
			call: func(f *startupPRFaultFixture, answer func() error) {
				documented(f)
				f.d.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
					return githubtrigger.SubmissionPullRequest{}, answer()
				}
			},
		},
		{
			name: "documented paths of a refresh",
			call: func(f *startupPRFaultFixture, answer func() error) {
				documented(f)
				f.d.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
					pr := githubtrigger.SubmissionPullRequest{Number: f.pr.Number, URL: f.pr.URL}
					pr.Head.SHA, pr.Head.Ref, pr.Base.SHA, pr.Base.Ref = f.pr.HeadSHA, f.pr.HeadRef, f.pr.BaseSHA, f.pr.BaseRef
					return pr, nil
				}
				paths(f, answer)
			},
		},
		{
			name: "rated paths of a refresh", setup: rebaseCase{mode: riskpolicy.ModeRecord},
			call: func(f *startupPRFaultFixture, answer func() error) {
				refreshed(f)
				paths(f, answer)
			},
		},
		{
			name: "rebase proof of a refresh",
			call: func(f *startupPRFaultFixture, answer func() error) {
				refreshed(f)
				f.d.IsCleanBaseRebase = func(context.Context, string, string, string, string) (bool, error) { return false, answer() }
			},
			standard: []string{"[task rebase-task] clean-rebase check of head " + rebasedHead + ": compare heads: API rate limit exceeded"},
		},
	} {
		for _, mode := range []struct {
			name string
			err  error
		}{
			{name: "limited", err: startupPRLimit()},
			{name: "answered"},
			{name: "failed with the same text", err: &githubtrigger.Error{Category: githubtrigger.ForgeStatus, Err: errors.New("API rate limit exceeded")}},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				f := newStartupPRFaultFixture(t, tc.setup)
				limited, calls := mode.name == "limited", 0
				tc.call(f, func() error {
					calls++
					if limited && tc.fault != nil {
						tc.fault(f.faults)
					}
					return mode.err
				})
				f.start()
				if calls == 0 || f.sleeps != 0 {
					t.Fatalf("calls=%d sleeps=%d, want the call and no pass retry", calls, f.sleeps)
				}
				if !limited {
					if f.reads[startupPRSecondBranch] != 1 {
						t.Errorf("the second task was read %d times, want one", f.reads[startupPRSecondBranch])
					}
					requireStartupPRLines(t, "start-up", f.logged)
					if mode.err == nil {
						requireStartupPRLines(t, "process log", f.standard, tc.answered...)
					}
					return
				}
				if f.reads[startupPRSecondBranch] != 0 {
					t.Errorf("the second task was read %d times after the limit", f.reads[startupPRSecondBranch])
				}
				requireStartupPRLines(t, "start-up", f.logged, startupPRLimitLine)
				requireStartupPRLines(t, "process log", f.standard, tc.standard...)
				if kinds := eventKinds(t, f.st, f.ctx, f.task.ID); tc.event != "" && !slices.Contains(kinds, tc.event) {
					t.Errorf("events=%v, want %s", kinds, tc.event)
				}
			})
		}
	}
}

// TestStartupPRReportsOtherFailures: a store failure that follows a failed read
// stays in the process log, and the read has only its start-up line.
func TestStartupPRReportsOtherFailures(t *testing.T) {
	const failedLine = `level=error msg="start-up GitHub read failed" workspace=test task=rebase-task repository=acme/app err=read broke`
	for _, tc := range []struct {
		name string
		// lost fails the merge request, and the confirmation is rate limited.
		// Otherwise the first view fails.
		lost  bool
		fault func(*startupPRFaultFixture)
		// startup and standard are the two log sinks.
		startup, standard string
	}{
		{
			name: "retry job", startup: failedLine, standard: "arrange check-status retry: queue unavailable",
			fault: func(f *startupPRFaultFixture) {
				f.faults.enqueueErr = errors.New("queue unavailable")
			},
		},
		{
			name: "retry job with the text of the read", startup: failedLine, standard: "arrange check-status retry: read broke",
			fault: func(f *startupPRFaultFixture) {
				f.faults.enqueueErr = errors.New("read broke")
			},
		},
		{
			name: "merge.failed write", startup: failedLine, standard: "record merge failure: append unavailable",
			fault: func(f *startupPRFaultFixture) { f.faults.failEvent = "merge.failed" },
		},
		{
			name: "merge.failed write after a lost merge request", lost: true, startup: startupPRLimitLine,
			standard: "merge request: connection reset\nrecord merge failure: append unavailable",
			fault:    func(f *startupPRFaultFixture) { f.faults.failEvent = "merge.failed" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartupPRFaultFixture(t, rebaseCase{})
			reads := map[string]int{f.task.Branch: 1, startupPRSecondBranch: 1}
			f.view = func(int) (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{}, errors.New("read broke")
			}
			if tc.lost {
				reads = map[string]int{f.task.Branch: 2}
				f.view = func(read int) (githubtrigger.PullRequest, error) {
					if read == 1 {
						return f.pr, nil
					}
					return githubtrigger.PullRequest{}, startupPRLimit()
				}
				f.d.RequestMerge = func(context.Context, string, int) error {
					return &githubtrigger.Error{Category: githubtrigger.ForgeRequest, Err: errors.New("connection reset")}
				}
			}
			tc.fault(f)
			f.start()
			if !maps.Equal(f.reads, reads) || f.sleeps != 0 {
				t.Errorf("reads=%v sleeps=%d, want %v and no pass retry", f.reads, f.sleeps, reads)
			}
			requireStartupPRLines(t, "start-up", f.logged, tc.startup)
			requireStartupPRLines(t, "process log", f.standard, startupPRSweepLine+tc.standard)
		})
	}
}

// TestStartupPRErrorTypesKeepTextAndUnwrapping: the two private error types a
// start takes apart read and unwrap for every other caller as the plain wrapped
// errors do.
func TestStartupPRErrorTypesKeepTextAndUnwrapping(t *testing.T) {
	read, request, write := startupPRLimit(), errors.New("connection reset"), errors.New("append unavailable")
	for _, tc := range []struct{ typed, plain error }{
		{
			typed: &unreadConfirmationError{repository: "acme/app", number: 7, request: request, read: read},
			plain: fmt.Errorf("GitHub did not confirm the merge. The pull request can already be merged. Merge request for %s#%d: %w. Pull request read: %v", "acme/app", 7, request, read),
		},
		{
			typed: &unrecordedMergeFailureError{failure: read, err: write},
			plain: fmt.Errorf("%v; record merge failure: %w", read, write),
		},
	} {
		if tc.typed.Error() != tc.plain.Error() || errors.Unwrap(tc.typed) != errors.Unwrap(tc.plain) || rateLimited(tc.typed) {
			t.Errorf("error %q unwraps to %v, want %q and %v", tc.typed, errors.Unwrap(tc.typed), tc.plain, errors.Unwrap(tc.plain))
		}
	}
}

// The start-up delivery pass can stop one summary and find another pull request
// locked. The committed stop sends its one notice, and the pass runs again.
func TestStartupStopNotice(t *testing.T) {
	ctx, st, checks, log := newDriftFixture(t)
	ledger := &stopLedger{Backend: st, ctx: ctx, jobs: &jobRecorder{}}
	ledger.running(t, st, "stops")
	ledger.running(t, st, "waits")
	checks.Dispatcher.Notifications = notificationService(st, &notifyStore{}, ledger.jobs)
	pass := &committingPass{stops: "stops", waits: "waits", append: st.Backend.AppendEvent}
	st.deliveries = pass.run
	checks.RunDrift(ctx, []string{"test"})
	checks.retries.Wait()
	if failed := log.matching("start-up check failed", "pass="+store.DriftPassVerificationDeliveries, store.ErrVerificationDeliveryBusy.Error()); pass.runs != 2 || len(failed) != 1 {
		t.Fatalf("the pass ran %d times with failures %v, want one busy run and one more", pass.runs, failed)
	}
	stops, waits := ledger.failures(t, "stops"), ledger.failures(t, "waits")
	if len(stops) != 1 || len(waits) != 1 {
		t.Fatalf("the pass stored %d and %d failures, want one each", len(stops), len(waits))
	}
	ledger.requireStopEmails(t, "start-up", "stops", stops[0])
	ledger.requireStopEmails(t, "a failure with a planned round", "waits")
}
