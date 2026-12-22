package logqueue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

// steppedLog lets a test act at an exact point of a discard. The runtime writes
// through it, and the test writes to the log it wraps.
type steppedLog struct {
	*NotifyingLog
	// before runs ahead of each append, and its error replaces the append.
	before func(kind string) error
	// after runs once an append has succeeded, before the runtime learns of it.
	after func(kind string)
	// read replaces what a read of a stream returns.
	read func([]eventlog.Event) ([]eventlog.Event, error)
	// row runs after a job index row was read, before the runtime sees it.
	row   func()
	tried []eventlog.NewEvent
}

func (l *steppedLog) Append(ctx context.Context, workspace string, stream eventlog.StreamID, expected eventlog.Version, events []eventlog.NewEvent) (eventlog.Version, error) {
	l.tried = append(l.tried, events...)
	if l.before != nil {
		if err := l.before(events[0].Kind); err != nil {
			return 0, err
		}
	}
	head, err := l.NotifyingLog.Append(ctx, workspace, stream, expected, events)
	if err == nil && l.after != nil {
		l.after(events[0].Kind)
	}
	return head, err
}

func (l *steppedLog) Read(ctx context.Context, workspace string, stream eventlog.StreamID, after eventlog.Version, limit int) ([]eventlog.Event, error) {
	events, err := l.NotifyingLog.Read(ctx, workspace, stream, after, limit)
	if err != nil || l.read == nil {
		return events, err
	}
	return l.read(events)
}

func (l *steppedLog) JobIndexRow(ctx context.Context, workspace string, stream eventlog.StreamID) (jobindex.Row, bool, error) {
	row, found, err := l.NotifyingLog.JobIndexRow(ctx, workspace, stream)
	if l.row != nil {
		l.row()
	}
	return row, found, err
}

// triedOf returns the payloads of every append of kind the runtime tried.
func (l *steppedLog) triedOf(kind string) []string {
	var out []string
	for _, event := range l.tried {
		if event.Kind == kind {
			out = append(out, string(event.Payload))
		}
	}
	return out
}

// discardRun drives one runtime by hand on a clock that only the test moves, so
// no result can come from the rescue threshold.
type discardRun struct {
	*testing.T
	log    *steppedLog
	clock  *discardClock
	start  time.Time
	rt     *Runtime
	ws     *workspace
	reg    queue.Registration
	stream eventlog.StreamID
	// handle and discarded are the handlers' bodies; calls counts discarded's.
	handle    func() error
	discarded func(call int) error
	calls     int
}

func newDiscardRun(t *testing.T) *discardRun {
	t.Helper()
	r := &discardRun{T: t, log: &steppedLog{NotifyingLog: notifyingLog()}, start: time.Now().UTC(), stream: StreamFor("demo", "k")}
	r.clock = newDiscardClock(r.start)
	r.rt = NewRuntime(r.log, Options{Workspaces: []string{"ws"}, RescueStuckAfter: 30 * time.Minute, WorkerID: "replica", Now: r.clock.Now})
	r.rt.loopCtx, r.rt.runCtx = context.Background(), context.Background()
	r.ws = r.rt.spaces["ws"]
	r.reg = queue.Registration{Kind: "demo",
		Handle: func(context.Context, queue.Job) error { return r.handle() },
		Discarded: func(context.Context, queue.Job, string) error {
			r.calls++
			if r.discarded == nil {
				return nil
			}
			return r.discarded(r.calls)
		}}
	r.rt.Register(r.reg)
	return r
}

// stuck gives the run a job that a dead worker holds past the threshold.
func (r *discardRun) stuck() *discardRun {
	r.Helper()
	stuckExhaustedJob(r.T, r.log.NotifyingLog, "k")
	r.catchUp()
	return r
}

func (r *discardRun) catchUp() {
	r.Helper()
	if err := r.rt.catchUp(context.Background(), r.ws); err != nil {
		r.Fatal(err)
	}
}

func (r *discardRun) rescue() error { return r.rt.rescue(context.Background(), r.ws) }

// rerun asks the running job for another run, as a store does when its task
// returns to the queue.
func (r *discardRun) rerun() {
	r.Helper()
	if inserted, err := EnqueueOrRerun(context.Background(), r.log.NotifyingLog, "ws", "demo", "k", demoArgs{Key: "k"}, 1, r.start); err != nil || inserted {
		r.Fatalf("rerun request inserted=%t err=%v", inserted, err)
	}
}

