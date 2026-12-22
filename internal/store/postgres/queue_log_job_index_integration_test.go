package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/logtest"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/pglog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The job index on PostgreSQL (component-durable-queue, The job index;
// req-quiet-idle-runtime AC-5.1, AC-5.2). These run in the CI PostgreSQL
// store shard, which does not run internal/eventlog/pglog. The runtime's
// start on 100,000 finished jobs runs in the daemon shard
// (internal/dispatch/logqueue_integration_test.go).

// isolatedPool opens a pool on a fresh schema; tracer, when set, sees every
// statement.
func isolatedPool(t *testing.T, prefix string, tracer pgx.QueryTracer) (*pgxpool.Pool, string) {
	t.Helper()
	databaseURL := integrationDatabaseURL(t)
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := prefix + "_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})
	return schemaPool(t, databaseURL, schema, tracer), schema
}

func schemaPool(t *testing.T, databaseURL, schema string, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestPglogConformanceIntegration runs the log conformance suite, with its
// job_index_matches_fold case, on pglog. Every case names its own
// workspaces, so the cases share one schema.
func TestPglogConformanceIntegration(t *testing.T) {
	pool, _ := isolatedPool(t, "pglog_conformance", nil)
	if err := pglog.EnsureSchema(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	log := pglog.New(pool)
	logtest.Run(t, func(*testing.T) eventlog.Store { return log })
}

// jobScenario appends job streams in every state, including multiple
// generations, to one workspace.
func jobScenario(t *testing.T, ctx context.Context, log eventlog.Store, ws string) {
	t.Helper()
	base := time.Date(2026, 11, 1, 12, 0, 0, 123456789, time.UTC)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	put := func(key string, expected eventlog.Version, kind string, payload any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ctx, ws, jobindex.StreamFor("demo", key), expected, []eventlog.NewEvent{{Kind: kind, ActorID: "test", ActorRole: "system", Payload: raw, At: at(0)}}); err != nil {
			t.Fatal(err)
		}
	}
	enq := func(key string, v eventlog.Version, scheduled time.Time) {
		put(key, v, jobindex.KindEnqueued, jobindex.EnqueuedPayload{Kind: "demo", Key: key, Args: json.RawMessage(`{"key":"` + key + `"}`), MaxAttempts: 3, ScheduledAt: scheduled})
	}
	claim := func(key string, v eventlog.Version, attempt, minute int) {
		put(key, v, jobindex.KindClaimed, jobindex.ClaimedPayload{Attempt: attempt, Worker: "w", ClaimedAt: at(minute)})
	}
	enq("available", 0, time.Time{})
	enq("scheduled-enqueue", 0, base.Add(24*time.Hour))
	enq("retried", 0, time.Time{})
	claim("retried", 1, 1, 1)
	put("retried", 2, jobindex.KindFailed, jobindex.OutcomePayload{Attempt: 1, Error: "boom", NextAt: at(2)})
	enq("snoozed", 0, time.Time{})
	claim("snoozed", 1, 1, 1)
	put("snoozed", 2, jobindex.KindSnoozed, jobindex.OutcomePayload{Attempt: 1, Until: at(3)})
	enq("rescued", 0, time.Time{})
	claim("rescued", 1, 1, 1)
	put("rescued", 2, jobindex.KindRescued, jobindex.OutcomePayload{Attempt: 1, Error: "rescued", NextAt: at(4)})
	enq("running", 0, time.Time{})
	claim("running", 1, 1, 5)
	enq("completed", 0, time.Time{})
	claim("completed", 1, 1, 1)
	put("completed", 2, jobindex.KindCompleted, jobindex.OutcomePayload{Attempt: 1})
	enq("discarded", 0, time.Time{})
	claim("discarded", 1, 3, 1)
	put("discarded", 2, jobindex.KindDiscarded, jobindex.OutcomePayload{Attempt: 3, Error: "fatal"})
	enq("generations", 0, time.Time{})
	claim("generations", 1, 1, 1)
	put("generations", 2, jobindex.KindCompleted, jobindex.OutcomePayload{Attempt: 1})
	enq("generations", 3, time.Time{})
	claim("generations", 4, 1, 2)
	put("generations", 5, jobindex.KindFailed, jobindex.OutcomePayload{Attempt: 1, Error: "boom", NextAt: at(3)})
	claim("generations", 6, 2, 3)
	put("generations", 7, jobindex.KindDiscarded, jobindex.OutcomePayload{Attempt: 2, Error: "fatal"})
	enq("generations", 8, time.Time{})
	if _, err := log.Append(ctx, ws, "job/odd:note", eventlog.ExpectNew, []eventlog.NewEvent{{Kind: "note"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ctx, ws, "task/not-a-job", eventlog.ExpectNew, []eventlog.NewEvent{{Kind: "task.created"}}); err != nil {
		t.Fatal(err)
	}
}

// assertIndexMatchesFold checks every stream of the workspaces: a job
// stream's row equals a full fold, and no other stream has a row.
func assertIndexMatchesFold(t *testing.T, ctx context.Context, pool *pgxpool.Pool, log *pglog.Store, workspaces ...string) {
	t.Helper()
	for _, ws := range workspaces {
		rows, err := pool.Query(ctx, `SELECT stream_id FROM event_log_streams WHERE workspace_id = $1 AND version > 0 ORDER BY stream_id`, ws)
		if err != nil {
			t.Fatal(err)
		}
		var streams []string
		for rows.Next() {
			var stream string
			if err := rows.Scan(&stream); err != nil {
				t.Fatal(err)
			}
			streams = append(streams, stream)
		}
		rows.Close()
		jobs := 0
		for _, name := range streams {
			stream := eventlog.StreamID(name)
			row, ok, err := log.JobIndexRow(ctx, ws, stream)
			if err != nil {
				t.Fatal(err)
			}
			if !jobindex.IsJobStream(stream) {
				if ok {
					t.Fatalf("%s %s is not a job stream but has row %+v", ws, stream, row)
				}
				continue
			}
			jobs++
			events, err := log.Read(ctx, ws, stream, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			job, err := jobindex.Fold(ws, stream, events)
			if err != nil {
				t.Fatal(err)
			}
			if want := jobindex.RowOf(job); !ok || !sameIndexRow(row, want) {
				t.Fatalf("%s %s row=%+v (present %v), full fold=%+v", ws, stream, row, ok, want)
			}
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_log_job_index WHERE workspace_id = $1`, ws).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != jobs {
			t.Fatalf("%s has %d index rows for %d job streams", ws, count, jobs)
		}
	}
}

func sameIndexRow(a, b jobindex.Row) bool {
	return a.Workspace == b.Workspace && a.Stream == b.Stream && a.Kind == b.Kind && a.State == b.State &&
		a.Generation == b.Generation && a.Version == b.Version && a.NextAt.Equal(b.NextAt) && a.ClaimedAt.Equal(b.ClaimedAt)
}

// TestMigration155FillsJobIndexIntegration: a schema at version 154 holds
// job streams in every state, with no index row or a stale one, as before
// the upgrade. Migration 155 fills one row per job stream equal to a full
// fold; a rerun of the fill writes the same rows and never moves a newer
// row back.
func TestMigration155FillsJobIndexIntegration(t *testing.T) {
	pool, _ := isolatedPool(t, "migration_v155", nil)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if err := migrateControlPlaneToVersion(ctx, pool, 154); err != nil {
		t.Fatalf("migrate to 154: %v", err)
	}
	log := pglog.New(pool)
	first, second := "fill-a-"+core.NewTaskID(), "fill-b-"+core.NewTaskID()
	jobScenario(t, ctx, log, first)
	jobScenario(t, ctx, log, second)
	// Before 155 no binary wrote the index: drop every row, and leave one
	// stale row behind as a partial earlier attempt would.
	if _, err := pool.Exec(ctx, `DELETE FROM event_log_job_index`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO event_log_job_index (workspace_id, stream_id, kind, state, generation, version) VALUES ($1, 'job/demo:completed', 'demo', 'available', 1, 1)`, first); err != nil {
		t.Fatal(err)
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_log`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate through 155: %v", err)
	}
	var applied bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conveyor_schema_migrations WHERE version = 155 AND name = '155_event_log_job_index.sql')`).Scan(&applied); err != nil || !applied {
		t.Fatalf("migration 155 recorded=%v err=%v", applied, err)
	}
	assertIndexMatchesFold(t, ctx, pool, log, first, second)
	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_log`).Scan(&after); err != nil || after != events {
		t.Fatalf("event_log rows %d -> %d err=%v: the fill must not write events", events, after, err)
	}
	_, unfinished, err := log.UnfinishedJobs(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, row := range unfinished {
		names = append(names, string(row.Stream)+"="+string(row.State))
	}
	sort.Strings(names)
	want := []string{"job/demo:available=available", "job/demo:generations=available", "job/demo:rescued=scheduled", "job/demo:retried=scheduled", "job/demo:running=running", "job/demo:scheduled-enqueue=scheduled", "job/demo:snoozed=scheduled"}
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Fatalf("unfinished after fill=%v, want %v", names, want)
	}

	// A rerun writes the same rows and never moves a newer row back.
	if _, err := pool.Exec(ctx, `UPDATE event_log_job_index SET version = 999, state = 'completed' WHERE workspace_id = $1 AND stream_id = 'job/demo:available'`, second); err != nil {
		t.Fatal(err)
	}
	if _, err := pglog.FillJobIndex(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if row, _, _ := log.JobIndexRow(ctx, second, "job/demo:available"); row.Version != 999 {
		t.Fatalf("fill moved a newer row back to %+v", row)
	}
	assertIndexMatchesFold(t, ctx, pool, log, first)
}

// TestJobIndexSharesTheAppendTransactionIntegration: an enqueue inside a
// caller's transaction that rolls back leaves neither event nor row; the
// committed enqueue writes both; a suppressed duplicate enqueue writes
// neither; and every runtime outcome append keeps the row equal to a fold.
func TestJobIndexSharesTheAppendTransactionIntegration(t *testing.T) {
	pool, _ := isolatedPool(t, "job_index_tx", nil)
	ctx := t.Context()
	if err := pglog.EnsureSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	log := pglog.New(pool)
	ws := "tx-" + core.NewTaskID()
	stream := logqueue.StreamFor("demo", "k")
	enqueue := func(ctx context.Context) bool {
		t.Helper()
		inserted, err := logqueue.Enqueue(ctx, log, ws, "demo", "k", map[string]string{"key": "k"}, 3, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return inserted
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !enqueue(pglog.WithTx(ctx, tx)) {
		t.Fatal("enqueue inside the transaction was not inserted")
	}
	if row, ok, err := log.JobIndexRow(pglog.WithTx(ctx, tx), ws, stream); err != nil || !ok || row.State != jobindex.StateAvailable {
		t.Fatalf("row inside the transaction=%+v ok=%v err=%v", row, ok, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if head, _ := log.Head(ctx, ws, stream); head != 0 {
		t.Fatalf("head after rollback=%d", head)
	}
	if _, ok, err := log.JobIndexRow(ctx, ws, stream); err != nil || ok {
		t.Fatalf("row after rollback ok=%v err=%v, want none", ok, err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !enqueue(pglog.WithTx(ctx, tx)) {
		t.Fatal("enqueue was not inserted")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if enqueue(ctx) {
		t.Fatal("a duplicate enqueue of an active job was inserted")
	}
	if row, ok, _ := log.JobIndexRow(ctx, ws, stream); !ok || row.Version != 1 || row.Generation != 1 {
		t.Fatalf("row after a suppressed enqueue=%+v", row)
	}

	// The runtime's claim, retry, and completion keep the row on the fold.
	attempts := 0
	rt := logqueue.NewRuntime(log, logqueue.Options{Workspaces: []string{ws}})
	done := make(chan struct{})
	rt.Register(queue.Registration{Kind: "demo", Handle: func(context.Context, queue.Job) error {
		attempts++
		if attempts == 1 {
			return fmt.Errorf("first attempt fails")
		}
		if attempts == 2 {
			return &queue.SnoozeError{Duration: 10 * time.Millisecond}
		}
		close(done)
		return nil
	}, RetryDelay: func(int) time.Duration { return 10 * time.Millisecond }})
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the job did not complete")
	}
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rt.Stop(stop); err != nil {
		t.Fatal(err)
	}
	row, _, _ := log.JobIndexRow(ctx, ws, stream)
	events, _ := log.Read(ctx, ws, stream, 0, 0)
	job, _ := jobindex.Fold(ws, stream, events)
	if !sameIndexRow(row, jobindex.RowOf(job)) || row.State != jobindex.StateCompleted {
		t.Fatalf("row after outcomes=%+v, fold=%+v", row, jobindex.RowOf(job))
	}
}

// TestRepairJobIndexRebuildsStaleRowsIntegration: rows that an older
// binary left missing or behind are rebuilt by RepairJobIndex, which then
// finds nothing to repair.
func TestRepairJobIndexRebuildsStaleRowsIntegration(t *testing.T) {
	pool, _ := isolatedPool(t, "job_index_repair", nil)
	ctx := t.Context()
	if err := pglog.EnsureSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	log := pglog.New(pool)
	ws := "repair-" + core.NewTaskID()
	jobScenario(t, ctx, log, ws)
	if _, err := pool.Exec(ctx, `DELETE FROM event_log_job_index WHERE workspace_id = $1 AND stream_id = 'job/demo:available'`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE event_log_job_index SET version = 1, state = 'available' WHERE workspace_id = $1 AND stream_id = 'job/demo:completed'`, ws); err != nil {
		t.Fatal(err)
	}
	repaired, err := log.RepairJobIndex(ctx, ws)
	if err != nil || repaired != 2 {
		t.Fatalf("repaired=%d err=%v, want 2", repaired, err)
	}
	assertIndexMatchesFold(t, ctx, pool, log, ws)
	if repaired, err := log.RepairJobIndex(ctx, ws); err != nil || repaired != 0 {
		t.Fatalf("second repair=%d err=%v, want 0", repaired, err)
	}
}

// The rows an append locks, by table: the workspace position first, then the
// stream head. The job index row is written after both.
const (
	logPositionRow = "event_log_positions"
	logHeadRow     = "event_log_streams"
	logIndexRow    = "event_log_job_index"
)

// logLockPhase bounds each wait of the lock tests. A wait polls the server's
// own view of the state it needs, so elapsed time never decides an outcome.
const logLockPhase = 5 * time.Second

// claimFixture is one committed, available job at stream version 1, and the
// claim that moves it to version 2. Its times are whole microseconds in UTC.
type claimFixture struct {
	pool      *pgxpool.Pool
	log       *pglog.Store
	ws        string
	stream    eventlog.StreamID
	claimedAt time.Time
}

func newClaimFixture(t *testing.T, pool *pgxpool.Pool) *claimFixture {
	t.Helper()
	enqueuedAt := time.Date(2026, 11, 1, 12, 0, 0, 123456000, time.UTC)
	f := &claimFixture{pool: pool, log: pglog.New(pool), ws: "claim-" + core.NewTaskID(), stream: jobindex.StreamFor("demo", "k"), claimedAt: enqueuedAt.Add(time.Minute)}
	enqueued := f.event(t, jobindex.KindEnqueued, jobindex.EnqueuedPayload{Kind: "demo", Key: "k", Args: json.RawMessage(`{"key":"k"}`), MaxAttempts: 3}, enqueuedAt)
	if head, err := f.log.Append(t.Context(), f.ws, f.stream, eventlog.ExpectNew, enqueued); err != nil || head != 1 {
		t.Fatalf("seed the job: head=%d err=%v", head, err)
	}
	return f
}

func (f *claimFixture) event(t *testing.T, kind string, payload any, at time.Time) []eventlog.NewEvent {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return []eventlog.NewEvent{{Kind: kind, ActorID: "test", ActorRole: "system", Payload: raw, At: at}}
}

func (f *claimFixture) claim(t *testing.T) []eventlog.NewEvent {
	t.Helper()
	return f.event(t, jobindex.KindClaimed, jobindex.ClaimedPayload{Attempt: 1, Worker: "w", ClaimedAt: f.claimedAt}, f.claimedAt)
}

// logSession is one pinned connection. Its backend PID names it in
// pg_stat_activity and pg_blocking_pids.
type logSession struct {
	name string
	conn *pgx.Conn
	pid  uint32
}

// logStep is one statement, or one append, that a session runs in its open
// transaction and that can wait for a row lock. value and err are set before
// done closes.
type logStep struct {
	session *logSession
	what    string
	done    chan struct{}
	value   int64
	err     error
}

func (s *logStep) finished() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// logLockFixture runs one append against sessions that hold or probe the
// rows it locks.
type logLockFixture struct {
	*claimFixture
	ctx      context.Context
	observer *logSession
	steps    []*logStep
}

func newLogLockFixture(t *testing.T, pool *pgxpool.Pool) *logLockFixture {
	t.Helper()
	// t.Context ends before cleanups run, which would cancel the sessions'
	// transactions before the cleanup below joins them.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	f := &logLockFixture{claimFixture: newClaimFixture(t, pool), ctx: ctx}
	// Registered before any session, so it runs after every session closed.
	t.Cleanup(cancel)
	f.observer = f.session(t, "observer")
	return f
}

// session opens a connection outside the pool, whose size depends on the
// machine. Its cleanup joins the session's steps and closes the connection,
// which rolls back its open transaction.
func (f *logLockFixture) session(t *testing.T, name string) *logSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, logLockPhase)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, f.pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatalf("connect the %s session: %v", name, err)
	}
	s := &logSession{name: name, conn: conn, pid: conn.PgConn().PID()}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), logLockPhase)
		defer cancel()
		for _, step := range f.steps {
			if step.session != s || step.finished() {
				continue
			}
			// Closing the socket ends the statement that still waits.
			_ = s.conn.PgConn().Conn().Close()
			select {
			case <-step.done:
			case <-ctx.Done():
				t.Errorf("%s did not stop: %s", s.name, step.what)
				return
			}
		}
		_ = s.conn.Close(ctx)
	})
	return s
}

