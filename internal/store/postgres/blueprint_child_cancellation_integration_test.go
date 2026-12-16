package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// childCancelLabel marks the context of one forced cancellation, "A" or "B".
type childCancelLabel struct{}

// childCancelTracer forces the interleaving of two child cancellations. It
// holds A just before A lists the dependents of its own task, after A wrote
// its child row and its audit events, and reports the backend PID of B's first
// statement. The test then sees B wait on A from a third connection before it
// releases A.
type childCancelTracer struct {
	holdDependency string
	held           chan uint32
	started        chan uint32
	release        chan struct{}
	holdOnce       sync.Once
	startOnce      sync.Once
	releaseOnce    sync.Once
}

func newChildCancelTracer(holdDependency string) *childCancelTracer {
	return &childCancelTracer{
		holdDependency: holdDependency,
		held:           make(chan uint32, 1),
		started:        make(chan uint32, 1),
		release:        make(chan struct{}),
	}
}

func (tracer *childCancelTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch ctx.Value(childCancelLabel{}) {
	case "A":
		if !strings.Contains(data.SQL, "SELECT task_id FROM task_dependencies") || len(data.Args) != 2 || data.Args[1] != tracer.holdDependency {
			return ctx
		}
		hold := false
		tracer.holdOnce.Do(func() { hold = true })
		if hold {
			tracer.held <- conn.PgConn().PID()
			select {
			case <-tracer.release:
			case <-ctx.Done():
			}
		}
	case "B":
		tracer.startOnce.Do(func() { tracer.started <- conn.PgConn().PID() })
	}
	return ctx
}

func (*childCancelTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tracer *childCancelTracer) releaseA() {
	tracer.releaseOnce.Do(func() { close(tracer.release) })
}

// childCancelFixture is the planned parent of
// TestPhase61BlueprintAndTransactionalDependencyGateIntegration: SUB-1 merged,
// SUB-2 depending on SUB-1, and SUB-3 depending on SUB-2 only when edge is set.
type childCancelFixture struct {
	st                     *Store
	ctx                    context.Context
	workspace              string
	parent, sub1, sub2, s3 core.Task
}