// appendOther appends an event another process wrote at the head.
func (r *discardRun) appendOther(kind string, payload any) {
	r.Helper()
	appendKind(r.T, r.log.NotifyingLog, "ws", r.stream, jobState(r.T, r.log.NotifyingLog, r.stream).Head, kind, payload)
}

func (r *discardRun) kinds() string { return streamKinds(r.T, r.log.NotifyingLog, r.stream) }

// requireDiscarded checks one discard, recorded inside the rescue threshold.
func (r *discardRun) requireDiscarded(kinds string, calls int) {
	r.Helper()
	if got := r.kinds(); got != kinds || r.calls != calls {
		r.Fatalf("kinds=%s discard handler calls=%d, want %s and %d", got, r.calls, kinds, calls)
	}
	if elapsed := r.clock.Now().Sub(r.start); elapsed >= r.rt.opts.RescueStuckAfter {
		r.Fatalf("the discard took %s, past the rescue threshold", elapsed)
	}
	if len(r.ws.discards) != 0 {
		r.Fatalf("retry kept after the discard: %+v", r.ws.discards)
	}
}

// A rerun request that lands before the discard claim keeps the job with the
// process that runs its last attempt, or that rescues it. The discard needs no
// retry, and the next enqueue starts a new generation (component-durable-queue
// steps 2 and 4).
func TestRerunRequestBeforeTheDiscardClaim(t *testing.T) {
	const kinds = "enqueued,claimed,rerun_requested,claimed,discarded"
	requireNextGeneration := func(r *discardRun) {
		r.Helper()
		if inserted, err := EnqueueOrRerun(context.Background(), r.log, "ws", "demo", "k", demoArgs{Key: "k"}, 1, r.start); err != nil || !inserted {
			r.Fatalf("enqueue after the discard inserted=%t err=%v", inserted, err)
		}
		if job := jobState(r.T, r.log, r.stream); job.Generation != 2 || job.State != StateAvailable || job.Attempt != 0 {
			r.Fatalf("job=%+v", job)
		}
	}
	t.Run("LastAttempt", func(t *testing.T) {
		r := newDiscardRun(t)
		if _, err := Enqueue(context.Background(), r.log, "ws", "demo", "k", demoArgs{Key: "k"}, 1, r.start); err != nil {
			t.Fatal(err)
		}
		r.catchUp()
		r.handle = func() error { r.rerun(); return errors.New("run failed") }
		job, ok := r.rt.next(r.ws, "demo")
		if !ok {
			t.Fatal("no claimable job")
		}
		r.rt.run(r.ws, "demo", job)
		r.requireDiscarded(kinds, 1)
		if job := jobState(t, r.log, r.stream); job.LastError != "run failed" {
			t.Fatalf("job=%+v", job)
		}
		requireNextGeneration(r)
	})
	t.Run("StaleRescue", func(t *testing.T) {
		r := newDiscardRun(t).stuck()
		r.rerun() // The rescue's snapshot is older.
		if err := r.rescue(); err != nil {
			t.Fatal(err)
		}
		r.requireDiscarded(kinds, 1)
		requireNextGeneration(r)
	})
}

// A rerun request between a failed discard step and its retry leaves the retry
// armed, at its own time. A handler that already succeeded does not run again.
func TestRerunRequestBeforeADiscardRetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  func(r *discardRun)
		calls int
	}{
		{"AfterAFailedHandler", func(r *discardRun) {
			r.discarded = func(call int) error {
				if call == 1 {
					return errors.New("store unavailable")
				}
				return nil
			}
		}, 2},
		{"AfterAFailedFinalWrite", func(r *discardRun) {
			r.log.before = func(kind string) error {
				if kind == KindDiscarded && len(r.log.triedOf(kind)) == 1 {
					return errors.New("store unavailable")
				}
				return nil
			}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDiscardRun(t).stuck()
			tc.fail(r)
			if err := r.rescue(); err == nil || !strings.Contains(err.Error(), "store unavailable") {
				t.Fatalf("rescue err=%v", err)
			}
			r.rerun()
			r.catchUp()
			tried := len(r.log.tried)
			r.clock.Advance(loadRetryFirst - time.Nanosecond)
			if err := r.rescue(); !errors.Is(err, errDiscardRetryWaiting) || len(r.log.tried) != tried || r.calls != 1 {
				t.Fatalf("early wake err=%v appends=%d calls=%d", err, len(r.log.tried)-tried, r.calls)
			}
			r.clock.Advance(time.Nanosecond)
			if err := r.rescue(); err != nil {
				t.Fatal(err)
			}
			r.requireDiscarded("enqueued,claimed,claimed,rerun_requested,claimed,discarded", tc.calls)
		})
	}
}