func (f *logLockFixture) begin(t *testing.T, s *logSession) pgx.Tx {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, logLockPhase)
	defer cancel()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		t.Fatalf("%s: begin: %v", s.name, err)
	}
	return tx
}

func (f *logLockFixture) start(s *logSession, what string, run func() (int64, error)) *logStep {
	step := &logStep{session: s, what: what, done: make(chan struct{})}
	f.steps = append(f.steps, step)
	go func() {
		defer close(step.done)
		step.value, step.err = run()
	}()
	return step
}

// lock selects one existing row by its whole primary key, for update.
func (f *logLockFixture) lock(s *logSession, tx pgx.Tx, table string) *logStep {
	query, args := `SELECT version FROM `+table+` WHERE workspace_id = $1 AND stream_id = $2 FOR UPDATE`, []any{f.ws, string(f.stream)}
	if table == logPositionRow {
		query, args = `SELECT position FROM `+table+` WHERE workspace_id = $1 FOR UPDATE`, []any{f.ws}
	}
	return f.start(s, "lock the "+table+" row", func() (int64, error) {
		var value int64
		err := tx.QueryRow(f.ctx, query, args...).Scan(&value)
		return value, err
	})
}

// observe reads which backends block s and the statement s runs.
func (f *logLockFixture) observe(ctx context.Context, s *logSession) (blockers []int32, statement string, err error) {
	err = f.observer.conn.QueryRow(ctx, `SELECT pg_blocking_pids(pid), COALESCE(query, '') FROM pg_stat_activity WHERE pid = $1::integer`, int64(s.pid)).Scan(&blockers, &statement)
	return blockers, statement, err
}

