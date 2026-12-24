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
	mu     sync.Mutex
	stored map[string]store.WorkspaceRunState
	errs   map[string]error
	asked  chan string
	// statement, when set, runs before each read, with the workspaces that the
	// read names. An archive that it makes commits before the read's snapshot.
	statement func(ids []string)
}

func newArchiveStates() *archiveStates {
	return &archiveStates{stored: map[string]store.WorkspaceRunState{}, errs: map[string]error{}, asked: make(chan string, 1024)}
}

// set archives or restores the workspace. A restore raises its count.
func (a *archiveStates) set(workspace string, archived bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.stored[workspace]
	if state.Archived && !archived {
		state.Restores++
	}
	state.Archived = archived
	a.stored[workspace], a.errs[workspace] = state, err
}

func (a *archiveStates) cycle(workspace string) {
	a.set(workspace, true, nil)
	a.set(workspace, false, nil)
}

func (a *archiveStates) WorkspaceRunStates(_ context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	if a.statement != nil {
		a.statement(ids)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	states := map[string]store.WorkspaceRunState{}
	for _, id := range ids {
		a.asked <- id
		if a.errs[id] != nil {
			return nil, a.errs[id]
		}
		states[id] = a.stored[id]
	}
	return states, nil
}

func (a *archiveStates) WorkspaceArchived(ctx context.Context, workspace string) (bool, error) {
	states, err := a.WorkspaceRunStates(ctx, workspace)
	return states[workspace].Archived, err
}

func (a *archiveStates) open(ctx context.Context, workspace string) (bool, error) {
	return store.WorkspaceOpen(ctx, a, workspace)
}

func (a *archiveStates) accept(ctx context.Context, workspace string) (context.Context, bool, error) {
	run, open, err := store.AcceptWorkspaceRun(ctx, a, workspace)
	return store.WithWorkspaceRun(ctx, run), open, err
}

func (a *archiveStates) archivedOf(ctx context.Context, ids ...string) (string, error) {
	return store.ArchivedWorkspaceOf(ctx, a, ids...)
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
	f.fallback.Accept = states.accept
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
	release := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(release)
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
	release()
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
		a.d = &Dispatcher{MailSender: a.sender, emailLogf: a.logs.logf, WorkspaceOpen: a.states.open, ArchivedWorkspaceOf: a.states.archivedOf}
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
		// The state of a workspace that is only shown decides in the same way.
		a.states.set("hidden", false, errors.New(secretProvider))
		if err := work(t, a, mixed); !errors.Is(err, errWorkspaceStateRead) || len(a.sender.sent()) != 1 || len(a.logs.all()) != 0 {
			t.Fatalf("shown workspace: err=%v sends=%d lines=%v, want the retry error and no send", err, len(a.sender.sent()), a.logs.all())
		}
	})
	// One read answers for every workspace that the email shows. With a read
	// for each of them, the archive of one can commit after its own read and
	// before the next, and the email still leaves.
	t.Run("one read", func(t *testing.T) {
		three := emailArgs()
		three.RecipientUserID, three.RecipientWorkspaceIDs = secretRecipient, []string{"first", "second"}
		// The workspace is archived before the read that at counts. From the
		// second read on, it is the one that a read of its own had just passed.
		for _, want := range []struct {
			at           int
			archived     string
			sends, lines int
		}{{2, "ws", 1, 0}, {3, "first", 1, 0}, {1, "first", 0, 1}} {
			at := want.at
			a := prepare()
			reading, proceed := make(chan []string), make(chan struct{})
			reads := 0
			a.states.statement = func(ids []string) {
				if reads++; reads == at {
					reading <- ids
					<-proceed
				}
			}
			done := make(chan error, 1)
			go func() { done <- work(t, a, three) }()
			var err error
			select {
			case <-reading:
				a.states.set(want.archived, true, nil)
				proceed <- struct{}{}
				err = arrives(t, "the end of the job", done)
			case err = <-done:
			case <-time.After(archiveLimit):
				t.Fatal("the job neither reads nor ends")
			}
			if err != nil {
				t.Fatalf("archive before read %d: err=%v, want the job complete", at, err)
			}
			archived := a.states.stored[want.archived].Archived
			if sends := len(a.sender.sent()); archived && sends != 0 {
				t.Fatalf("archive before read %d: an email that shows the archived workspace left", at)
			} else if sends != want.sends || len(a.logs.all()) != want.lines {
				t.Fatalf("archive before read %d: sends=%d lines=%v, want %d and %d", at, sends, a.logs.all(), want.sends, want.lines)
			}
			if reads != 1 || len(a.states.asked) != 3 {
				t.Fatalf("%d reads of %d workspaces before the send, want one read of all three", reads, len(a.states.asked))
			}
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

// The issue intake asks the stored state before each GitHub request and before
// it takes in each issue, although one token serves the whole pass. An archive
// ends the pass there, also when a restore follows at once.
func TestArchiveIssuePass(t *testing.T) {
	repos := []config.Repo{{Name: "alias-star", GitHub: "acme/star"}, {Name: "alias-rocket", GitHub: "acme/rocket"}}
	star, rocket := "github:acme/star#3", "github:acme/rocket#1"
	token, listed := []string{appAccessMint}, []string{appAccessMint, appAccessList}
	starRead := append(slices.Clone(listed), intakeStarIssues)
	bothRead := append(slices.Clone(starRead), intakeRocketIssues)
	// The entry at n is what the pass did before its check n+1.
	stops := []struct {
		before          string
		requests, tasks []string
	}{
		{"the token", nil, nil},
		{"the repository list", token, nil},
		{"the issues of the first repository", listed, nil},
		{"its issue", starRead, nil},
		{"the second repository", starRead, []string{star}},
		{"the issues of the second repository", starRead, []string{star}},
		{"its issue", bothRead, []string{star}},
		{"nothing", bothRead, []string{rocket, star}},
	}
	for _, restored := range []bool{false, true} {
		for at, want := range stops {
			f := newIntakeAccess(t, repos...)
			states := newArchiveStates()
			f.d.WorkspaceOpen = states.open
			ctx, open, err := states.accept(WithBackgroundWork(f.ctx), "acme-space")
			if err != nil || !open {
				t.Fatalf("the pass is not accepted: open=%t err=%v", open, err)
			}
			checks := 0
			states.statement = func([]string) {
				if checks++; checks == at+1 {
					states.set("acme-space", true, nil)
					if restored {
						states.set("acme-space", false, nil)
					}
				}
			}
			f.d.PollOnce(ctx)
			if requests, tasks := f.take(), f.sources(t); !slices.Equal(requests, want.requests) || !slices.Equal(tasks, want.tasks) || len(f.moved) != len(want.tasks) {
				t.Fatalf("archive before %s, restored=%t: requests=%q tasks=%q moved=%q, want %q and %q", want.before, restored, requests, tasks, f.moved, want.requests, want.tasks)
			}
		}
	}

	// The label move is a GitHub act of its own, for a poll and for a delivery.
	// An unreadable state refuses it too, and other work is not asked.
	g, d, ctx := newAppAccess(t, store.NewMemory(), "acme-space", repos...)
	states := newArchiveStates()
	d.WorkspaceOpen = states.open
	forge := func(ctx context.Context) context.Context {
		return githubtrigger.WithCredential(ctx, appAccessToken, "test")
	}
	accepted, _, _ := states.accept(WithBackgroundWork(ctx), "acme-space")
	if err := d.MarkIssueDispatched(forge(accepted), "acme/star", 3, "task"); err != nil || len(g.take()) == 0 {
		t.Fatalf("live: err=%v, want the labels moved", err)
	}
	states.set("acme-space", false, errors.New("state unavailable"))
	if err := d.MarkIssueDispatched(forge(accepted), "acme/star", 3, "task"); !errors.Is(err, errWorkspaceStateRead) || len(g.take()) != 0 {
		t.Fatalf("unreadable: err=%v, want the read error and no request", err)
	}
	states.cycle("acme-space")
	if err := d.MarkIssueDispatched(forge(accepted), "acme/star", 3, "task"); !errors.Is(err, errWorkspaceStopped) || len(g.take()) != 0 {
		t.Fatalf("after an archive and a restore: err=%v, want errWorkspaceStopped and no request", err)
	}
	states.set("acme-space", true, nil)
	if err := d.MarkIssueDispatched(forge(ctx), "acme/star", 3, "task"); err != nil || len(g.take()) == 0 {
		t.Fatalf("a job that already runs: err=%v, want the labels moved", err)
	}
}

// One fire makes several GitHub calls. Those after an archive are refused, also
// when the restore came before them, and the next fire works again.
func TestArchiveFallbackCalls(t *testing.T) {
	f := newFallbackFixture(t)
	states := newArchiveStates()
	f.fallback.Accept = states.accept
	f.monitor.Store(true)
	f.approveTask("approved", false, f.start, f.start)
	var during func()
	f.fallback.Dispatcher.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		if during != nil {
			during()
		}
		return githubtrigger.PullRequest{}, githubtrigger.ErrPullRequestNotFound
	}
	polls := make(chan bool, 16)
	f.fallback.PollMonitor = func(ctx context.Context, workspace string) error {
		open, err := states.open(ctx, workspace)
		polls <- open
		return err
	}
	f.fallback.Manage(f.ctx)
	f.fallback.Add("test")
	f.await("start")
	if !arrives(t, "the first monitor poll", polls) {
		t.Fatal("the first monitor poll is refused in a live workspace")
	}
	for _, c := range []struct {
		name   string
		during func()
		want   bool
	}{
		{"live", nil, true},
		{"archive and restore during the pull request read", func() { states.cycle("test") }, false},
		{"the fire after the restore", nil, true},
	} {
		during = c.during
		f.clock.Advance(GitHubFallbackInterval)
		f.await("fire")
		if got := arrives(t, c.name+": the monitor poll", polls); got != c.want {
			t.Fatalf("%s: the monitor poll may ask GitHub=%t, want %t", c.name, got, c.want)
		}
	}
}

// An archive between two GitHub calls of one piece of background work, or an
// unreadable state there, is no answer of GitHub. The task keeps its events and
// its due check-status deadline as they were, so nothing holds its merge after
// the restore, and the next run reads GitHub again.
func TestArchiveRefusedRead(t *testing.T) {
	stop, cycle, unread := "archive", "archive and restore", "unreadable state"
	for name, run := range map[string]func(context.Context, *Dispatcher, *archiveStates) error{
		"order clock": func(ctx context.Context, d *Dispatcher, _ *archiveStates) error {
			return (&orderClockWorker{dispatcher: d}).Work(ctx, orderClockJob())
		},
		"checks delivery": func(ctx context.Context, d *Dispatcher, _ *archiveStates) error {
			return RunBackgroundWork(ctx, func(ctx context.Context) error {
				return d.ApplyChecksDelivery(ctx, "acme/app", "head", []string{"conveyor/merge-task"})
			})
		},
		"start-up check": func(ctx context.Context, d *Dispatcher, states *archiveStates) error {
			checks := &StartupChecks{Dispatcher: d, Logf: t.Logf, Open: states.open}
			return checks.attempt(ctx, "test", startupPass{StartupMergeReadinessPass, d.ReconcileMergeReadiness}, 1, 0)
		},
		"timed fire": func(ctx context.Context, d *Dispatcher, _ *archiveStates) error {
			f := &GitHubFallback{Dispatcher: d, Logf: t.Logf, Now: func() time.Time { return d.checkClock() }}
			st := &fallbackState{waiting: true, since: map[string]waitingSince{}}
			defer st.disarm()
			f.fire(ctx, "test", st)
			if !st.waiting || !st.armed {
				t.Errorf("after a fire waiting=%t armed=%t, want the task to wait for the next fire", st.waiting, st.armed)
			}
			return nil
		},
	} {
		for _, change := range []string{"", stop, cycle, unread} {
			ctx, st, task, d := approvedMergeFixture(t, "acme/app")
			if err := st.BindTaskApproval(ctx, task.ID, "head"); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			d.Now = func() time.Time { return now }
			due := now.Add(-time.Minute)
			if _, err := st.RecordCheckStatusDeadline(ctx, task.ID, "head", due, core.Event{TaskID: task.ID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": "head", "reason": "pending"})}); err != nil {
				t.Fatal(err)
			}
			states := newArchiveStates()
			d.WorkspaceOpen = states.open
			ctx, open, err := states.accept(ctx, "test")
			if err != nil || !open {
				t.Fatalf("the work is not accepted: open=%t err=%v", open, err)
			}
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", BaseSHA: "base", HeadSHA: "head", HeadRef: task.Branch}, nil
			}
			reads := 0
			d.ReadCommitChecks = func(ctx context.Context, _, _ string) (githubtrigger.CheckStatus, error) {
				// The change comes after every earlier check of the work and
				// before the check of this call.
				switch change {
				case stop:
					states.set("test", true, nil)
				case cycle:
					states.cycle("test")
				case unread:
					states.set("test", false, errors.New("state unavailable"))
				}
				if err := d.requireBackgroundOpen(ctx); err != nil {
					return githubtrigger.CheckStatus{}, err
				}
				reads++
				return githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "deploy", State: githubtrigger.CheckFailed}}}, nil
			}
			history := func() []core.Event {
				t.Helper()
				events, err := st.ListEvents(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				return events
			}
			before := history()
			err = run(WithBackgroundWork(ctx), d, states)
			if change == "" {
				if err != nil || reads != 1 || len(history()) == len(before) {
					t.Fatalf("%s, live: err=%v reads=%d new events=%d, want one read and its record", name, err, reads, len(history())-len(before))
				}
				continue
			}
			current, taskErr := st.GetTask(ctx, task.ID)
			if taskErr != nil {
				t.Fatal(taskErr)
			}
			if after := history(); reads != 0 || !reflect.DeepEqual(after, before) || current.CheckStatusDeadline == nil {
				t.Fatalf("%s, %s: reads=%d deadline=%v events=%+v, want the task untouched by the refused read", name, change, reads, current.CheckStatusDeadline, after[len(before):])
			}
			if retried := errors.Is(err, errWorkspaceStateRead); retried != (change == unread && name != "timed fire") || err != nil && !retried {
				t.Fatalf("%s, %s: err=%v, want the read error only for an unreadable state", name, change, err)
			}
		}
	}
}