// A rerun request while the discard handler runs only moves the final write.
func TestRerunRequestBeforeTheFinalWrite(t *testing.T) {
	r := newDiscardRun(t).stuck()
	r.discarded = func(int) error { r.rerun(); return nil }
	if err := r.rescue(); err != nil {
		t.Fatal(err)
	}
	r.requireDiscarded("enqueued,claimed,claimed,rerun_requested,discarded", 1)
}

// Every event but a rerun request means that the job is no longer this
// process's, even when the stream ends at a running job of the same worker name
// and attempt. The process then writes nothing more and runs no handler
// (component-durable-queue rule 4).
func TestAnyOtherEventDropsTheDiscard(t *testing.T) {
	reclaim := func(r *discardRun, job Job) {
		r.appendOther(KindClaimed, claimedPayload{Attempt: job.Attempt, Worker: job.ClaimedBy, ClaimedAt: r.clock.Now()})
	}
	movements := []struct {
		name string
		move func(r *discardRun, job Job)
	}{
		{"Claim", reclaim},
		{"RerunThenClaim", func(r *discardRun, job Job) { r.rerun(); reclaim(r, job) }},
		{"SnoozeThenClaim", func(r *discardRun, job Job) {
			r.appendOther(KindSnoozed, outcomePayload{Attempt: job.Attempt})
			reclaim(r, job)
		}},
		{"FailureThenClaim", func(r *discardRun, job Job) {
			r.appendOther(KindFailed, outcomePayload{Attempt: job.Attempt})
			reclaim(r, job)
		}},
		{"RescueThenClaim", func(r *discardRun, job Job) {
			r.appendOther(KindRescued, outcomePayload{Attempt: job.Attempt})
			reclaim(r, job)
		}},
		{"Completion", func(r *discardRun, job Job) { r.appendOther(KindCompleted, outcomePayload{Attempt: job.Attempt}) }},
		{"DiscardThenNextGeneration", func(r *discardRun, job Job) {
			r.appendOther(KindDiscarded, outcomePayload{Attempt: job.Attempt})
			r.appendOther(KindEnqueued, enqueuedPayload{Kind: "demo", Key: "k", Args: json.RawMessage(`{}`), MaxAttempts: 1})
			reclaim(r, job)
		}},
		{"UnknownEvent", func(r *discardRun, _ Job) { r.appendOther("job.unknown", struct{}{}) }},
	}
	// moveBefore moves the stream just before the runtime's first append of kind.
	moveBefore := func(r *discardRun, kind string, move func(*discardRun, Job)) {
		r.log.before = func(got string) error {
			if got == kind && len(r.log.triedOf(kind)) == 1 {
				move(r, jobState(r.T, r.log.NotifyingLog, r.stream))
			}
			return nil
		}
	}
	for _, movement := range movements {
		var moved string // The stream's events once the job moved on.
		move := func(r *discardRun, job Job) {
			movement.move(r, job)
			moved = r.kinds()
		}
		for _, stage := range []struct {
			name  string
			calls int
			run   func(r *discardRun)
		}{
			{"BeforeTheClaim", 0, func(r *discardRun) { moveBefore(r, KindClaimed, move) }},
			{"BeforeTheFinalWrite", 1, func(r *discardRun) { moveBefore(r, KindDiscarded, move) }},
			{"BeforeTheRetry", 1, func(r *discardRun) {
				r.discarded = func(int) error { return errors.New("store unavailable") }
				if err := r.rescue(); err == nil {
					r.Fatal("rescue reported no failure")
				}
				move(r, jobState(r.T, r.log.NotifyingLog, r.stream))
				r.catchUp()
			}},
		} {
			t.Run(movement.name+"/"+stage.name, func(t *testing.T) {
				r := newDiscardRun(t).stuck()
				stage.run(r)
				if err := r.rescue(); err != nil {
					t.Fatalf("rescue err=%v", err)
				}
				tried := len(r.log.tried)
				if kinds := r.kinds(); kinds != moved {
					t.Fatalf("wrote after the job moved on: kinds=%s, want %s", kinds, moved)
				}
				if len(r.ws.discards) != 0 || r.calls != stage.calls {
					t.Fatalf("retries=%+v discard handler calls=%d, want none and %d", r.ws.discards, r.calls, stage.calls)
				}
				view, job := r.rt.Snapshot("ws")[0], jobState(t, r.log.NotifyingLog, r.stream)
				if view.Head != job.Head || view.State != job.State {
					t.Fatalf("view=%+v, want %+v", view, job)
				}
				if job.State == StateRunning && r.start.Sub(job.ClaimedAt) > r.rt.opts.RescueStuckAfter {
					return // The dead worker's claim is still the last, so the next rescue may take it.
				}
				r.clock.Advance(loadRetryMax)
				if err := r.rescue(); err != nil || r.kinds() != moved || len(r.log.tried) != tried || r.calls != stage.calls {
					t.Fatalf("a dropped discard acted again: err=%v kinds=%s, want %s", err, r.kinds(), moved)
				}
			})
		}
	}
}

