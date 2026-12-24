package logqueue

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
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

const dropLimit = 10 * time.Second

// receive returns the next value of c, and fails when none comes.
func receive[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case value := <-c:
		return value
	case <-time.After(dropLimit):
		t.Fatalf("%s did not happen", what)
		panic("unreachable")
	}
}

// reach yields until cond holds, and fails with what when it never does.
func reach(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(dropLimit); !cond(); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// loopsIn counts the goroutines that are inside the named runtime method.
func loopsIn(methods ...string) int {
	count := 0
	for _, stack := range goroutineStacks() {
		if slices.ContainsFunc(methods, func(method string) bool { return strings.Contains(stack, method+"(") }) {
			count++
		}
	}
	return count
}

// loopsBlockedIn counts the goroutines that wait in a select of the named
// runtime method itself. One that only passes through it does not count.
func loopsBlockedIn(method string) int {
	count := 0
	for _, stack := range goroutineStacks() {
		if state, frames, _ := strings.Cut(stack, "\n"); strings.Contains(state, "[select") {
			if frame, _, _ := strings.Cut(frames, "\n"); strings.Contains(frame, method+"(") {
				count++
			}
		}
	}
	return count
}

func goroutineStacks() []string {
	buffer := make([]byte, 1<<20)
	for {
		if n := runtime.Stack(buffer, true); n < len(buffer) {
			buffer = buffer[:n]
			break
		}
		buffer = make([]byte, 2*len(buffer))
	}
	return strings.Split(string(buffer), "\n\n")
}

// subscriptions counts the open subscriptions of a hub.
func subscriptions(hub *changes.Hub) int {
	fields := reflect.ValueOf(hub).Elem()
	mu := (*sync.Mutex)(fields.FieldByName("mu").Addr().UnsafePointer())
	mu.Lock()
	defer mu.Unlock()
	return fields.FieldByName("subs").Len()
}

// dropLog records the claims, outcomes, and index loads of every workspace in
// their order. gate, when set, holds an append until it returns.
type dropLog struct {
	*NotifyingLog
	mu    sync.Mutex
	trace []string
	gate  func(workspace, kind string)
	fail  func(kind string) error
}

func (l *dropLog) note(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trace = append(l.trace, fmt.Sprintf(format, args...))
}

func (l *dropLog) traced(prefix string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.trace {
		if strings.HasPrefix(line, prefix) {
			out = append(out, strings.TrimPrefix(line, prefix))
		}
	}
	return out
}

func (l *dropLog) Append(ctx context.Context, workspace string, stream eventlog.StreamID, expected eventlog.Version, events []eventlog.NewEvent) (eventlog.Version, error) {
	kind := strings.TrimPrefix(events[0].Kind, "job.")
	// A database refuses a write under a cancelled context. The in-memory log
	// does not, so this wrapper does.
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if l.gate != nil {
		l.gate(workspace, kind)
	}
	if l.fail != nil {
		if err := l.fail(kind); err != nil {
			return 0, err
		}
	}
	head, err := l.NotifyingLog.Append(ctx, workspace, stream, expected, events)
	if err == nil {
		l.note("%s %s", workspace, kind)
	}
	return head, err
}

func (l *dropLog) UnfinishedJobs(ctx context.Context, workspace string) (eventlog.Position, []jobindex.Row, error) {
	l.note("%s load", workspace)
	return l.NotifyingLog.UnfinishedJobs(ctx, workspace)
}

// dropRun is a started runtime with the workspaces "ws" and "live". Each demo
// job of "ws" enters its handler, reports its key, and waits for release.
type dropRun struct {
	log     *dropLog
	rt      *Runtime
	entered chan string
	release chan error
	live    chan string
	other   chan string
	ending  chan struct{}
	overlap atomic.Int32
	most    atomic.Int32
}

func newDropRun(t *testing.T, opts Options, prepare func(*dropRun)) *dropRun {
	t.Helper()
	r := &dropRun{log: &dropLog{NotifyingLog: notifyingLog()}, entered: make(chan string, 8), release: make(chan error, 8), live: make(chan string, 8), other: make(chan string, 8), ending: make(chan struct{})}
	opts.Workspaces, opts.WorkerID = []string{"ws", "live"}, "replica"
	r.rt = NewRuntime(r.log, opts)
	r.rt.Register(queue.Registration{Kind: "demo", RetryDelay: func(int) time.Duration { return time.Nanosecond }, Handle: func(_ context.Context, job queue.Job) error {
		key := strings.TrimPrefix(job.ID[:strings.LastIndex(job.ID, "@")], "job/demo:")
		if job.WorkspaceID == "live" {
			r.live <- key
			return nil
		}
		now := r.overlap.Add(1)
		defer r.overlap.Add(-1)
		for most := r.most.Load(); now > most && !r.most.CompareAndSwap(most, now); most = r.most.Load() {
		}
		r.entered <- key
		select {
		case err := <-r.release:
			return err
		case <-r.ending:
			return nil
		}
	}})
	r.rt.Register(queue.Registration{Kind: "other", Handle: func(_ context.Context, job queue.Job) error {
		r.other <- job.WorkspaceID
		return nil
	}})
	if prepare != nil {
		prepare(r)
	}
	if err := r.rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	stopRuntimes(t, r.rt)
	// A case that failed can leave a job held. It ends before the runtime stops.
	t.Cleanup(func() { close(r.ending) })
	// Each workspace has a poll loop and an alarm, with one subscription each,
	// and one worker for each of the two kinds. The cases count them, so all
	// of them run before a case begins.
	reach(t, "the loops do not start", func() bool {
		return subscriptions(r.log.Changes()) == 4 && loopsIn("pollLoop", "alarmLoop", "workerLoop") == 8
	})
	return r
}

// await holds a write until the case releases it, or until the case ends.
func (r *dropRun) await(write <-chan struct{}) {
	select {
	case <-write:
	case <-r.ending:
	}
}

func (r *dropRun) enqueue(t *testing.T, workspace, kind, key string) {
	t.Helper()
	if inserted, err := Enqueue(context.Background(), r.log, workspace, kind, key, demoArgs{Key: key}, 3, time.Now().UTC()); err != nil || !inserted {
		t.Fatalf("enqueue %s: inserted=%t err=%v", key, inserted, err)
	}
}

func (r *dropRun) kinds(t *testing.T, key string) string {
	t.Helper()
	return streamKinds(t, r.log.NotifyingLog, StreamFor("demo", key))
}

func (r *dropRun) requireKinds(t *testing.T, phase, key, want string) {
	t.Helper()
	if got := r.kinds(t, key); got != want {
		t.Fatalf("%s: job %s has the events %s, want %s", phase, key, got, want)
	}
}

func (r *dropRun) requireRunning(t *testing.T, phase string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("%s: the drop reported its end while a job still ran", phase)
	default:
	}
}

