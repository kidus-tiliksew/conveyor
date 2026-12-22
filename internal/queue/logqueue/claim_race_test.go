package logqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

// tracedLog is one replica's view of a shared log. It forwards only the
// eventlog.Store methods, so the runtime finds no job index and reads a
// stream again through Read. It records each append and read of a stream in
// order, and holds the replica's first claim until the test releases it.
type tracedLog struct {
	eventlog.Store
	mu    sync.Mutex
	trace []string
	// claiming closes when the replica's first claim arrives, before it is
	// forwarded; nil forwards every claim at once.
	claiming, forward chan struct{}
	arrived           sync.Once
}

func (l *tracedLog) record(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trace = append(l.trace, fmt.Sprintf(format, args...))
}

func (l *tracedLog) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.trace...)
}

func (l *tracedLog) Append(ctx context.Context, workspace string, stream eventlog.StreamID, expected eventlog.Version, events []eventlog.NewEvent) (eventlog.Version, error) {
	if l.claiming != nil && len(events) == 1 && events[0].Kind == KindClaimed {
		l.arrived.Do(func() { close(l.claiming) })
		select {
		case <-l.forward:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	head, err := l.Store.Append(ctx, workspace, stream, expected, events)
	outcome := "ok"
	if eventlog.IsVersionConflict(err) {
		outcome = "version conflict"
	} else if err != nil {
		outcome = err.Error()
	}
	for _, event := range events {
		l.record("append %s %s expecting %d: %s", stream, event.Kind, expected, outcome)
	}
	return head, err
}

func (l *tracedLog) Read(ctx context.Context, workspace string, stream eventlog.StreamID, after eventlog.Version, limit int) ([]eventlog.Event, error) {
	events, err := l.Store.Read(ctx, workspace, stream, after, limit)
	l.record("read %s after %d limit %d: %d events", stream, after, limit, len(events))
	return events, err
}

// claimReplica is one runtime without its background loops: the test calls
// catchUp, next, and run itself, so no poll can do the read it checks for.
type claimReplica struct {
	rt  *Runtime
	ws  *workspace
	log *tracedLog

	mu       sync.Mutex
	logs     []string
	attempts []int
}

func newClaimReplica(t *testing.T, log *tracedLog, worker string, now func() time.Time, handle func(queue.Job) error) *claimReplica {
	t.Helper()
	r := &claimReplica{log: log}
	r.rt = NewRuntime(log, Options{Workspaces: []string{"ws"}, WorkerID: worker, Now: now, Logf: func(format string, args ...any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.logs = append(r.logs, fmt.Sprintf(format, args...))
	}})
	r.rt.Register(queue.Registration{Kind: "demo", Handle: func(_ context.Context, job queue.Job) error {
		r.mu.Lock()
		r.attempts = append(r.attempts, job.Attempt)
		r.mu.Unlock()
		return handle(job)
	}, RetryDelay: func(int) time.Duration { return time.Minute }})
	// Start sets these contexts before it starts the loops.
	r.rt.loopCtx, r.rt.cancelLoop = context.WithCancel(context.Background())
	r.rt.runCtx, r.rt.cancelRun = context.WithCancel(context.Background())
	r.ws = r.rt.spaces["ws"]
	return r
}

// catchUp folds the log into the replica's own snapshot.
func (r *claimReplica) catchUp(t *testing.T) {
	t.Helper()
	if err := r.rt.catchUp(r.rt.loopCtx, r.ws); err != nil {
		t.Fatal(err)
	}
}

// start picks the replica's next job, as its worker loop does, and runs it.
func (r *claimReplica) start(t *testing.T) (Job, <-chan struct{}) {
	t.Helper()
	job, ok := r.rt.next(r.ws, "demo")
	if !ok {
		t.Fatalf("%s has no claimable job: %+v", r.rt.opts.WorkerID, r.rt.Snapshot("ws"))
	}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		r.rt.run(r.ws, "demo", job)
	}()
	return job, returned
}

func (r *claimReplica) logged() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.logs...)
}

func (r *claimReplica) handled() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.attempts...)
}