// A read that fails, ends early or has a gap proves neither that the job is
// still this process's nor that it is lost. The runtime tries again within its
// bound, and then keeps the retry at the version it trusts.
func TestIncompleteReadsKeepTheDiscard(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func([]eventlog.Event) ([]eventlog.Event, error)
	}{
		{"Short", func(events []eventlog.Event) ([]eventlog.Event, error) { return events[:len(events)-1], nil }},
		{"Empty", func([]eventlog.Event) ([]eventlog.Event, error) { return nil, nil }},
		{"Gap", func(events []eventlog.Event) ([]eventlog.Event, error) { return events[1:], nil }},
		{"Failure", func([]eventlog.Event) ([]eventlog.Event, error) { return nil, errors.New("read failed") }},
	} {
		t.Run(tc.name+"/WithinTheBound", func(t *testing.T) {
			r := newDiscardRun(t).stuck()
			r.rerun()
			r.rerun()
			reads := 0
			r.log.read = func(events []eventlog.Event) ([]eventlog.Event, error) {
				if reads++; reads <= 3 {
					return tc.read(events)
				}
				return events, nil
			}
			if err := r.rescue(); err != nil {
				t.Fatal(err)
			}
			r.requireDiscarded("enqueued,claimed,rerun_requested,rerun_requested,claimed,discarded", 1)
			if claims := len(r.log.triedOf(KindClaimed)); claims != 5 {
				t.Fatalf("claim appends=%d, want 5", claims)
			}
		})
		t.Run(tc.name+"/PastTheBound", func(t *testing.T) {
			r := newDiscardRun(t).stuck()
			r.rerun()
			r.rerun()
			r.log.read = tc.read
			if err := r.rescue(); err == nil {
				t.Fatal("rescue reported no failure")
			}
			requireRetry := func() {
				t.Helper()
				if pending, ok := r.ws.discards[r.stream]; !ok || pending.job.Head != 2 || pending.handled || r.calls != 0 {
					t.Fatalf("retry=%+v kept=%t calls=%d, want one at version 2", pending, ok, r.calls)
				}
			}
			requireRetry()
			if claims := len(r.log.triedOf(KindClaimed)); claims != discardAppendRounds {
				t.Fatalf("claim appends=%d, want %d", claims, discardAppendRounds)
			}
			r.catchUp()
			if err := r.rescue(); !errors.Is(err, errDiscardRetryWaiting) {
				t.Fatalf("early wake err=%v", err)
			}
			requireRetry()
			r.log.read = nil
			r.clock.Advance(loadRetryFirst)
			if err := r.rescue(); err != nil {
				t.Fatal(err)
			}
			r.requireDiscarded("enqueued,claimed,rerun_requested,rerun_requested,claimed,discarded", 1)
		})
	}
}