func newChildCancelFixture(t *testing.T, edge bool) childCancelFixture {
	t.Helper()
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	workspace := "childcancel-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(context.Background(), workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{
		Workspace: workspace,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}); err != nil {
		t.Fatal(err)
	}
	parent := core.Task{
		ID: core.NewTaskID(), Workspace: workspace, Title: "Blueprint", Repo: "conveyor",
		BaseBranch: "main", Branch: "conveyor/task-" + core.NewTaskID(),
		State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(),
	}
	if err = st.CreateTask(ctx, parent); err != nil {
		t.Fatal(err)
	}
	sub3DependsOn := []string{}
	if edge {
		sub3DependsOn = []string{"SUB-2"}
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: parent.ID, Content: "blueprint", Acceptance: core.JSONPayload([]any{}),
		Decomposition: core.JSONPayload([]core.BlueprintDecompositionItem{
			{ID: "SUB-1", Repo: "conveyor", Summary: "persistence", DependsOn: []string{}},
			{ID: "SUB-2", Repo: "conveyor", Summary: "runtime", DependsOn: []string{"SUB-1"}},
			{ID: "SUB-3", Repo: "conveyor", Summary: "ui", DependsOn: sub3DependsOn},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	children, err := st.ApproveSpecVersionAndMaterialize(ctx, parent.ID, spec.Version)
	if err != nil || len(children) != 3 {
		t.Fatalf("children=%+v err=%v", children, err)
	}
	bySub := map[string]core.Task{}
	for _, child := range children {
		bySub[child.OriginSubID] = child
	}
	var edges int
	if err = st.pool.QueryRow(ctx, `SELECT count(*) FROM task_dependencies
		WHERE workspace_id=$1 AND task_id=$2 AND depends_on_task_id=$3`,
		workspace, bySub["SUB-3"].ID, bySub["SUB-2"].ID).Scan(&edges); err != nil {
		t.Fatal(err)
	}
	if want := map[bool]int{true: 1, false: 0}[edge]; edges != want {
		t.Fatalf("SUB-3 -> SUB-2 edges=%d, want %d", edges, want)
	}
	transitionPhase61TaskToMerged(t, ctx, st, bySub["SUB-1"].ID)
	return childCancelFixture{st: st, ctx: ctx, workspace: workspace, parent: parent,
		sub1: bySub["SUB-1"], sub2: bySub["SUB-2"], s3: bySub["SUB-3"]}
}

// childCancelRun holds A (a lifecycle cancellation of SUB-2) at its
// dependent-list query, starts B (cancelSub3), observes from a third
// connection that B waits on A, and releases A. It returns both results and
// the wait event B showed while A was held.
func childCancelRun(t *testing.T, fx childCancelFixture, cancelSub3 func(context.Context, *Store) error) (errA, errB error, wait string) {
	t.Helper()
	tracer := newChildCancelTracer(fx.sub2.ID)
	poolConfig := fx.st.pool.Config()
	poolConfig.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(fx.ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	instrumented := newStore(pool)
	runCtx, stop := context.WithTimeout(fx.ctx, 30*time.Second)
	var wg sync.WaitGroup
	// Cleanup runs last-in first-out: release A and stop both contexts, wait
	// for both goroutines, then close the dedicated pool, even after a failure.
	t.Cleanup(instrumented.Close)
	t.Cleanup(wg.Wait)
	t.Cleanup(func() { tracer.releaseA(); stop() })

	doneA, doneB := make(chan error, 1), make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, cancelErr := taskops.New(instrumented).Perform(context.WithValue(runCtx, childCancelLabel{}, "A"), fx.sub2.ID, taskops.Command{Kind: core.TaskCancel})
		doneA <- cancelErr
	}()
	var pidA, pidB uint32
	select {
	case pidA = <-tracer.held:
	case cancelErr := <-doneA:
		t.Fatalf("A finished before its dependent-list query: %v", cancelErr)
	case <-runCtx.Done():
		t.Fatalf("A never reached its dependent-list query: %v", runCtx.Err())
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		doneB <- cancelSub3(context.WithValue(runCtx, childCancelLabel{}, "B"), instrumented)
	}()
	select {
	case pidB = <-tracer.started:
	case cancelErr := <-doneB:
		t.Fatalf("B finished before its first statement was traced: %v", cancelErr)
	case <-runCtx.Done():
		t.Fatalf("B never started: %v", runCtx.Err())
	}
	wait = awaitChildCancelBlocked(t, runCtx, fx.st.pool, pidB, pidA, doneB)
	t.Logf("B pid %d waits on A pid %d (%s); releasing A", pidB, pidA, wait)
	tracer.releaseA()
	for range 2 {
		select {
		case errA = <-doneA:
		case errB = <-doneB:
		case <-runCtx.Done():
			t.Fatalf("cancellations did not finish after A was released: %v", runCtx.Err())
		}
	}
	return errA, errB, wait
}

// awaitChildCancelBlocked polls pg_blocking_pids until waiter is blocked by
// holder, within the run's deadline, and returns the waiter's wait event.
func awaitChildCancelBlocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, waiter, holder uint32, done <-chan error) string {
	t.Helper()
	for {
		select {
		case cancelErr := <-done:
			t.Fatalf("B finished without waiting on A: %v", cancelErr)
		case <-ctx.Done():
			t.Fatalf("B never waited on A: %v", ctx.Err())
		default:
		}
		var blocked bool
		var waitType, waitEvent string
		if err := pool.QueryRow(ctx, `SELECT $2::integer = ANY(pg_blocking_pids($1::integer)),
			COALESCE(wait_event_type,''), COALESCE(wait_event,'')
			FROM pg_stat_activity WHERE pid=$1::integer`, int64(waiter), int64(holder)).Scan(&blocked, &waitType, &waitEvent); err != nil {
			t.Fatalf("observe B: %v", err)
		}
		// The activity snapshot can precede pg_blocking_pids observing the lock.
		if blocked && waitType != "" && waitEvent != "" {
			return waitType + "/" + waitEvent
		}
		time.Sleep(time.Millisecond)
	}
}

func requireChildCancelCommitted(t *testing.T, who string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("cancellation %s: %v (store.ErrRetryable, the SQLSTATE 40P01 deadlock translation: %v)", who, err, errors.Is(err, store.ErrRetryable))
	}
}