// requireGone checks that nothing of "ws" is left, and that "live" still has
// its loops and its two subscriptions.
func (r *dropRun) requireGone(t *testing.T, phase string) {
	t.Helper()
	r.rt.mu.Lock()
	_, present := r.rt.spaces["ws"]
	retiring := len(r.rt.retiring)
	r.rt.mu.Unlock()
	if _, armed := r.rt.AlarmTarget("ws"); present || retiring != 0 || armed {
		t.Fatalf("%s: present=%t retiring=%d armed=%t, want nothing of the workspace", phase, present, retiring, armed)
	}
	if got := subscriptions(r.log.Changes()); got != 2 {
		t.Fatalf("%s: %d subscriptions, want the 2 of the live workspace", phase, got)
	}
	if got := loopsIn("pollLoop", "alarmLoop", "workerLoop", "awaitStart"); got != 4 {
		t.Fatalf("%s: %d loops, want the 4 of the live workspace", phase, got)
	}
}

// A dropped workspace finishes its running job and claims no other. The
// waiting job runs once after the workspace is added again.
func TestDropRunning(t *testing.T) {
	t.Run("handler", func(t *testing.T) {
		r := newDropRun(t, Options{}, nil)
		r.enqueue(t, "ws", "demo", "first")
		r.enqueue(t, "ws", "demo", "second")
		if key := receive(t, "the first job", r.entered); key != "first" {
			t.Fatalf("the first job is %s", key)
		}
		done := r.rt.DropWorkspace("ws")
		if again := r.rt.DropWorkspace("ws"); again != done {
			t.Fatal("a second drop waits for something else")
		}
		// The live workspace shows that the runtime still works.
		r.enqueue(t, "live", "demo", "control")
		receive(t, "the live job", r.live)
		r.requireRunning(t, "during the drain", done)
		r.release <- nil
		receive(t, "the end of the drop", done)
		r.requireKinds(t, "after the drop", "first", "enqueued,claimed,completed")
		r.requireKinds(t, "after the drop", "second", "enqueued")
		r.requireGone(t, "after the drop")
		// A new job raises a notice that nobody of the workspace reads.
		r.enqueue(t, "ws", "demo", "third")
		r.requireGone(t, "after a new notice")

		if err := r.rt.EnsureWorkspace("ws"); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"second", "third"} {
			if key := receive(t, "job "+want, r.entered); key != want {
				t.Fatalf("job %s runs, want %s", key, want)
			}
			r.release <- nil
		}
		receive(t, "the end of the second drop", r.drained(t, "third"))
		for _, key := range []string{"first", "second", "third"} {
			r.requireKinds(t, "after the restore", key, "enqueued,claimed,completed")
		}
		r.requireGone(t, "after the second drop")
	})
	// A claim that is being written when the drop comes counts as won. The
	// other kind's job was not admitted yet, so it stays queued.
	t.Run("claim", func(t *testing.T) {
		writing, write := make(chan struct{}), make(chan struct{})
		r := newDropRun(t, Options{}, func(r *dropRun) {
			r.log.gate = func(workspace, kind string) {
				if workspace == "ws" && kind == "claimed" {
					writing <- struct{}{}
					r.await(write)
				}
			}
		})
		r.enqueue(t, "ws", "demo", "first")
		receive(t, "the claim", writing)
		done := r.rt.DropWorkspace("ws")
		r.enqueue(t, "ws", "other", "waiting")
		r.requireRunning(t, "during the claim", done)
		close(write)
		receive(t, "the claimed job", r.entered)
		r.release <- nil
		receive(t, "the end of the drop", done)
		r.requireKinds(t, "after the drop", "first", "enqueued,claimed,completed")
		if got := streamKinds(t, r.log.NotifyingLog, StreamFor("other", "waiting")); got != "enqueued" {
			t.Fatalf("the other kind's job has the events %s, want it queued", got)
		}
		r.requireGone(t, "after the drop")
	})
	// The stored state refuses a claim before any drop arrives. The job stays
	// queued, and the worker tries it again when it is asked to.
	t.Run("refused claim", func(t *testing.T) {
		var state atomic.Int32 // 0 unreadable, 1 archived, 2 live
		asked := make(chan int32, 64)
		r := newDropRun(t, Options{Admit: func(_ context.Context, workspace string) (bool, error) {
			if workspace == "live" {
				return true, nil
			}
			now := state.Load()
			if now == 0 {
				return false, errors.New("state unavailable")
			}
			return now == 2, nil
		}, Logf: func(format string, _ ...any) {
			if strings.Contains(format, "claim check") {
				asked <- 0
			}
		}}, nil)
		r.enqueue(t, "ws", "demo", "first")
		receive(t, "the refused claim", asked)
		for next := int32(1); next <= 2; next++ {
			// The worker is parked again before the state changes.
			reach(t, "the refused worker does not wait", func() bool {
				r.rt.mu.Lock()
				defer r.rt.mu.Unlock()
				ws := r.rt.spaces["ws"]
				return ws.denied["demo"] && !ws.running["demo"]
			})
			r.requireKinds(t, "after a refusal", "first", "enqueued")
			state.Store(next)
			r.rt.RetryDenied()
		}
		receive(t, "the admitted job", r.entered)
		r.release <- nil
		receive(t, "the end of the drop", r.drained(t, "first"))
		r.requireKinds(t, "after the state became live", "first", "enqueued,claimed,completed")
	})
}