// TestRuntimeLostClaimReadsTheStreamAndLeavesTheJob: replica A read the
// stream head, and replica B claimed attempt 1 before A's claim arrived. A
// gets a version conflict, logs nothing, reads the stream again, and never
// runs its handler. After B's attempt fails, the next claim names attempt 2
// (component-durable-queue, step 4 and rule 4).
func TestRuntimeLostClaimReadsTheStreamAndLeavesTheJob(t *testing.T) {
	const deadline = 5 * time.Second
	await := func(what string, event <-chan struct{}) {
		t.Helper()
		select {
		case <-event:
		case <-time.After(deadline):
			t.Fatalf("timed out: %s", what)
		}
	}
	var clock struct {
		sync.Mutex
		at time.Time
	}
	clock.at = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return clock.at
	}

	shared := memlog.New()
	stream := StreamFor("demo", "k")
	stored := func() Job {
		t.Helper()
		job, err := Load(context.Background(), shared, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	if inserted, err := Enqueue(context.Background(), shared, "ws", "demo", "k", demoArgs{Key: "k"}, 3, now()); err != nil || !inserted {
		t.Fatalf("enqueue inserted=%v err=%v", inserted, err)
	}

	logA := &tracedLog{Store: shared, claiming: make(chan struct{}), forward: make(chan struct{})}
	logB := &tracedLog{Store: shared}
	handlingB, finishB := make(chan struct{}), make(chan struct{})
	startedB := sync.OnceFunc(func() { close(handlingB) })
	a := newClaimReplica(t, logA, "replica-a", now, func(queue.Job) error { return nil })
	b := newClaimReplica(t, logB, "replica-b", now, func(queue.Job) error {
		startedB()
		<-finishB
		return errors.New("boom")
	})
	releaseA := sync.OnceFunc(func() { close(logA.forward) })
	releaseB := sync.OnceFunc(func() { close(finishB) })
	var running []<-chan struct{}
	t.Cleanup(func() {
		releaseA()
		releaseB()
		for _, r := range []*claimReplica{a, b} {
			r.rt.cancelLoop()
			r.rt.cancelRun()
		}
		for _, returned := range running {
			select {
			case <-returned:
			case <-time.After(deadline):
				t.Error("a replica's run did not return")
			}
		}
	})

	// Both replicas see the job at head 1. A's claim stops just before it
	// reaches the log.
	a.catchUp(t)
	b.catchUp(t)
	jobA, returnedA := a.start(t)
	running = append(running, returnedA)
	await("A's claim reaches the log", logA.claiming)
	jobB, returnedB := b.start(t)
	running = append(running, returnedB)
	await("B's handler starts", handlingB)
	if jobA.Head != 1 || jobB.Head != 1 {
		t.Fatalf("A observed head %d and B head %d, want 1 and 1", jobA.Head, jobB.Head)
	}
	if job := stored(); job.State != StateRunning || job.ClaimedBy != "replica-b" || job.Attempt != 1 || job.Head != 2 {
		t.Fatalf("after B's claim the stored job=%+v, want attempt 1 held by replica-b", job)
	}

	before := len(logA.recorded())
	releaseA()
	await("A returns after it lost the claim", returnedA)
	if calls := a.handled(); len(calls) != 0 {
		t.Fatalf("A lost the claim and still ran its handler for attempts %v", calls)
	}
	if lines := a.logged(); len(lines) != 0 {
		t.Fatalf("A logged its lost claim: %q", lines)
	}
	want := []string{
		fmt.Sprintf("append %s %s expecting 1: version conflict", stream, KindClaimed),
		fmt.Sprintf("read %s after 0 limit 0: 2 events", stream),
	}
	if got := logA.recorded()[before:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("A's log calls after its release=%q, want the conflict and then one full read %q", got, want)
	}
	if jobs := a.rt.Snapshot("ws"); len(jobs) != 1 || jobs[0].State != StateRunning || jobs[0].ClaimedBy != "replica-b" || jobs[0].Attempt != 1 || jobs[0].Head != 2 {
		t.Fatalf("A's snapshot after the lost claim=%+v, want attempt 1 held by replica-b", jobs)
	}

	// B's attempt fails; the retry is due one minute later.
	releaseB()
	await("B returns after its attempt failed", returnedB)
	failed := stored()
	if failed.State != StateScheduled || failed.Attempt != 1 || failed.LastError != "boom" || !failed.ScheduledAt.Equal(now().Add(time.Minute)) {
		t.Fatalf("after B's failure the stored job=%+v, want attempt 1 scheduled for a retry", failed)
	}
	a.catchUp(t)
	if job, ok := a.rt.next(a.ws, "demo"); ok {
		t.Fatalf("A can claim %+v before the retry is due", job)
	}
	clock.Lock()
	clock.at = failed.ScheduledAt
	clock.Unlock()
	_, returnedRetry := a.start(t)
	running = append(running, returnedRetry)
	await("A runs the retry", returnedRetry)

	events, err := shared.Read(context.Background(), "ws", stream, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var history []string
	for _, event := range events {
		entry := event.Kind
		if event.Kind == KindClaimed {
			var claim claimedPayload
			if err := json.Unmarshal(event.Payload, &claim); err != nil {
				t.Fatal(err)
			}
			entry += fmt.Sprintf(" attempt %d by %s", claim.Attempt, claim.Worker)
		}
		history = append(history, entry)
	}
	wantHistory := []string{KindEnqueued, KindClaimed + " attempt 1 by replica-b", KindFailed, KindClaimed + " attempt 2 by replica-a", KindCompleted}
	if !reflect.DeepEqual(history, wantHistory) {
		t.Fatalf("history=%q, want %q", history, wantHistory)
	}
	if gotA, gotB := a.handled(), b.handled(); !reflect.DeepEqual(gotA, []int{2}) || !reflect.DeepEqual(gotB, []int{1}) {
		t.Fatalf("handler attempts: A %v and B %v, want [2] and [1]", gotA, gotB)
	}
	if job := stored(); job.State != StateCompleted || job.Attempt != 2 {
		t.Fatalf("final job=%+v, want attempt 2 completed", job)
	}
}