func childCancelEventCount(t *testing.T, fx childCancelFixture, taskID, kind, to string) int {
	t.Helper()
	var count int
	if err := fx.st.pool.QueryRow(fx.ctx, `SELECT count(*) FROM events
		WHERE workspace_id=$1 AND task_id=$2 AND kind=$3 AND ($4='' OR payload_json->>'to'=$4)`,
		fx.workspace, taskID, kind, to).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// requireChildCancelState checks each task's state and that its activity
// columns name its newest ledger event by (at, id) (store.go
// refreshTaskActivityColumns; component-persistence invariant 5).
func requireChildCancelState(t *testing.T, fx childCancelFixture, want map[string]core.TaskState) {
	t.Helper()
	for id, state := range want {
		var got string
		var matches bool
		if err := fx.st.pool.QueryRow(fx.ctx, `SELECT t.state,
			t.last_event_at=e.at AND t.last_event_id=e.id
			FROM tasks t
			JOIN LATERAL (SELECT at,id FROM events WHERE task_id=t.id ORDER BY at DESC,id DESC LIMIT 1) e ON true
			WHERE t.workspace_id=$1 AND t.id=$2`, fx.workspace, id).Scan(&got, &matches); err != nil {
			t.Fatalf("task %s: %v", id, err)
		}
		if core.TaskState(got) != state {
			t.Fatalf("task %s state=%s, want %s", id, got, state)
		}
		if !matches {
			t.Fatalf("task %s last_event_at/last_event_id do not name its newest event", id)
		}
	}
}

// Two lifecycle cancellations of children of one planned parent both commit
// when they overlap, with and without a dependency between the children. A
// holds after its child writes, the point where the base held the parent's
// FOR KEY SHARE from the foreign-key check of its repeat child update; B then
// waits on A. On the base B waited on the parent row and the two formed a
// deadlock. With one lock order, B waits on the parent's task-operation lock
// before it writes its own child row (component-persistence invariant 7;
// component-task-lifecycle invariants 8 and 50; req-task-lifecycle-and-queue
// REQ-8).
func TestBlueprintChildConcurrentCancellationIntegration(t *testing.T) {
	for _, tc := range []struct {
		name string
		edge bool
	}{
		{name: "dependent sibling", edge: true},
		{name: "independent sibling", edge: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newChildCancelFixture(t, tc.edge)
			errA, errB, wait := childCancelRun(t, fx, func(ctx context.Context, st *Store) error {
				_, err := taskops.New(st).Perform(ctx, fx.s3.ID, taskops.Command{Kind: core.TaskCancel})
				return err
			})
			requireChildCancelCommitted(t, "A of SUB-2", errA)
			requireChildCancelCommitted(t, "B of SUB-3", errB)
			if wait != "Lock/advisory" {
				t.Fatalf("B waited on %s, want the parent's task-operation lock (Lock/advisory)", wait)
			}
			wantUnsatisfiable := map[bool]int{true: 1, false: 0}[tc.edge]
			if got := childCancelEventCount(t, fx, fx.s3.ID, "task.dependency_unsatisfiable", ""); got != wantUnsatisfiable {
				t.Fatalf("SUB-3 task.dependency_unsatisfiable=%d, want %d", got, wantUnsatisfiable)
			}
			if got := childCancelEventCount(t, fx, fx.parent.ID, "task.state_changed", "closed"); got != 1 {
				t.Fatalf("parent terminal task.state_changed=%d, want 1", got)
			}
			if got := childCancelEventCount(t, fx, fx.parent.ID, "blueprint.closed", ""); got != 1 {
				t.Fatalf("parent blueprint.closed=%d, want 1", got)
			}
			requireChildCancelState(t, fx, map[string]core.TaskState{
				fx.parent.ID: core.TaskClosed, fx.sub1.ID: core.TaskMerged,
				fx.sub2.ID: core.TaskClosed, fx.s3.ID: core.TaskClosed,
			})
		})
	}
}

// An operator intervention cancellation of a child takes the parent's
// task-operation lock before its child row, in the same order as a lifecycle
// cancellation, so it waits on an overlapping sibling cancellation at that
// lock. It still closes no parent inline; the close reconciliation does, once.
func TestBlueprintChildMixedCancellationLockOrderIntegration(t *testing.T) {
	fx := newChildCancelFixture(t, true)
	errA, errB, wait := childCancelRun(t, fx, func(ctx context.Context, st *Store) error {
		_, err := taskops.New(st).Cancel(ctx, core.Intervention{TaskID: fx.s3.ID, Action: core.InterventionCancel, ReasonCode: "obsolete"})
		return err
	})
	requireChildCancelCommitted(t, "A of SUB-2", errA)
	requireChildCancelCommitted(t, "B of SUB-3", errB)
	if wait != "Lock/advisory" {
		t.Fatalf("intervention cancellation waited on %s, want the parent's task-operation lock (Lock/advisory)", wait)
	}
	if got := childCancelEventCount(t, fx, fx.s3.ID, "task.dependency_unsatisfiable", ""); got != 1 {
		t.Fatalf("SUB-3 task.dependency_unsatisfiable=%d, want 1", got)
	}
	if got := childCancelEventCount(t, fx, fx.s3.ID, "task.cancelled", ""); got != 1 {
		t.Fatalf("SUB-3 task.cancelled=%d, want 1", got)
	}
	if got := childCancelEventCount(t, fx, fx.parent.ID, "blueprint.closed", ""); got != 0 {
		t.Fatalf("parent blueprint.closed=%d before reconciliation, want 0", got)
	}
	requireChildCancelState(t, fx, map[string]core.TaskState{
		fx.parent.ID: core.TaskQueued, fx.sub2.ID: core.TaskClosed, fx.s3.ID: core.TaskClosed,
	})
	if closed, err := fx.st.ReconcileBlueprintClosures(fx.ctx); err != nil || closed != 1 {
		t.Fatalf("reconciled closures=%d err=%v, want 1", closed, err)
	}
	if got := childCancelEventCount(t, fx, fx.parent.ID, "task.state_changed", "closed"); got != 1 {
		t.Fatalf("parent terminal task.state_changed=%d, want 1", got)
	}
	if got := childCancelEventCount(t, fx, fx.parent.ID, "blueprint.closed", ""); got != 1 {
		t.Fatalf("parent blueprint.closed=%d, want 1", got)
	}
	requireChildCancelState(t, fx, map[string]core.TaskState{fx.parent.ID: core.TaskClosed})
}