// drained drops "ws" once the job's outcome is recorded.
func (r *dropRun) drained(t *testing.T, key string) <-chan struct{} {
	t.Helper()
	reach(t, "job "+key+" records no completion", func() bool { return strings.HasSuffix(r.kinds(t, key), "completed") })
	return r.rt.DropWorkspace("ws")
}

// The handler that finishes during a drop records each outcome, after the
// loops that read the log have ended. What the outcome asks for next waits.
func TestDropOutcome(t *testing.T) {
	for _, c := range []struct {
		name          string
		during        func(*testing.T, *dropRun)
		result        error
		dropped, last string
		child         bool
	}{
		{name: "success", dropped: "enqueued,claimed,completed", last: "enqueued,claimed,completed"},
		{name: "child", during: func(t *testing.T, r *dropRun) { r.enqueue(t, "ws", "demo", "child") }, dropped: "enqueued,claimed,completed", last: "enqueued,claimed,completed", child: true},
		{name: "failure", result: errors.New("failed"), dropped: "enqueued,claimed,failed", last: "enqueued,claimed,failed,claimed,completed"},
		{name: "snooze", result: queue.Snooze(time.Nanosecond), dropped: "enqueued,claimed,snoozed", last: "enqueued,claimed,snoozed,claimed,completed"},
		{name: "rerun", during: func(t *testing.T, r *dropRun) {
			if inserted, err := EnqueueOrRerun(context.Background(), r.log, "ws", "demo", "job", demoArgs{Key: "job"}, 3, time.Now().UTC()); err != nil || inserted {
				t.Fatalf("rerun request: inserted=%t err=%v", inserted, err)
			}
		}, dropped: "enqueued,claimed,rerun_requested,snoozed", last: "enqueued,claimed,rerun_requested,snoozed,claimed,completed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDropRun(t, Options{}, nil)
			r.enqueue(t, "ws", "demo", "job")
			receive(t, "the job", r.entered)
			done := r.rt.DropWorkspace("ws")
			reach(t, "the loops that read the log do not end", func() bool { return subscriptions(r.log.Changes()) == 2 })
			if c.during != nil {
				c.during(t, r)
			}
			r.requireRunning(t, "before the outcome", done)
			r.release <- c.result
			receive(t, "the end of the drop", done)
			r.requireKinds(t, "missing final event after the tail ended", "job", c.dropped)
			if c.child {
				r.requireKinds(t, "during the archive", "child", "enqueued")
			}
			r.requireGone(t, "after the drop")
			if err := r.rt.EnsureWorkspace("ws"); err != nil {
				t.Fatal(err)
			}
			if c.child || c.last != c.dropped {
				receive(t, "the work that waited", r.entered)
				r.release <- nil
			}
			key := "job"
			if c.child {
				key = "child"
			}
			receive(t, "the end of the second drop", r.drained(t, key))
			r.requireKinds(t, "after the restore", "job", c.last)
			if c.child {
				r.requireKinds(t, "after the restore", "child", "enqueued,claimed,completed")
			}
		})
	}
}

