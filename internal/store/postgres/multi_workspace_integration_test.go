package postgres

import (
	"context"
	"errors"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestMultiWorkspaceIsolationIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	root := store.WithActor(context.Background(), store.SystemActor())
	st, err := Open(root, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	suffix := core.NewTaskID()
	ids := []string{"isolation-a-" + suffix, "isolation-b-" + suffix}
	for i, id := range ids {
		cfg := isolationConfig(id)
		if _, err := st.CreateWorkspace(store.WithActor(root, store.Actor{ID: "test", Role: core.ActorHuman}), id, []string{"Alpha ", "Beta "}[i]+suffix, cfg); err != nil {
			t.Fatal(err)
		}
	}
	ctxA, ctxB := store.WithWorkspace(root, ids[0]), store.WithWorkspace(root, ids[1])
	taskA, taskB := isolationTask(ids[0], "a-"+suffix), isolationTask(ids[1], "b-"+suffix)
	taskA.IntakeKey, taskB.IntakeKey = "shared-key", "shared-key"
	if err := st.CreateTask(ctxA, taskA); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(ctxB, taskB); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.GetTaskByIntakeKey(ctxA, "shared-key"); err != nil || !ok {
		t.Fatalf("workspace A intake ok=%t err=%v", ok, err)
	}
	if _, err := st.GetTask(ctxA, taskB.ID); err == nil {
		t.Fatal("workspace A read workspace B task")
	}
	if tasks, err := st.ListTasks(ctxB); err != nil || len(tasks) != 1 || tasks[0].ID != taskB.ID {
		t.Fatalf("workspace B tasks=%+v err=%v", tasks, err)
	}
	for _, item := range []struct {
		ctx  context.Context
		task core.Task
	}{
		{ctx: ctxA, task: taskA},
		{ctx: ctxB, task: taskB},
	} {
		lifecycle := core.GitHubLifecycle{TaskID: item.task.ID, Repository: "acme/api", SpecVersion: 1}
		if err := st.QueueGitHubLifecycle(item.ctx, lifecycle); err != nil {
			t.Fatal(err)
		}
		lifecycle, _, _ = st.GetGitHubLifecycle(item.ctx, item.task.ID)
		lifecycle.State, lifecycle.IssueNumber = core.GitHubPublicationPublished, 42
		lifecycle.IssueURL = "https://github.com/acme/api/issues/42"
		if err := st.UpdateGitHubLifecycle(item.ctx, lifecycle); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := st.GetGitHubLifecycle(ctxA, taskB.ID); err != nil || ok {
		t.Fatalf("workspace A lifecycle read workspace B ok=%t err=%v", ok, err)
	}

	if err := st.AppendEvent(ctxA, core.Event{TaskID: taskA.ID, Kind: "test.event"}); err != nil {
		t.Fatal(err)
	}
	if events, err := st.ListEvents(ctxB, taskA.ID); err != nil || len(events) != 0 {
		t.Fatalf("cross-workspace events=%+v err=%v", events, err)
	}
	artifact, err := st.CreateArtifact(ctxA, core.Artifact{Name: "a.txt", ContentType: "text/plain", TaskID: taskA.ID}, []byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	if resolved, content, err := st.GetArtifact(ctxA, artifact.ID); err != nil || resolved.TaskID != taskA.ID || string(content) != "a" {
		t.Fatalf("authorized task artifact=%+v content=%q err=%v", resolved, content, err)
	}
	if _, _, err := st.GetArtifact(ctxB, artifact.ID); err == nil {
		t.Fatal("workspace B read workspace A artifact")
	}
	job := core.Job{ID: "job-" + suffix, TaskID: taskA.ID, Stage: core.StageImplement, State: core.JobPending, StartedAt: time.Now()}
	if err := st.CreateJob(ctxA, job); err != nil {
		t.Fatal(err)
	}
	jobB := core.Job{ID: "job-b-" + suffix, TaskID: taskB.ID, Stage: core.StageImplement, State: core.JobPending, StartedAt: time.Now()}
	if err := st.CreateJob(ctxB, jobB); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctxB, core.WorkOrder{ID: "wrong-workspace-" + suffix, TaskID: taskA.ID, JobID: job.ID, Stage: core.StageImplement}); err == nil {
		t.Fatal("cross-workspace work order succeeded")
	}
	if err := storetest.For(st).CreateWorkOrder(ctxA, core.WorkOrder{ID: "wrong-task-" + suffix, TaskID: taskA.ID, JobID: jobB.ID, Stage: core.StageImplement}); err == nil {
		t.Fatal("work order linked a task to another task's job")
	}
	if err := storetest.For(st).CreateWorkOrder(ctxA, core.WorkOrder{ID: "wrong-stage-" + suffix, TaskID: taskA.ID, JobID: job.ID, Stage: core.StageReview}); err == nil {
		t.Fatal("work order linked a job at the wrong stage")
	}
	order := core.WorkOrder{ID: job.ID, TaskID: taskA.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}
	if err := storetest.For(st).CreateWorkOrder(ctxA, order); err != nil {
		t.Fatal(err)
	}
	if orders, err := st.ListWorkOrders(ctxB); err != nil || len(orders) != 0 {
		t.Fatalf("cross-workspace orders=%+v err=%v", orders, err)
	}

	cfgA := isolationConfig(ids[0])
	cfgA.MaxBounces = 3
	if _, err := st.UpdateWorkspaceConfig(store.WithActor(ctxA, store.Actor{ID: "test", Role: core.ActorHuman}), 1, cfgA); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.WorkspaceConfig(ctxA); a.Version != 2 {
		t.Fatalf("workspace A version=%d", a.Version)
	}
	if b, _ := st.WorkspaceConfig(ctxB); b.Version != 1 {
		t.Fatalf("workspace B version=%d", b.Version)
	}
}

func TestTaskLockSerializesWithinWorkspaceIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	root := store.WithActor(context.Background(), store.SystemActor())
	st, err := Open(root, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := store.WithWorkspace(root, "lock-workspace")
	entered, release, done := make(chan int, 2), make(chan struct{}), make(chan error, 2)
	go func() {
		done <- st.WithTaskSideEffectLock(ctx, "same-task", func(context.Context) error {
			entered <- 1
			<-release
			return nil
		})
	}()
	if first := <-entered; first != 1 {
		t.Fatalf("first entrant=%d", first)
	}
	otherWorkspace := make(chan error, 1)
	go func() {
		otherWorkspace <- st.WithTaskSideEffectLock(store.WithWorkspace(root, "other-workspace"), "same-task", func(context.Context) error {
			return nil
		})
	}()
	select {
	case err := <-otherWorkspace:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("another workspace was blocked by the task lock")
	}
	go func() {
		done <- st.WithTaskSideEffectLock(ctx, "same-task", func(context.Context) error {
			entered <- 2
			return nil
		})
	}()
	select {
	case second := <-entered:
		t.Fatalf("second callback entered before release: %d", second)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if second := <-entered; second != 2 {
		t.Fatalf("second entrant=%d", second)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestTaskSideEffectLockAllowsNestedLifecycleTransitionIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	root := store.WithActor(context.Background(), store.SystemActor())
	st, err := Open(root, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workspaceID := "nested-lock-" + core.NewTaskID()
	if _, err = st.CreateWorkspace(
		store.WithActor(root, store.Actor{ID: "test", Role: core.ActorHuman}),
		workspaceID,
		"Nested lock "+workspaceID,
		isolationConfig(workspaceID),
	); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(store.WithWorkspace(root, workspaceID), 2*time.Second)
	defer cancel()
	task := isolationTask(workspaceID, "merge-"+core.NewTaskID())
	task.State = core.TaskApproved
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}

	err = st.WithTaskSideEffectLock(ctx, task.ID, func(lockedCtx context.Context) error {
		_, transitionErr := taskops.New(st).Perform(lockedCtx, task.ID, taskops.Command{
			Kind: core.TaskMergeConfirm, ProjectStages: true,
		})
		return transitionErr
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != core.TaskMerged {
		t.Fatalf("state=%s want=%s", current.State, core.TaskMerged)
	}
}

// TestTaskSideEffectLockKeepsItsSessionOutOfThePoolIntegration proves the
// session that holds a task's side-effect lock serves no other pool borrower
// while the callback runs, and returns to the pool only without the lock
// (component-persistence rule 3). A second session sees the lock held even
// when its owner went back to the pool, so the test also borrows every other
// connection of a two-slot pool and compares backend PIDs.
func TestTaskSideEffectLockKeepsItsSessionOutOfThePoolIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	root := store.WithActor(context.Background(), store.SystemActor())
	st, err := Open(root, databaseURL, WithMaxConns(2))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if size := st.pool.Stat().MaxConns(); size != 2 {
		t.Fatalf("pool size=%d, want 2: CONVEYOR_TEST_DATABASE_URL must not set pool_max_conns", size)
	}
	probe, err := pgxpool.New(root, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(probe.Close)
	workspaceID := "pinned-lock-" + core.NewTaskID()
	if _, err = st.CreateWorkspace(store.WithActor(root, store.Actor{ID: "test", Role: core.ActorHuman}), workspaceID, "Pinned lock "+workspaceID, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	workspaceCtx := store.WithWorkspace(root, workspaceID)

	backendPID := func(t *testing.T, ctx context.Context, conn *pgxpool.Conn) (pid uint32) {
		t.Helper()
		if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatalf("read a backend PID: %v", err)
		}
		return pid
	}
	// drain borrows both pool slots and returns their connections.
	drain := func(t *testing.T, ctx context.Context) [2]*pgxpool.Conn {
		t.Helper()
		var conns [2]*pgxpool.Conn
		for i := range conns {
			conn, err := st.pool.Acquire(ctx)
			if err != nil {
				t.Fatalf("borrow pool slot %d: %v", i+1, err)
			}
			t.Cleanup(conn.Release)
			conns[i] = conn
		}
		return conns
	}
	t.Run("prewarm", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(workspaceCtx, 5*time.Second)
		defer cancel()
		drain(t, ctx)
	})

	errCallback, errPanic := errors.New("callback failed"), errors.New("callback panicked")
	for _, exit := range []struct {
		name  string
		err   error
		panic error
	}{{name: "success"}, {name: "error", err: errCallback}, {name: "panic", panic: errPanic}} {
		t.Run(exit.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(workspaceCtx, 5*time.Second)
			defer cancel()
			task := isolationTask(workspaceID, "pinned-"+core.NewTaskID())
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			key := "conveyor:task-operation:" + workspaceID + ":" + task.ID
			prober, err := probe.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer prober.Release()
			tryLock := func(phase string) (locked bool) {
				t.Helper()
				if err := prober.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, key).Scan(&locked); err != nil {
					t.Fatalf("%s: try the lock of %s: %v", phase, key, err)
				}
				if locked {
					var unlocked bool
					if err := prober.QueryRow(ctx, `SELECT pg_advisory_unlock(hashtext($1))`, key).Scan(&unlocked); err != nil || !unlocked {
						t.Fatalf("%s: release the probe's lock of %s: unlocked=%v err=%v", phase, key, unlocked, err)
					}
				}
				return locked
			}

			var owner uint32
			callback := func(lockedCtx context.Context) error {
				// A bigint advisory key shows its high half in classid, its low
				// half in objid, and objsubid 1.
				if err := prober.QueryRow(ctx, `SELECT coalesce(max(pid), 0) FROM pg_locks
					WHERE locktype='advisory' AND granted AND objsubid=1
					AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
					AND classid::bigint=((hashtext($1)::bigint >> 32) & 4294967295)
					AND objid::bigint=(hashtext($1)::bigint & 4294967295)`, key).Scan(&owner); err != nil {
					t.Fatalf("read the holder of %s: %v", key, err)
				}
				if owner == 0 {
					t.Fatalf("no session holds the lock of %s while the callback runs", key)
				}
				// The original context names no owner, so this read uses the pool.
				if _, err := st.ListEvents(ctx, task.ID); err != nil {
					t.Fatalf("store read while the lock is held: %v", err)
				}
				other, err := st.pool.Acquire(ctx)
				if err != nil {
					t.Fatalf("borrow the other pool slot: %v", err)
				}
				defer other.Release()
				borrowed := append([]*pgxpool.Conn{other}, st.pool.AcquireAllIdle(ctx)...)
				for _, conn := range borrowed[1:] {
					defer conn.Release()
				}
				for _, conn := range borrowed {
					if pid := backendPID(t, ctx, conn); pid == owner {
						t.Fatalf("the pool lent the lock owner's session %d while the callback runs", owner)
					}
					if _, err := db.New(conn).GetTask(ctx, db.GetTaskParams{ID: task.ID, WorkspaceID: workspaceID}); err != nil {
						t.Fatalf("read on the borrowed connection: %v", err)
					}
				}
				if stat := st.pool.Stat(); len(borrowed) != 1 || stat.AcquiredConns() != 2 || stat.IdleConns() != 0 {
					t.Fatalf("while the callback runs: borrowed=%d acquired=%d idle=%d, want 1, 2, and 0", len(borrowed), stat.AcquiredConns(), stat.IdleConns())
				}
				conn, ok := lockedCtx.Value(sideEffectConnKey{}).(*pgxpool.Conn)
				if !ok {
					t.Fatal("the callback context carries no lock connection")
				}
				if pid := backendPID(t, ctx, conn); pid != owner {
					t.Fatalf("nested work runs on session %d, but session %d holds the lock", pid, owner)
				}
				if tryLock("while the callback runs") {
					t.Fatalf("another session took the lock of %s while the callback runs", key)
				}
				if exit.panic != nil {
					panic(exit.panic)
				}
				return exit.err
			}
			err, recovered := func() (err error, recovered any) {
				defer func() { recovered = recover() }()
				return st.WithTaskSideEffectLock(ctx, task.ID, callback), nil
			}()
			if exit.panic != nil {
				if recovered != any(exit.panic) {
					t.Fatalf("recovered %v, want %v", recovered, exit.panic)
				}
			} else if recovered != nil || !errors.Is(err, exit.err) {
				t.Fatalf("lock result err=%v panic=%v, want %v", err, recovered, exit.err)
			}

			var held int
			if err := prober.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND pid=$1`, int64(owner)).Scan(&held); err != nil {
				t.Fatalf("read the owner's locks after the callback: %v", err)
			}
			if held != 0 {
				t.Fatalf("session %d still holds %d advisory locks after the callback", owner, held)
			}
			if !tryLock("after the callback") {
				t.Fatalf("the lock of %s is not free after the callback", key)
			}
			returned := false
			for _, conn := range drain(t, ctx) {
				if backendPID(t, ctx, conn) != owner {
					continue
				}
				returned = true
				if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid()`).Scan(&held); err != nil {
					t.Fatalf("read the returned session's locks: %v", err)
				}
				if held != 0 {
					t.Fatalf("session %d returned to the pool with %d advisory locks", owner, held)
				}
			}
			// A session that did not return was closed. The server ends its
			// backend a moment after the client closes the connection.
			for alive := !returned; alive; {
				if err := prober.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid=$1)`, int64(owner)).Scan(&alive); err != nil {
					t.Fatalf("session %d neither returned to the pool nor ended: %v", owner, err)
				}
			}
		})
	}
}

func isolationConfig(workspace string) *config.Config {
	return &config.Config{Workspace: workspace, MaxBounces: 2, Routing: config.Routing{Triage: config.TriageRoute{Model: "gpt", Timeout: time.Minute, TimeoutText: "1m"}, Stages: map[string]config.StageRoute{"spec": {Timeout: time.Minute, TimeoutText: "1m", Execution: config.ExecutionInProcess}, "implement": {Timeout: time.Hour, TimeoutText: "1h", Execution: config.ExecutionMCP}, "review": {Timeout: time.Hour, TimeoutText: "1h", Execution: config.ExecutionMCP}}}, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo.git", Base: "main"}}}
}
func isolationTask(workspace, id string) core.Task {
	return core.Task{ID: id, Workspace: workspace, Source: "test", Title: "Isolation", Level: core.L2, Repo: "repo", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskAwaiting, CreatedAt: time.Now()}
}