// Each write of a discard is tried at most eight times. The claim's time is the
// time before its first try, so waiting never makes a claim look younger. The
// retry that is kept knows whether the handler succeeded.
func TestRepeatedConflictsKeepTheDiscard(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		handled bool
	}{{KindClaimed, false}, {KindDiscarded, true}} {
		t.Run(tc.kind, func(t *testing.T) {
			r := newDiscardRun(t).stuck()
			r.log.before = func(kind string) error {
				r.clock.Advance(time.Second)
				if kind == tc.kind {
					r.rerun()
				}
				return nil
			}
			if err := r.rescue(); !eventlog.IsVersionConflict(err) {
				t.Fatalf("rescue err=%v", err)
			}
			if tries := len(r.log.triedOf(tc.kind)); tries != 8 {
				t.Fatalf("%s appends=%d, want 8", tc.kind, tries)
			}
			for _, payload := range r.log.triedOf(KindClaimed) {
				var claim claimedPayload
				if err := json.Unmarshal([]byte(payload), &claim); err != nil || !claim.ClaimedAt.Equal(r.start) || claim.Attempt != 2 {
					t.Fatalf("claim=%+v err=%v, want attempt 2 claimed at %s", claim, err, r.start)
				}
			}
			pending, ok := r.ws.discards[r.stream]
			if head := jobState(t, r.log, r.stream).Head; !ok || pending.handled != tc.handled || pending.job.Head != head {
				t.Fatalf("retry=%+v kept=%t, want one at version %d", pending, ok, head)
			}
			r.log.before = nil
			r.clock.Advance(loadRetryFirst)
			if err := r.rescue(); err != nil {
				t.Fatal(err)
			}
			if job := jobState(t, r.log, r.stream); job.State != StateDiscarded || r.calls != 1 || len(r.ws.discards) != 0 {
				t.Fatalf("job=%+v calls=%d retries=%+v", job, r.calls, r.ws.discards)
			}
		})
	}
}

// The other rescue in this process can hold a snapshot from before a claim that
// failed without moving the stream. It must not start the retry early.
func TestAFailedDiscardClaimKeepsItsRetryTime(t *testing.T) {
	r := newDiscardRun(t).stuck()
	snapshot := r.rt.Snapshot("ws")[0]
	r.log.before = func(string) error { return errors.New("store unavailable") }
	if err := r.rescue(); err == nil {
		t.Fatal("rescue reported no failure")
	}
	r.log.before = nil
	if err := r.rt.rescueWithDiscardHandler(r.ws, r.reg, snapshot, "stale", false); !errors.Is(err, errDiscardRetryWaiting) {
		t.Fatalf("stale snapshot err=%v", err)
	}
	if kinds := r.kinds(); kinds != "enqueued,claimed" || r.calls != 0 || len(r.ws.discards) != 1 {
		t.Fatalf("stale snapshot acted: kinds=%s calls=%d retries=%+v", kinds, r.calls, r.ws.discards)
	}
}

// The tail can fold a later event while a discard step is still applying what it
// wrote or read. The index keeps the later state.
func TestADiscardKeepsNewerLocalState(t *testing.T) {
	t.Run("AfterItsClaim", func(t *testing.T) {
		r := newDiscardRun(t).stuck()
		r.log.after = func(kind string) {
			if kind == KindClaimed {
				r.rerun()
				r.catchUp()
			}
		}
		r.discarded = func(int) error {
			if view, head := r.rt.Snapshot("ws")[0], jobState(t, r.log, r.stream).Head; view.Head != head {
				t.Errorf("view head=%d, want %d", view.Head, head)
			}
			return nil
		}
		if err := r.rescue(); err != nil {
			t.Fatal(err)
		}
		r.requireDiscarded("enqueued,claimed,claimed,rerun_requested,discarded", 1)
	})
	t.Run("AfterItsLoss", func(t *testing.T) {
		r := newDiscardRun(t).stuck()
		r.appendOther(KindClaimed, claimedPayload{Attempt: 2, Worker: "other", ClaimedAt: r.start})
		r.log.row = func() {
			r.log.row = nil
			r.appendOther(KindCompleted, outcomePayload{Attempt: 2})
			r.catchUp()
		}
		if err := r.rescue(); err != nil {
			t.Fatal(err)
		}
		if view := r.rt.Snapshot("ws")[0]; view.State != StateCompleted || r.calls != 0 {
			t.Fatalf("view=%+v calls=%d", view, r.calls)
		}
	})
}