// A workspace that is added again during its drop starts only after the last
// outcome of the old run is recorded, and repeated changes start it once.
func TestDropRestoreBarrier(t *testing.T) {
	writing, write := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	r := newDropRun(t, Options{}, func(r *dropRun) {
		r.log.gate = func(workspace, kind string) {
			if workspace == "ws" && kind == "completed" && held.CompareAndSwap(false, true) {
				writing <- struct{}{}
				r.await(write)
			}
		}
	})
	r.enqueue(t, "ws", "demo", "first")
	r.enqueue(t, "ws", "demo", "second")
	receive(t, "the first job", r.entered)
	r.rt.DropWorkspace("ws")
	r.release <- nil
	receive(t, "the outcome", writing)
	for range 3 {
		if err := r.rt.EnsureWorkspace("ws"); err != nil {
			t.Fatal(err)
		}
		r.rt.DropWorkspace("ws")
	}
	if err := r.rt.EnsureWorkspace("ws"); err != nil {
		t.Fatal(err)
	}
	// The new loops reach the wait itself: the poll loop, the alarm, and one
	// worker for each of the two kinds.
	reach(t, "the new loops do not wait for the old outcome", func() bool {
		if loads := len(r.log.traced("ws load")); loads != 1 {
			t.Fatalf("%d index loads before the blocked old outcome, want the 1 of the first run", loads)
		}
		return loopsBlockedIn("awaitStart") == 4
	})
	reach(t, "the wait holds more subscriptions than the 2 of the live workspace", func() bool { return subscriptions(r.log.Changes()) == 2 })
	close(write)
	if key := receive(t, "the second job", r.entered); key != "second" {
		t.Fatalf("job %s runs after the restart, want second", key)
	}
	r.release <- nil
	receive(t, "the end of the drop", r.drained(t, "second"))
	want := []string{"enqueued", "load", "claimed", "completed", "load", "claimed", "completed"}
	if got := slices.DeleteFunc(r.log.traced("ws "), func(line string) bool { return line == "enqueued" }); !slices.Equal(got, want[1:]) {
		t.Fatalf("trace = %v, want %v", got, want[1:])
	}
	if most := r.most.Load(); most != 1 {
		t.Fatalf("%d jobs of one kind ran together, want 1", most)
	}
	r.requireGone(t, "after the restart")
}