// await polls until ready reports true for what the server shows of step's
// session. It fails when the phase ends first.
func (f *logLockFixture) await(t *testing.T, step *logStep, phase string, ready func(blockers []int32, statement string) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, logLockPhase)
	defer cancel()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	var blockers []int32
	var statement string
	for {
		seen, text, err := f.observe(ctx, step.session)
		if err == nil {
			blockers, statement = seen, text
			if ready(blockers, statement) {
				return
			}
		} else if ctx.Err() == nil {
			t.Fatalf("%s: observe %s: %v", phase, step.session.name, err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: not reached for %s stream %s: %s (pid %d) %s, finished=%v; last seen blocked by %v in %q",
				phase, f.ws, f.stream, step.session.name, step.session.pid, step.what, step.finished(), blockers, statement)
		case <-ticker.C:
		}
	}
}

// requireBlocked waits until the server shows step's session waiting in a
// statement on table for blocker's session, and for no other session.
func (f *logLockFixture) requireBlocked(t *testing.T, phase string, step *logStep, blocker *logSession, table string) {
	t.Helper()
	f.await(t, step, phase, func(blockers []int32, statement string) bool {
		if step.finished() {
			t.Fatalf("%s: %s (pid %d) did not wait for %s (pid %d) on %s: %s finished with %d, %v",
				phase, step.session.name, step.session.pid, blocker.name, blocker.pid, table, step.what, step.value, step.err)
		}
		return slices.Equal(blockers, []int32{int32(blocker.pid)}) && strings.Contains(statement, table)
	})
}

