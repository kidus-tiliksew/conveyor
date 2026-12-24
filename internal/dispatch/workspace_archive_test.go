package dispatch

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// archiveStates is the stored archive state that the code under test reads.
type archiveStates struct {
	mu       sync.Mutex
	archived map[string]bool
	errs     map[string]error
	asked    chan string
}

func newArchiveStates() *archiveStates {
	return &archiveStates{archived: map[string]bool{}, errs: map[string]error{}, asked: make(chan string, 1024)}
}

func (a *archiveStates) set(workspace string, archived bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.archived[workspace], a.errs[workspace] = archived, err
}

func (a *archiveStates) open(_ context.Context, workspace string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked <- workspace
	return !a.archived[workspace], a.errs[workspace]
}

const archiveLimit = 10 * time.Second

func arrives[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case value := <-c:
		return value
	case <-time.After(archiveLimit):
		t.Fatalf("%s did not happen", what)
		panic("unreachable")
	}
}

func settles(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(archiveLimit); !cond(); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func openSubscriptions(hub *changes.Hub) int {
	fields := reflect.ValueOf(hub).Elem()
	mu := (*sync.Mutex)(fields.FieldByName("mu").Addr().UnsafePointer())
	mu.Lock()
	defer mu.Unlock()
	return fields.FieldByName("subs").Len()
}

// A claim whose lease ended during an archive stays claimed until the restore.
// The first clock pass after it, and nothing else, returns the claim to the
// queue once. The sweep of review rounds stops and resumes with the clock.
func TestArchiveClock(t *testing.T) {
	st := store.NewVolatileBackend()
	system := store.WithActor(t.Context(), store.SystemActor())
	ctx := store.WithWorkspace(system, "test")
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app.git", Base: "main"}}}
	h := &alarmHarness{t: t, ctx: ctx, st: st, hub: st.Changes()}
	states := newArchiveStates()
	d := New(st, cfg, nil)
	d.WorkspaceOpen = states.open
	sweeps := make(chan string, 1024)
	d.AutomaticReviewRecovery = func(ctx context.Context, _ time.Time) (int, error) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		sweeps <- workspace
		return 0, nil
	}
	swept := func(what, workspace string) {
		t.Helper()
		for arrives(t, what, sweeps) != workspace {
		}
	}
	rt := logqueue.NewRuntime(st.Log(), logqueue.Options{Workspaces: []string{"test", "live"}, WorkerID: "test", Changes: st.Changes(), Deadlines: StoreDeadlines(st), Admit: states.open})
	for _, registration := range d.Registrations(&ShutdownMarker{}) {
		rt.Register(registration)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), archiveLimit)
		defer cancel()
		_ = rt.StopAndCancel(stop)
	})
	swept("the first sweep", "test")
	arrives(t, "the end of the drop", rt.DropWorkspace("test"))
	states.set("test", true, nil)

	order := h.order(time.Now().UTC().Add(time.Hour))
	claimed, err := storetest.ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{SessionID: "lease", ClientToken: "lease-token", ClaimantID: core.TaskRunClaimantID("usr-run"), OwnerUserID: "usr-run", Lease: time.Millisecond, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	settles(t, "the lease does not end", func() bool { return time.Now().After(claimed.LeaseExpiresAt) })
	stored := func() core.WorkOrder {
		t.Helper()
		orders, err := st.ListTaskWorkOrdersStored(ctx, order.TaskID)
		if err != nil || len(orders) != 1 {
			t.Fatalf("stored orders=%d err=%v", len(orders), err)
		}
		return orders[0]
	}
	history := func() []core.Event {
		t.Helper()
		events, err := st.ListEvents(ctx, order.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	before := history()
	for len(sweeps) > 0 {
		<-sweeps
	}
	// A clock wake for every workspace reaches the live one only.
	st.Changes().Publish(changes.Notice{Kind: changes.Deadline, At: time.Now().UTC()})
	swept("the live sweep", "live")
	// A server that has not dropped the workspace yet refuses the pass by the
	// stored state and arms no timer.
	for len(states.asked) > 0 {
		<-states.asked
	}
	if err := rt.EnsureWorkspace("test"); err != nil {
		t.Fatal(err)
	}
	for arrives(t, "the refused clock pass", states.asked) != "test" {
	}
	arrives(t, "the end of the second drop", rt.DropWorkspace("test"))
	if _, armed := rt.AlarmTarget("test"); armed {
		t.Fatal("an archived workspace keeps a timer")
	}
	if got := stored(); got.State != core.WorkOrderClaimed || !reflect.DeepEqual(history(), before) {
		t.Fatalf("during the archive the order is %s with %d events, want it claimed with %d", got.State, len(history()), len(before))
	}
	for len(sweeps) > 0 {
		if workspace := <-sweeps; workspace == "test" {
			t.Fatal("the review sweep ran during the archive")
		}
	}

	states.set("test", false, nil)
	if err := rt.EnsureWorkspace("test"); err != nil {
		t.Fatal(err)
	}
	// The order clock is the pass before the sweep, so its result is stored.
	swept("the sweep after the restore", "test")
	if got := stored(); got.State != core.WorkOrderQueued {
		t.Fatalf("after the restore the stored expired claim is still %s, want queued", got.State)
	}
	if got := h.state(order.ID); !got.Claimable {
		t.Fatalf("after the restore the order is not claimable: %+v", got)
	}
	added := func() (kinds []string) {
		for _, event := range history()[len(before):] {
			if strings.HasPrefix(event.Kind, "work_order.") {
				kinds = append(kinds, event.Kind)
			}
		}
		return kinds
	}
	first := added()
	st.Changes().Publish(changes.Notice{Workspace: "test", Kind: changes.Deadline, At: time.Now().UTC()})
	swept("one more sweep", "test")
	expired := slices.DeleteFunc(slices.Clone(first), func(kind string) bool { return kind != "work_order.expired" })
	if len(expired) != 1 || !slices.Equal(added(), first) {
		t.Fatalf("events after the restore=%v and after one more pass=%v, want one expiry and no more", first, added())
	}
}

// Repeated archives and restores leave one timed worker, whose timer comes
// from the stored delivery and approval times, and none during an archive.
func TestArchiveFallbackCycles(t *testing.T) {
	f := newFallbackFixture(t)
	type step struct {
		workspace string
		fallbackStep
	}
	steps := make(chan step, 1024)
	f.fallback.Stepped = func(workspace, event string, armed bool, due time.Time) {
		steps <- step{workspace, fallbackStep{event, armed, due}}
	}
	await := func(workspace, event string) fallbackStep {
		t.Helper()
		for {
			if s := arrives(t, workspace+" "+event, steps); s.workspace == workspace && s.event == event {
				return s.fallbackStep
			}
		}
	}
	states := newArchiveStates()
	f.fallback.Open = states.open
	f.deliveredAt(f.start.Add(-time.Hour))
	f.approveTask("approved", false, f.start.Add(-2*time.Hour), f.start)
	timers := func() (active int) {
		f.clock.mu.Lock()
		defer f.clock.mu.Unlock()
		for _, timer := range f.clock.timers {
			if !timer.stopped && !timer.fired {
				active++
			}
		}
		return active
	}
	workers := func() int {
		f.fallback.mu.Lock()
		defer f.fallback.mu.Unlock()
		return len(f.fallback.workers)
	}
	// reads counts the GitHub reads of "test". hold keeps one open until answer
	// closes. The fixture counts the reads of "live".
	var reads atomic.Int32
	var hold atomic.Bool
	reading, answer := make(chan context.Context, 1), make(chan struct{})
	view := f.fallback.Dispatcher.ViewPullRequest
	f.fallback.Dispatcher.ViewPullRequest = func(ctx context.Context, repository, branch string) (githubtrigger.PullRequest, error) {
		if workspace, _ := store.WorkspaceFromContext(ctx); workspace != "test" {
			return view(ctx, repository, branch)
		}
		reads.Add(1)
		if !hold.Load() {
			return githubtrigger.PullRequest{}, githubtrigger.ErrPullRequestNotFound
		}
		reading <- ctx
		<-answer
		return githubtrigger.PullRequest{}, ctx.Err()
	}
	f.fallback.Manage(f.ctx)
	if got := openSubscriptions(f.hub); got != 0 || workers() != 0 {
		t.Fatalf("a managed fallback starts with %d subscriptions and %d workers, want none", got, workers())
	}
	f.fallback.Add("live")
	await("live", "start")
	liveSubscriptions, liveTimers := openSubscriptions(f.hub), timers()
	for cycle := range 20 {
		f.fallback.Add("test")
		f.fallback.Add("test")
		if s := await("test", "start"); !s.armed || !s.due.Equal(f.start.Add(GitHubSilenceWindow)) {
			t.Fatalf("cycle %d: start=%+v, want armed from the stored approval time", cycle, s)
		}
		if got := openSubscriptions(f.hub); got != liveSubscriptions+2 || workers() != 2 || timers() != liveTimers+1 {
			t.Fatalf("cycle %d: subscriptions=%d workers=%d timers=%d, want %d, 2, and %d", cycle, got, workers(), timers(), liveSubscriptions+2, liveTimers+1)
		}
		done := f.fallback.Drop("test")
		select {
		case <-done:
		case <-time.After(archiveLimit):
			t.Fatalf("cycle %d: the worker failed to exit", cycle)
		}
		if got := openSubscriptions(f.hub); got != liveSubscriptions || workers() != 1 || timers() != liveTimers {
			t.Fatalf("cycle %d after the archive: subscriptions=%d workers=%d timers=%d, want %d, 1, and %d", cycle, got, workers(), timers(), liveSubscriptions, liveTimers)
		}
		// A fresh wake has no reader left in the archived workspace.
		f.fallback.WebhookDelivered("test")
		f.hub.Publish(changes.Notice{Kind: changes.Workspace})
		await("live", "settings")
	}
	arrives(t, "a drop of a missing worker", f.fallback.Drop("test"))
	if len(steps) != 0 {
		t.Fatalf("an old worker still answers: %+v", <-steps)
	}
	if reads.Load() != 0 {
		t.Fatalf("%d GitHub reads during the cycles, want none", reads.Load())
	}

	// A fire asks the stored state first. The archived workspace reads nothing
	// and arms no timer, and an unreadable state is asked again a minute later.
	f.fallback.Add("test")
	await("test", "start")
	states.set("test", false, errors.New("state unavailable"))
	f.clock.Advance(GitHubSilenceWindow)
	if s := await("test", "fire"); !s.armed || !s.due.Equal(f.clock.Now().Add(GitHubFallbackInterval)) || reads.Load() != 0 {
		t.Fatalf("fire with an unreadable state=%+v reads=%d, want another fire in a minute and no read", s, reads.Load())
	}
	states.set("test", true, nil)
	f.clock.Advance(GitHubFallbackInterval)
	if s := await("test", "fire"); s.armed || reads.Load() != 0 {
		t.Fatalf("fire of an archived workspace=%+v reads=%d, want no timer and no read", s, reads.Load())
	}
	settles(t, "the live workspace made no GitHub read either", func() bool { return f.reads.Load() > 0 })
	arrives(t, "the end of the worker", f.fallback.Drop("test"))
	states.set("test", false, nil)

	// A read that GitHub already has finishes, and the drop waits for it.
	hold.Store(true)
	f.fallback.Add("test")
	if s := await("test", "start"); !s.armed || !f.fallback.SilenceActive("test") {
		t.Fatalf("start after the silence window=%+v, want the running silence fallback", s)
	}
	f.clock.Advance(GitHubFallbackInterval)
	read := arrives(t, "the timed read", reading)
	done := f.fallback.Drop("test")
	arrives(t, "the cancel of the read", read.Done())
	select {
	case <-done:
		t.Fatal("the drop reported its end during a read")
	default:
	}
	if f.fallback.SilenceActive("test") {
		t.Fatal("a dropped workspace still reports its silence fallback")
	}
	close(answer)
	arrives(t, "the end of the worker", done)
	f.cancel()
	f.fallback.Wait()
	if got := openSubscriptions(f.hub); got != 0 || timers() != 0 {
		t.Fatalf("after the shutdown %d subscriptions and %d timers, want none", got, timers())
	}
}

// No email leaves for an archived workspace, whether it is the sender or only
// shown in a digest that was written before. The check is the last step before
// the send. Mail that waited unclaimed is sent after the restore.
func TestArchiveEmail(t *testing.T) {
	type attempt struct {
		sender *fakeSender
		logs   *logCapture
		states *archiveStates
		d      *Dispatcher
	}
	prepare := func() *attempt {
		a := &attempt{sender: &fakeSender{}, logs: &logCapture{}, states: newArchiveStates()}
		a.d = &Dispatcher{MailSender: a.sender, emailLogf: a.logs.logf, WorkspaceOpen: a.states.open}
		return a
	}
	work := func(t *testing.T, a *attempt, args queue.EmailSendArgs) error {
		t.Helper()
		encoded, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return (&emailSendWorker{dispatcher: a.d}).Work(t.Context(), queue.Job{WorkspaceID: "ws", ID: "job", Kind: args.Kind(), Attempt: 1, MaxAttempts: queue.EmailSendMaxAttempts, Args: encoded})
	}
	immediate := emailArgs()
	mixed := emailArgs()
	mixed.RecipientUserID, mixed.RecipientWorkspaceIDs = secretRecipient, []string{"ws", "hidden"}
	for _, c := range []struct {
		name, archived string
		args           queue.EmailSendArgs
		// during runs in the recipient check and returns its answer.
		during func(*attempt) bool
	}{
		{name: "userless immediate", archived: "ws", args: immediate},
		{name: "mixed digest", archived: "hidden", args: mixed},
		{name: "archive after the recipient check", archived: "hidden", args: mixed, during: func(a *attempt) bool {
			a.states.set("hidden", true, nil)
			return true
		}},
		{name: "refused recipient", archived: "hidden", args: mixed, during: func(a *attempt) bool {
			a.states.set("hidden", true, nil)
			return false
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := prepare()
			if err := work(t, a, c.args); err != nil || len(a.sender.sent()) != 1 || len(a.logs.all()) != 0 {
				t.Fatalf("live: err=%v sends=%d lines=%v, want one send", err, len(a.sender.sent()), a.logs.all())
			}
			if c.during == nil {
				a.states.set(c.archived, true, nil)
			} else {
				a.d.CheckEmailRecipient = func(context.Context, string, []string) (bool, error) { return c.during(a), nil }
			}
			if err := work(t, a, c.args); err != nil {
				t.Fatalf("archived: err=%v, want the job complete", err)
			}
			if got := len(a.sender.sent()); got != 1 {
				t.Fatalf("the provider got an email of the archived workspace: %d sends, want 1", got)
			}
			lines := a.logs.all()
			if len(lines) != 1 || !strings.Contains(lines[0], "every other entry of a digest is lost") || !strings.Contains(lines[0], "archived_workspace="+c.archived+" ") {
				t.Fatalf("lines=%v, want one that names the archived workspace and the loss", lines)
			}
			for _, secret := range []string{secretAddress, secretSubject, secretText, secretHTML, secretKey} {
				if strings.Contains(lines[0], secret) {
					t.Fatalf("the line holds email content: %s", lines[0])
				}
			}
		})
	}
	t.Run("unreadable state", func(t *testing.T) {
		a := prepare()
		a.states.set("ws", false, errors.New(secretProvider))
		if err := work(t, a, immediate); !errors.Is(err, errWorkspaceStateRead) || strings.Contains(err.Error(), secretProvider) || len(a.sender.sent()) != 0 {
			t.Fatalf("err=%v sends=%d, want the safe retry error and no send", err, len(a.sender.sent()))
		}
		a.states.set("ws", false, nil)
		if err := work(t, a, immediate); err != nil || len(a.sender.sent()) != 1 {
			t.Fatalf("next attempt: err=%v sends=%d, want one send", err, len(a.sender.sent()))
		}
	})
	t.Run("restore", func(t *testing.T) {
		a := prepare()
		log := logqueue.Notify(memlog.New(), changes.NewHub())
		rt := logqueue.NewRuntime(log, logqueue.Options{Workspaces: []string{"ws"}, WorkerID: "test", Admit: a.states.open})
		for _, registration := range a.d.Registrations(&ShutdownMarker{}) {
			if registration.Kind == immediate.Kind() {
				rt.Register(registration)
			}
		}
		if err := rt.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, cancel := context.WithTimeout(context.Background(), archiveLimit)
			defer cancel()
			_ = rt.StopAndCancel(stop)
		})
		arrives(t, "the end of the drop", rt.DropWorkspace("ws"))
		a.states.set("ws", true, nil)
		if inserted, err := logqueue.Enqueue(t.Context(), log, "ws", immediate.Kind(), immediate.UniqueKey(), immediate, queue.EmailSendMaxAttempts, time.Now().UTC()); err != nil || !inserted {
			t.Fatalf("enqueue: inserted=%t err=%v", inserted, err)
		}
		job := func() logqueue.Job {
			t.Helper()
			job, err := logqueue.Load(t.Context(), log, "ws", logqueue.StreamFor(immediate.Kind(), immediate.UniqueKey()))
			if err != nil {
				t.Fatal(err)
			}
			return job
		}
		if got := job(); got.State != logqueue.StateAvailable || got.Attempt != 0 || len(a.sender.sent()) != 0 {
			t.Fatalf("during the archive the job is %s after %d attempts with %d sends, want it waiting", got.State, got.Attempt, len(a.sender.sent()))
		}
		a.states.set("ws", false, nil)
		if err := rt.EnsureWorkspace("ws"); err != nil {
			t.Fatal(err)
		}
		settles(t, "the waiting email is not sent after the restore", func() bool { return job().State == logqueue.StateCompleted })
		if got := job(); got.Attempt != 1 || len(a.sender.sent()) != 1 {
			t.Fatalf("after the restore %d attempts and %d sends, want one of each", got.Attempt, len(a.sender.sent()))
		}
	})
}