// A discard that the dropped run left unfinished moves to the next run with
// everything it knew. Its handler is not called again, whichever loop retries
// it, and a discard that another server finished is left alone.
func TestDropRescue(t *testing.T) {
	for _, c := range []struct {
		name, loop string
		moved      bool
	}{{"poll", "poll", false}, {"alarm", "alarm", false}, {"moved on", "poll", true}} {
		t.Run(c.name, func(t *testing.T) {
			log := &dropLog{NotifyingLog: notifyingLog()}
			var blocked atomic.Bool
			blocked.Store(true)
			refused := make(chan struct{}, 64)
			log.fail = func(kind string) error {
				if kind == "discarded" && blocked.Load() {
					refused <- struct{}{}
					return errors.New("log unavailable")
				}
				return nil
			}
			stream := stuckExhaustedJob(t, log.NotifyingLog, "k")
			clock := newDiscardClock(time.Now().UTC())
			var calls atomic.Int32
			rt := NewRuntime(log, Options{Workspaces: []string{"ws"}, RescueStuckAfter: time.Minute, WorkerID: "replica", Now: clock.Now})
			rt.Register(queue.Registration{Kind: "demo", Handle: func(context.Context, queue.Job) error { return nil },
				Discarded: func(context.Context, queue.Job, string) error { calls.Add(1); return nil }})
			if err := rt.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			stopRuntimes(t, rt)
			receive(t, "the refused discard", refused)
			receive(t, "the end of the drop", rt.DropWorkspace("ws"))
			rt.mu.Lock()
			carried, kept := rt.carried["ws"][stream]
			rt.mu.Unlock()
			if !kept || !carried.handled || calls.Load() != 1 {
				t.Fatalf("carried discard=%+v present=%t handler calls=%d, want a handled one after 1 call", carried, kept, calls.Load())
			}
			before := streamKinds(t, log, stream)
			blocked.Store(false)
			if c.moved {
				appendKind(t, log, "ws", stream, carried.job.Head, KindDiscarded, outcomePayload{Attempt: carried.job.Attempt, Error: "another server"})
			}

			// The new entry's own loops stay behind its barrier, so the case
			// chooses the one that retries.
			if _, err := rt.HoldWorkspace("ws"); err != nil {
				t.Fatal(err)
			}
			rt.mu.Lock()
			ws := rt.spaces["ws"]
			rt.mu.Unlock()
			rt.adoptDiscards(ws)
			if err := rt.catchUp(ws.ctx, ws); err != nil {
				t.Fatal(err)
			}
			rt.mu.Lock()
			adopted := ws.discards[stream]
			left := len(rt.carried)
			rt.mu.Unlock()
			if !c.moved {
				// The retry time moved too, so a restore does not hurry it.
				if err := rt.rescue(ws.ctx, ws); !errors.Is(err, errDiscardRetryWaiting) {
					t.Fatalf("a rescue before the carried retry time: err=%v, want it to wait", err)
				}
			}
			clock.Advance(loadRetryMax)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				if c.loop == "alarm" {
					rt.alarmLoop(ws)
				} else {
					rt.pollLoop(ws)
				}
			}()
			reach(t, "the carried discard is not settled", func() bool {
				rt.mu.Lock()
				defer rt.mu.Unlock()
				return len(ws.discards) == 0
			})
			receive(t, "the end of the second drop", rt.DropWorkspace("ws"))
			receive(t, "the end of the loop", finished)
			want := before + ",claimed,discarded"
			if c.moved {
				want = before + ",discarded"
			}
			if got := streamKinds(t, log, stream); got != want {
				t.Fatalf("events=%s, want %s", got, want)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("a second discard callback: the handler ran %d times, want 1", got)
			}
			if !reflect.DeepEqual(adopted, carried) || left != 0 {
				t.Fatalf("adopted discard=%+v with %d left, want %+v and none", adopted, left, carried)
			}
		})
	}
}

