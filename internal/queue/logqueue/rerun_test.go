package logqueue

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

type racingCompleteLog struct {
	eventlog.Store
	interceptOnce atomic.Bool
	onRerunAppend func()
}

func (r *racingCompleteLog) Append(ctx context.Context, workspace string, stream eventlog.StreamID, expectVersion eventlog.Version, events []eventlog.NewEvent) (eventlog.Version, error) {
	if len(events) > 0 && events[0].Kind == KindRerunRequested && r.interceptOnce.CompareAndSwap(true, false) {
		r.onRerunAppend()
	}
	return r.Store.Append(ctx, workspace, stream, expectVersion, events)
}

func TestEnqueueOrRerun_StatesAndVersionConflictRace(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("available job stays available on version-checked handoff", func(t *testing.T) {
		log := memlog.New()
		inserted, err := EnqueueOrRerun(ctx, log, "ws", "demo", "k1", demoArgs{Key: "k1"}, 3, now)
		if err != nil || !inserted {
			t.Fatalf("first enqueue inserted=%t err=%v", inserted, err)
		}
		stream := StreamFor("demo", "k1")
		inserted, err = EnqueueOrRerun(ctx, log, "ws", "demo", "k1", demoArgs{Key: "k1"}, 3, now)
		if err != nil || inserted {
			t.Fatalf("duplicate enqueue inserted=%t err=%v", inserted, err)
		}
		job, err := Load(ctx, log, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		if job.State != StateAvailable || job.RerunRequested || job.Generation != 1 {
			t.Fatalf("expected available generation 1 without RerunRequested, got=%+v", job)
		}
	})

	t.Run("available job detects concurrent claim and completion during handoff", func(t *testing.T) {
		base := memlog.New()
		if _, err := EnqueueOrRerun(ctx, base, "ws", "demo", "k1-race", demoArgs{Key: "k1-race"}, 3, now); err != nil {
			t.Fatal(err)
		}
		stream := StreamFor("demo", "k1-race")
		job, err := Load(ctx, base, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}

		racing := &racingCompleteLog{Store: base}
		racing.interceptOnce.Store(true)
		racing.onRerunAppend = func() {
			// Concurrent worker claims and completes the available job before handoff lands.
			appendKind(t, base, "ws", stream, job.Head, KindClaimed, claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: now})
			appendKind(t, base, "ws", stream, job.Head+1, KindCompleted, outcomePayload{Attempt: 1})
		}

		inserted, err := EnqueueOrRerun(ctx, racing, "ws", "demo", "k1-race", demoArgs{Key: "k1-race"}, 3, now)
		if err != nil || !inserted {
			t.Fatalf("expected EnqueueOrRerun to open generation 2 after claim+complete race, inserted=%t err=%v", inserted, err)
		}
		after, err := Load(ctx, base, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		if after.Generation != 2 || after.State != StateAvailable || after.RerunRequested {
			t.Fatalf("expected generation 2 available, got=%+v", after)
		}
	})

	t.Run("running job records KindRerunRequested with versioned append", func(t *testing.T) {
		log := memlog.New()
		if _, err := EnqueueOrRerun(ctx, log, "ws", "demo", "k2", demoArgs{Key: "k2"}, 3, now); err != nil {
			t.Fatal(err)
		}
		stream := StreamFor("demo", "k2")
		job, err := Load(ctx, log, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		appendKind(t, log, "ws", stream, job.Head, KindClaimed, claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: now})

		inserted, err := EnqueueOrRerun(ctx, log, "ws", "demo", "k2", demoArgs{Key: "k2"}, 3, now)
		if err != nil || inserted {
			t.Fatalf("rerun on running inserted=%t err=%v", inserted, err)
		}
		job, err = Load(ctx, log, "ws", stream)
		if err != nil || !job.RerunRequested || job.State != StateRunning {
			t.Fatalf("expected RerunRequested=true while running, got=%+v err=%v", job, err)
		}
		headAfterFirst := job.Head

		// Second call while RerunRequested is already set still performs a versioned append.
		inserted, err = EnqueueOrRerun(ctx, log, "ws", "demo", "k2", demoArgs{Key: "k2"}, 3, now)
		if err != nil || inserted {
			t.Fatalf("second rerun inserted=%t err=%v", inserted, err)
		}
		job, err = Load(ctx, log, "ws", stream)
		if err != nil || !job.RerunRequested || job.State != StateRunning || job.Head != headAfterFirst+1 {
			t.Fatalf("expected versioned append advancing head %d -> %d with RerunRequested=true, got=%+v err=%v", headAfterFirst, headAfterFirst+1, job, err)
		}
	})

	t.Run("second EnqueueOrRerun while RerunRequested detects concurrent snooze, claim, and completion", func(t *testing.T) {
		base := memlog.New()
		if _, err := EnqueueOrRerun(ctx, base, "ws", "demo", "k2-race", demoArgs{Key: "k2-race"}, 3, now); err != nil {
			t.Fatal(err)
		}
		stream := StreamFor("demo", "k2-race")
		job, err := Load(ctx, base, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		appendKind(t, base, "ws", stream, job.Head, KindClaimed, claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: now})
		if inserted, err := EnqueueOrRerun(ctx, base, "ws", "demo", "k2-race", demoArgs{Key: "k2-race"}, 3, now); err != nil || inserted {
			t.Fatalf("first rerun inserted=%t err=%v", inserted, err)
		}
		job, err = Load(ctx, base, "ws", stream)
		if err != nil || !job.RerunRequested || job.State != StateRunning {
			t.Fatalf("expected running job with RerunRequested=true, got=%+v err=%v", job, err)
		}

		racing := &racingCompleteLog{Store: base}
		racing.interceptOnce.Store(true)
		racing.onRerunAppend = func() {
			// Concurrent worker snoozes (clearing RerunRequested), re-claims, and completes before the second rerun append commits.
			appendKind(t, base, "ws", stream, job.Head, KindSnoozed, outcomePayload{Attempt: 1, Until: now})
			appendKind(t, base, "ws", stream, job.Head+1, KindClaimed, claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: now})
			appendKind(t, base, "ws", stream, job.Head+2, KindCompleted, outcomePayload{Attempt: 1})
		}

		inserted, err := EnqueueOrRerun(ctx, racing, "ws", "demo", "k2-race", demoArgs{Key: "k2-race"}, 3, now)
		if err != nil || !inserted {
			t.Fatalf("expected EnqueueOrRerun to open generation 2 after snooze+claim+complete race, inserted=%t err=%v", inserted, err)
		}
		after, err := Load(ctx, base, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		if after.Generation != 2 || after.State != StateAvailable || after.RerunRequested {
			t.Fatalf("expected generation 2 available, got=%+v", after)
		}
	})

	t.Run("KindCompleted wins stream-head race and EnqueueOrRerun opens generation 2", func(t *testing.T) {
		base := memlog.New()
		if _, err := EnqueueOrRerun(ctx, base, "ws", "demo", "k3", demoArgs{Key: "k3"}, 3, now); err != nil {
			t.Fatal(err)
		}
		stream := StreamFor("demo", "k3")
		job, err := Load(ctx, base, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		appendKind(t, base, "ws", stream, job.Head, KindClaimed, claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: now})

		racing := &racingCompleteLog{Store: base}
		racing.interceptOnce.Store(true)
		racing.onRerunAppend = func() {
			// Concurrent worker completes the attempt before KindRerunRequested lands.
			appendKind(t, base, "ws", stream, job.Head+1, KindCompleted, outcomePayload{Attempt: 1})
		}

		inserted, err := EnqueueOrRerun(ctx, racing, "ws", "demo", "k3", demoArgs{Key: "k3"}, 3, now)
		if err != nil || !inserted {
			t.Fatalf("expected EnqueueOrRerun to open generation 2 after conflict, inserted=%t err=%v", inserted, err)
		}
		after, err := Load(ctx, base, "ws", stream)
		if err != nil {
			t.Fatal(err)
		}
		if after.Generation != 2 || after.State != StateAvailable || after.RerunRequested {
			t.Fatalf("expected generation 2 available, got=%+v", after)
		}
	})
}

func TestRuntime_RerunRequestedSnoozesCompletionAndRunsImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	log := memlog.New()
	now := time.Now().UTC()
	if _, err := EnqueueOrRerun(ctx, log, "ws", "demo", "k-rt", demoArgs{Key: "k-rt"}, 3, now); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})
	var once sync.Once

	rt := NewRuntime(log, Options{
		Workspaces: []string{"ws"},
		WorkerID:   "w-test",
		Now:        func() time.Time { return time.Now().UTC() },
	})
	rt.Register(queue.Registration{
		Kind: "demo",
		Handle: func(ctx context.Context, job queue.Job) error {
			n := calls.Add(1)
			if n == 1 {
				once.Do(func() { close(firstStarted) })
				<-releaseFirst
				return nil
			}
			if n == 2 {
				close(secondDone)
			}
			return nil
		},
	})
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		_ = rt.Stop(stopCtx)
	}()

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first handler call")
	}

	// While attempt 1 is running, EnqueueOrRerun appends KindRerunRequested.
	inserted, err := EnqueueOrRerun(ctx, log, "ws", "demo", "k-rt", demoArgs{Key: "k-rt"}, 3, time.Now().UTC())
	if err != nil || inserted {
		t.Fatalf("expected rerun request without new enqueue, inserted=%t err=%v", inserted, err)
	}
	close(releaseFirst)

	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second handler call after rerun request")
	}
	if err := rt.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	if calls.Load() != 2 {
		t.Fatalf("expected 2 handler executions, got %d", calls.Load())
	}
	job, err := Load(context.Background(), log, "ws", StreamFor("demo", "k-rt"))
	if err != nil {
		t.Fatal(err)
	}
	if job.State != StateCompleted || job.Generation != 1 || job.Attempt != 1 || job.Head != 6 || job.RerunRequested {
		t.Fatalf("unexpected final job state: %+v", job)
	}
}

func LoadHeadForTest(t *testing.T, log eventlog.Store, workspace string, stream eventlog.StreamID) eventlog.Version {
	t.Helper()
	job, err := Load(context.Background(), log, workspace, stream)
	if err != nil {
		t.Fatal(err)
	}
	return job.Head
}

var _ = core.ActorSystem