// requireDone waits for step's own result.
func (f *logLockFixture) requireDone(t *testing.T, phase string, step *logStep) int64 {
	t.Helper()
	f.await(t, step, phase, func([]int32, string) bool { return step.finished() })
	if step.err != nil {
		t.Fatalf("%s: %s: %s: %v", phase, step.session.name, step.what, step.err)
	}
	return step.value
}

// requireFree locks table's row in a probe session while the append waits,
// which proves that the append does not hold it, and rolls the probe back.
func (f *logLockFixture) requireFree(t *testing.T, phase string, table string, waiting *logStep) {
	t.Helper()
	probe := f.session(t, "probe of "+table)
	tx := f.begin(t, probe)
	step := f.lock(probe, tx, table)
	f.await(t, step, phase, func(blockers []int32, _ string) bool {
		if !step.finished() && len(blockers) > 0 {
			t.Fatalf("%s: the %s row is already locked: %s (pid %d) waits for pids %v, and %s is pid %d",
				phase, table, probe.name, probe.pid, blockers, waiting.session.name, waiting.session.pid)
		}
		return step.finished()
	})
	if step.err != nil {
		t.Fatalf("%s: %s: %v", phase, step.what, step.err)
	}
	f.rollback(t, probe, tx)
	if waiting.finished() {
		t.Fatalf("%s: %s finished with %d, %v while the row it needs was held", phase, waiting.what, waiting.value, waiting.err)
	}
}

