package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// countingAttentionStore counts the attention counts a server performs.
type countingAttentionStore struct {
	store.Store
	mu     sync.Mutex
	counts int
}

func (s *countingAttentionStore) Changes() *changes.Hub {
	return s.Store.(interface{ Changes() *changes.Hub }).Changes()
}

func (s *countingAttentionStore) CountOperatorAttention(ctx context.Context) (int, error) {
	s.mu.Lock()
	s.counts++
	s.mu.Unlock()
	return s.Store.CountOperatorAttention(ctx)
}

func (s *countingAttentionStore) counted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts
}

// TestAttentionCountServedFromCache proves the badge total is served from the
// cache inside attentionCountReuse, counted again after a change notice for
// its workspace, and counted again once the window passes
// (req-operator-next-action AC-2.7).
func TestAttentionCountServedFromCache(t *testing.T) {
	counted := &countingAttentionStore{Store: store.NewMemory()}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := counted.Store.CreateTask(ctx, core.Task{ID: "attention-task", Workspace: "demo", Repo: "conveyor", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(counted)
	server.Workspace = "demo"
	hub := counted.Changes()
	now := time.Now().UTC()
	server.attention.clock = func() time.Time { return now }
	read := func() {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/pending-proposals?workspace_id=demo", nil)))
		if recorder.Code != http.StatusOK {
			t.Fatalf("pending proposals: status %d: %s", recorder.Code, recorder.Body.String())
		}
	}

	read()
	now = now.Add(4 * time.Second)
	read()
	if counted.counted() != 1 {
		t.Fatalf("counts inside the window = %d, want 1 served from the cache", counted.counted())
	}

	// A notice for another workspace leaves this workspace's count cached.
	hub.Publish(changes.Notice{Workspace: "other", Kind: changes.Task, TaskID: "task-other"})
	read()
	if counted.counted() != 1 {
		t.Fatalf("a notice for another workspace dropped the cached count: counts=%d", counted.counted())
	}

	// A notice for this workspace drops it, so the next read counts again.
	hub.Publish(changes.Notice{Workspace: "demo", Kind: changes.Task, TaskID: "task-demo"})
	read()
	if counted.counted() != 2 {
		t.Fatalf("a change notice did not invalidate the count: counts=%d, want 2", counted.counted())
	}

	// The window bounds a count that outlives its notice.
	now = now.Add(attentionCountReuse)
	read()
	if counted.counted() != 3 {
		t.Fatalf("counts after the window = %d, want 3", counted.counted())
	}
}

// blockingAttentionStore holds each attention count until release closes.
type blockingAttentionStore struct {
	countingAttentionStore
	entered chan struct{}
	release chan struct{}
}

func (s *blockingAttentionStore) CountOperatorAttention(ctx context.Context) (int, error) {
	s.entered <- struct{}{}
	<-s.release
	return s.countingAttentionStore.CountOperatorAttention(ctx)
}

// TestAttentionCountSharesConcurrentMisses proves that concurrent misses of
// one workspace wait for one count and all answer its result, and that a
// notice that lands while the count runs keeps that count out of the cache.
func TestAttentionCountSharesConcurrentMisses(t *testing.T) {
	blocking := &blockingAttentionStore{countingAttentionStore: countingAttentionStore{Store: store.NewMemory()}, entered: make(chan struct{}, 8), release: make(chan struct{})}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := blocking.Store.CreateTask(ctx, core.Task{ID: "attention-gate", Workspace: "demo", Repo: "conveyor", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	want, err := blocking.Store.CountOperatorAttention(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(blocking)
	server.Workspace = "demo"

	const callers = 6
	var wg sync.WaitGroup
	results := make([]int, callers)
	errs := make([]error, callers)
	start := func(i int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = server.attentionCount(ctx)
		}()
	}
	start(0)
	<-blocking.entered
	for i := 1; i < callers; i++ {
		start(i)
	}
	// The other callers find the running count and wait for it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		server.attention.mu.Lock()
		running := server.attention.flights["demo"] != nil
		server.attention.mu.Unlock()
		if running || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(blocking.release)
	wg.Wait()
	if blocking.counted() != 1 {
		t.Fatalf("concurrent misses counted %d times, want 1", blocking.counted())
	}
	for i := range callers {
		if errs[i] != nil || results[i] != want {
			t.Fatalf("caller %d answered %d (%v), want %d", i, results[i], errs[i], want)
		}
	}

	// A notice while the count runs: the count answers its caller and is not
	// kept, so the next read counts again.
	server.attention.mu.Lock()
	server.attention.entries = nil
	server.attention.mu.Unlock()
	blocking.release = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := server.attentionCount(ctx); err != nil {
			t.Error(err)
		}
	}()
	<-blocking.entered
	blocking.Changes().Publish(changes.Notice{Workspace: "demo", Kind: changes.Task, TaskID: "attention-gate"})
	close(blocking.release)
	<-done
	if _, ok := server.attention.get("demo"); ok {
		t.Fatal("a count crossed by a notice was kept")
	}
	if _, err := server.attentionCount(ctx); err != nil {
		t.Fatal(err)
	}
	if blocking.counted() != 3 {
		t.Fatalf("counts = %d, want 3", blocking.counted())
	}
}

// TestAttentionCountHandoffAfterFinish proves that a caller whose count
// finished and left the running set hands its stored count to the next
// caller. The cache check and the join decide under one lock, so the next
// caller never starts a second count, whether it arrives while the count
// runs or after it finished.
func TestAttentionCountHandoffAfterFinish(t *testing.T) {
	cache := &attentionCountCache{}
	now := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	cache.clock = func() time.Time { return now }

	_, cached, first, leader := cache.acquire("demo")
	if cached || !leader {
		t.Fatalf("the first miss cached=%v leader=%v, want a new count", cached, leader)
	}
	if _, cached, joined, follower := cache.acquire("demo"); cached || follower || joined != first {
		t.Fatalf("a caller during the count cached=%v leader=%v joined its own=%v, want to join the running count", cached, follower, joined != first)
	}
	cache.finish("demo", first, 4, nil)
	select {
	case <-first.done:
	default:
		t.Fatal("finish left its waiters waiting")
	}
	// The count left the running set. The next caller takes its stored
	// result and starts nothing.
	count, cached, flight, leader := cache.acquire("demo")
	if !cached || count != 4 || flight != nil || leader {
		t.Fatalf("the caller after the handoff got count=%d cached=%v flight=%v leader=%v, want the stored 4", count, cached, flight != nil, leader)
	}
	cache.mu.Lock()
	running := len(cache.flights)
	cache.mu.Unlock()
	if running != 0 {
		t.Fatalf("%d counts run after the handoff, want none", running)
	}

	// Many callers racing through misses and finishes count once.
	counted := &countingAttentionStore{Store: store.NewMemory()}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	server := NewServer(counted)
	server.Workspace = "demo"
	server.attention.clock = func() time.Time { return now }
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := server.attentionCount(ctx); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if counted.counted() != 1 {
		t.Fatalf("640 reads inside one window counted %d times, want 1", counted.counted())
	}
}