// Two jobs wait for their discard handlers when an archive commits during the
// first one. The first finishes. The second keeps its claim and its events
// until the workspace is live again.
func TestDropRescueChecksEachJob(t *testing.T) {
	log := notifyingLog()
	streams := []eventlog.StreamID{stuckExhaustedJob(t, log, "one"), stuckExhaustedJob(t, log, "two")}
	open := true
	var handled []string
	rt := NewRuntime(log, Options{Workspaces: []string{"ws"}, RescueStuckAfter: time.Minute, WorkerID: "replica",
		Admit: func(context.Context, string) (bool, error) { return open, nil }})
	rt.Register(queue.Registration{Kind: "demo", Handle: func(context.Context, queue.Job) error { return nil },
		Discarded: func(_ context.Context, job queue.Job, _ string) error {
			handled = append(handled, job.ID)
			open = false
			return nil
		}})
	ctx, ws := context.Background(), rt.spaces["ws"]
	if err := rt.catchUp(ctx, ws); err != nil {
		t.Fatal(err)
	}
	finished := func() (count int) {
		for _, stream := range streams {
			switch kinds := streamKinds(t, log, stream); kinds {
			case "enqueued,claimed,claimed,discarded":
				count++
			case "enqueued,claimed":
			default:
				t.Fatalf("job %s has the events %s, want it finished or untouched", stream, kinds)
			}
		}
		return count
	}
	if err := rt.rescue(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if got := finished(); got != 1 || len(handled) != 1 {
		t.Fatalf("a rescue began after the archive: %d jobs finished and %d handlers ran, want 1 of each", got, len(handled))
	}
	if err := rt.rescue(ctx, ws); err != nil || len(handled) != 1 {
		t.Fatalf("a rescue while archived: err=%v handlers=%d, want nothing new", err, len(handled))
	}
	open = true
	if err := rt.catchUp(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if err := rt.rescue(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if got := finished(); got != 2 || len(handled) != 2 {
		t.Fatalf("after the restore %d jobs finished and %d handlers ran, want 2 of each", got, len(handled))
	}
}