func (f *logLockFixture) rollback(t *testing.T, s *logSession, tx pgx.Tx) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, logLockPhase)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("%s: rollback: %v", s.name, err)
	}
}

// TestAppendLockOrderIntegration: an append locks the workspace position row,
// then the stream head row, then writes the job index row, and holds both
// locks until its caller commits (component-durable-queue, rule 4). Each case
// holds one of the two rows and asks PostgreSQL which session waits for which.
func TestAppendLockOrderIntegration(t *testing.T) {
	pool, _ := isolatedPool(t, "append_lock_order", nil)
	if err := pglog.EnsureSchema(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	for _, held := range []string{logPositionRow, logHeadRow} {
		t.Run("holding_"+held, func(t *testing.T) {
			f := newLogLockFixture(t, pool)
			holder, appender := f.session(t, "holder"), f.session(t, "appender")
			positionProbe, headProbe := f.session(t, "position probe"), f.session(t, "head probe")
			holderTx, appendTx := f.begin(t, holder), f.begin(t, appender)
			positionTx, headTx := f.begin(t, positionProbe), f.begin(t, headProbe)

			f.requireDone(t, "hold the "+held+" row", f.lock(holder, holderTx, held))
			claim := f.claim(t)
			appending := f.start(appender, "append the claim at head 1", func() (int64, error) {
				head, err := f.log.Append(pglog.WithTx(f.ctx, appendTx), f.ws, f.stream, 1, claim)
				return int64(head), err
			})
			f.requireBlocked(t, "the append waits for the held row", appending, holder, held)

			var position *logStep
			if held == logPositionRow {
				f.requireFree(t, "the append does not lock the stream head before the position", logHeadRow, appending)
			} else {
				f.requireFree(t, "the append does not touch the job index before it holds the stream head", logIndexRow, appending)
				position = f.lock(positionProbe, positionTx, logPositionRow)
				f.requireBlocked(t, "the append already holds the position", position, appender, logPositionRow)
			}

			f.rollback(t, holder, holderTx)
			if head := f.requireDone(t, "the append finishes once the row is free", appending); head != 2 {
				t.Fatalf("append returned head %d, want 2", head)
			}
			if position == nil {
				position = f.lock(positionProbe, positionTx, logPositionRow)
			}
			head := f.lock(headProbe, headTx, logHeadRow)
			f.requireBlocked(t, "the append holds the position until its caller commits", position, appender, logPositionRow)
			f.requireBlocked(t, "the append holds the stream head until its caller commits", head, appender, logHeadRow)

			ctx, cancel := context.WithTimeout(f.ctx, logLockPhase)
			defer cancel()
			if err := appendTx.Commit(ctx); err != nil {
				t.Fatalf("commit the append: %v", err)
			}
			if got := f.requireDone(t, "the commit frees the position", position); got != 2 {
				t.Fatalf("position after commit=%d, want 2", got)
			}
			if got := f.requireDone(t, "the commit frees the stream head", head); got != 2 {
				t.Fatalf("stream head row after commit=%d, want 2", got)
			}
			f.rollback(t, positionProbe, positionTx)
			f.rollback(t, headProbe, headTx)
			if got, err := f.log.Head(ctx, f.ws, f.stream); err != nil || got != 2 {
				t.Fatalf("durable head=%d err=%v, want 2", got, err)
			}
		})
	}
}

// TestClaimRollbackRestoresJobIndexRowIntegration: a claim inside a caller's
// transaction changes an existing index row there, a rollback restores the
// whole old row with the old history and head, and a commit leaves the row of
// a full fold (component-durable-queue, step 6).
func TestClaimRollbackRestoresJobIndexRowIntegration(t *testing.T) {
	pool, _ := isolatedPool(t, "claim_rollback", nil)
	if err := pglog.EnsureSchema(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	f := newClaimFixture(t, pool)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stored := func() (eventlog.Version, jobindex.Row, []eventlog.Event) {
		t.Helper()
		head, err := f.log.Head(ctx, f.ws, f.stream)
		if err != nil {
			t.Fatal(err)
		}
		row, ok, err := f.log.JobIndexRow(ctx, f.ws, f.stream)
		if err != nil || !ok {
			t.Fatalf("index row present=%v err=%v", ok, err)
		}
		events, err := f.log.Read(ctx, f.ws, f.stream, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return head, row, events
	}
	// claimInTx appends the claim and checks what its own transaction reads.
	claimInTx := func() pgx.Tx {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		inside := pglog.WithTx(ctx, tx)
		if head, err := f.log.Append(inside, f.ws, f.stream, 1, f.claim(t)); err != nil || head != 2 {
			t.Fatalf("claim inside the transaction: head=%d err=%v", head, err)
		}
		row, ok, err := f.log.JobIndexRow(inside, f.ws, f.stream)
		if err != nil || !ok || row.State != jobindex.StateRunning || row.Version != 2 || !row.ClaimedAt.Equal(f.claimedAt) {
			t.Fatalf("row inside the transaction=%+v present=%v err=%v, want running at version 2 claimed at %v", row, ok, err, f.claimedAt)
		}
		return tx
	}

	oldHead, oldRow, oldEvents := stored()
	if oldHead != 1 || oldRow.State != jobindex.StateAvailable || oldRow.Version != 1 || len(oldEvents) != 1 {
		t.Fatalf("seeded head=%d row=%+v events=%d", oldHead, oldRow, len(oldEvents))
	}
	if err := claimInTx().Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	head, row, events := stored()
	if !sameIndexRow(row, oldRow) {
		t.Fatalf("index row survived the rollback: %+v, want %+v", row, oldRow)
	}
	if head != oldHead || !reflect.DeepEqual(events, oldEvents) {
		t.Fatalf("after rollback head=%d events=%+v, want head %d events %+v", head, events, oldHead, oldEvents)
	}

	if err := claimInTx().Commit(ctx); err != nil {
		t.Fatal(err)
	}
	head, row, events = stored()
	job, err := jobindex.Fold(f.ws, f.stream, events)
	if err != nil {
		t.Fatal(err)
	}
	if want := jobindex.RowOf(job); head != 2 || len(events) != 2 || !sameIndexRow(row, want) || row.State != jobindex.StateRunning {
		t.Fatalf("after commit head=%d events=%d row=%+v, full fold=%+v", head, len(events), row, want)
	}
}