// A start-up read that an unreadable state refuses never reached GitHub, so the
// retry makes it. Both start-up passes share one record of the tasks they read,
// so the task is read once and not twice.
func TestArchiveStartupRetry(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "head"); err != nil {
		t.Fatal(err)
	}
	states := newArchiveStates()
	d.WorkspaceOpen = states.open
	// The state becomes unreadable at the first pull request read, after every
	// earlier check, and readable again when a pass waits for its retry.
	var refused, views atomic.Int32
	d.ViewPullRequest = func(ctx context.Context, _, _ string) (githubtrigger.PullRequest, error) {
		if refused.CompareAndSwap(0, 1) {
			states.set("test", false, errors.New("state unavailable"))
		}
		if err := d.requireBackgroundOpen(ctx); err != nil {
			return githubtrigger.PullRequest{}, err
		}
		views.Add(1)
		return githubtrigger.PullRequest{}, githubtrigger.ErrPullRequestNotFound
	}
	checks := &StartupChecks{Dispatcher: d, Logf: t.Logf, Open: states.open, Sleep: func(context.Context, time.Duration) error {
		states.set("test", false, nil)
		return nil
	}}
	checks.RunGitHub(ctx, []string{"test"})
	checks.Wait()
	if refused.Load() != 1 || views.Load() != 1 {
		t.Fatalf("refused=%d reads=%d, want one refused read and then one that reaches GitHub", refused.Load(), views.Load())
	}
}
