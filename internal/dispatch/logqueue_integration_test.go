package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/pglog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	storepg "github.com/kidus-tiliksew/conveyor/internal/store/postgres"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/dispatchfailurefixture"
)

// TestLogQueueShutdownInterruptionPreservesAttemptIntegration: the
// dispatcher's handler runs from a job on the log, a hard stop interrupts
// it, and the job is left scheduled with its attempt handed back rather
// than failed.
func TestLogQueueShutdownInterruptionPreservesAttemptIntegration(t *testing.T) {
	databaseURL := dispatchIntegrationDatabaseURL(t)
	ctx, cancel := context.WithTimeout(store.WithActor(t.Context(), store.SystemActor()), 30*time.Second)
	defer cancel()
	st, err := storepg.Open(ctx, databaseURL)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	defer st.Close()

	suffix := core.NewTaskID()
	workspace := "logqueue-interrupt-" + suffix
	cfg := dispatchRaceConfig(workspace)
	actorCtx := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err = st.CreateWorkspace(actorCtx, workspace, "Log queue interrupt "+suffix, cfg); err != nil {
		t.Fatal("this step returned an error")
	}
	taskCtx := store.WithWorkspace(ctx, workspace)
	task := core.Task{
		ID: "logqueue-interrupt-" + suffix, Workspace: workspace, Repo: "repo", Title: "Interrupt dispatch",
		BaseBranch: "main", Branch: "conveyor/logqueue-interrupt-" + suffix,
		State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC(),
	}
	if err = st.CreateTask(taskCtx, task); err != nil {
		t.Fatal("this step returned an error")
	}
	stream := logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), task.ID)
	before, err := logqueue.Load(ctx, st.Log(), workspace, stream)
	if err != nil || before.State != logqueue.StateAvailable {
		t.Fatalf("job before dispatch state=%s failed=%t", before.State, err != nil)
	}

	blocking := &blockingDispatchStore{Store: st, taskID: task.ID, started: make(chan struct{})}
	dispatcher := New(blocking, cfg, nil)
	marker := &ShutdownMarker{}
	runtime := logqueue.NewRuntime(st.Log(), logqueue.Options{
		Workspaces:       []string{workspace},
		RescueStuckAfter: time.Hour, WorkerID: "test-" + suffix, Logf: func(string, ...any) {},
	})
	for _, registration := range dispatcher.Registrations(marker) {
		runtime.Register(registration)
	}
	if err = runtime.Start(store.WithActor(context.Background(), store.SystemActor())); err != nil {
		t.Fatal("this step returned an error")
	}
	select {
	case <-blocking.started:
	case <-ctx.Done():
		t.Fatal("log queue dispatch did not start")
	}
	running, err := logqueue.Load(ctx, st.Log(), workspace, stream)
	if err != nil || running.State != logqueue.StateRunning || running.Attempt != 1 {
		t.Fatalf("job while running state=%s attempt=%d failed=%t", running.State, running.Attempt, err != nil)
	}

	stopCtx, stopCancel := context.WithTimeout(store.WithActor(context.Background(), store.SystemActor()), 5*time.Second)
	defer stopCancel()
	if err = NewMarkedRuntime(runtime, marker).StopAndCancel(stopCtx); err != nil {
		t.Fatal("this step returned an error")
	}
	after, err := logqueue.Load(ctx, st.Log(), workspace, stream)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	if after.State != logqueue.StateScheduled || after.Attempt != 0 || after.Generation != 1 {
		t.Fatalf("job after interruption state=%s attempt=%d generation=%d, want scheduled with attempt 0 on the same generation", after.State, after.Attempt, after.Generation)
	}
	if count, countErr := st.CountEvents(taskCtx, task.ID, "dispatch.failed"); countErr != nil || count != 0 {
		t.Fatalf("dispatch.failed events=%d failed=%t, want 0", count, countErr != nil)
	}
	current, err := st.GetTask(taskCtx, task.ID)
	if err != nil || current.State != core.TaskQueued {
		t.Fatalf("task state=%s failed=%t, want no failure transition", current.State, err != nil)
	}
}

// TestDiscardFinalizationRecoversOnPostgresIntegration: rescue of an exhausted
// dispatch job whose handler's first store read fails parks the running task
// with no notice and no restart. The job stays claimed until the task parks, so
// stage.bounce starts no newer generation, and each final step is recorded once
// (req-task-lifecycle-and-queue AC-6.2; component-durable-queue, Handlers).
func TestDiscardFinalizationRecoversOnPostgresIntegration(t *testing.T) {
	databaseURL := dispatchIntegrationDatabaseURL(t)
	ctx, cancel := context.WithTimeout(store.WithActor(t.Context(), store.SystemActor()), time.Minute)
	defer cancel()
	st, err := storepg.Open(ctx, databaseURL)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	defer st.Close()
	suffix := core.NewTaskID()
	workspace := "logqueue-discard-" + suffix
	cfg := dispatchRaceConfig(workspace)
	actorCtx := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err = st.CreateWorkspace(actorCtx, workspace, "Log queue discard "+suffix, cfg); err != nil {
		t.Fatal("this step returned an error")
	}
	taskCtx := store.WithWorkspace(ctx, workspace)
	task := core.Task{
		ID: "logqueue-discard-" + suffix, Workspace: workspace, Repo: "repo", Title: "Discard dispatch",
		BaseBranch: "main", Branch: "conveyor/logqueue-discard-" + suffix,
		State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(),
	}
	if err = st.CreateTask(taskCtx, task); err != nil {
		t.Fatal("this step returned an error")
	}
	kind := queue.DispatchTaskArgs{}.Kind()
	stream := logqueue.StreamFor(kind, task.ID)
	claimedAt := time.Now().UTC().Add(-2 * time.Hour)
	if _, err = logqueue.Enqueue(ctx, st.Log(), workspace, kind, task.ID, queue.DispatchTaskArgs{WorkspaceID: workspace, TaskID: task.ID}, queue.DispatchTaskMaxAttempts, claimedAt); err != nil {
		t.Fatal("this step returned an error")
	}
	enqueued, err := logqueue.Load(ctx, st.Log(), workspace, stream)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	claim, err := json.Marshal(map[string]any{"attempt": queue.DispatchTaskMaxAttempts, "worker": "dead", "claimed_at": claimedAt})
	if err != nil {
		t.Fatal("this step returned an error")
	}
	if _, err = st.Log().Append(ctx, workspace, stream, enqueued.Head, []eventlog.NewEvent{{Kind: logqueue.KindClaimed, Payload: claim, At: claimedAt}}); err != nil {
		t.Fatal("this step returned an error")
	}
	flaky := &flakyStore{Store: st, getTaskID: task.ID}
	flaky.getTask.Store(1)
	runtime := logqueue.NewRuntime(st.Log(), logqueue.Options{
		Workspaces: []string{workspace}, RescueStuckAfter: time.Hour, WorkerID: "test-" + suffix, Logf: func(string, ...any) {},
	})
	for _, registration := range New(flaky, cfg, nil).Registrations(&ShutdownMarker{}) {
		runtime.Register(registration)
	}
	if err = runtime.Start(store.WithActor(context.Background(), store.SystemActor())); err != nil {
		t.Fatal("this step returned an error")
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = runtime.StopAndCancel(stopCtx)
	}()
	for {
		job, loadErr := logqueue.Load(ctx, st.Log(), workspace, stream)
		if loadErr != nil {
			t.Fatal("this step returned an error")
		}
		current, getErr := st.GetTask(taskCtx, task.ID)
		if getErr != nil {
			t.Fatal("this step returned an error")
		}
		if job.State == logqueue.StateDiscarded && current.State == core.TaskParked {
			if job.Generation != enqueued.Generation {
				t.Fatalf("job generation=%d started a newer generation", job.Generation)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("not finalized: job state=%s attempt=%d task state=%s", job.State, job.Attempt, current.State)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if flaky.getTask.Load() >= 0 {
		t.Fatal("the failure was not injected")
	}
	if count, countErr := st.CountEvents(taskCtx, task.ID, "dispatch.failed"); countErr != nil || count != 1 {
		t.Fatalf("dispatch.failed=%d failed=%t", count, countErr != nil)
	}
	events, err := st.ListEvents(taskCtx, task.ID)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	finals := 0
	for _, event := range events {
		if event.Kind == "task.state_changed" && strings.Contains(string(event.Payload), `"dispatch.fail_final"`) {
			finals++
		}
	}
	if finals != 1 {
		t.Fatalf("dispatch.fail_final transitions=%d", finals)
	}
}

// TestDispatchFinalFailureIntegration runs the final dispatch failure table on
// PostgreSQL. The SingleStore run is a subtest of
// TestConveyordDurableStartupIntegration (component-durable-queue rule 9).
func TestDispatchFinalFailureIntegration(t *testing.T) {
	st, err := storepg.Open(store.WithActor(t.Context(), store.SystemActor()), dispatchIntegrationDatabaseURL(t))
	if err != nil {
		t.Fatal("this step returned an error")
	}
	defer st.Close()
	dispatchfailurefixture.Run(t, st, func(st store.Store, cfg func(context.Context) (*config.Config, error)) []queue.Registration {
		dispatcher := New(st, &config.Config{}, nil)
		dispatcher.ConfigProvider = cfg
		return dispatcher.Registrations(&ShutdownMarker{})
	})
}

// jobIndexPool opens a pool on schema, or on a fresh schema named after
// prefix when schema is empty; tracer, when set, sees every statement.
func jobIndexPool(t *testing.T, databaseURL, prefix, schema string, tracer pgx.QueryTracer) (*pgxpool.Pool, string) {
	t.Helper()
	if schema == "" {
		admin, err := pgxpool.New(t.Context(), databaseURL)
		if err != nil {
			t.Fatal("this step returned an error")
		}
		t.Cleanup(admin.Close)
		schema = prefix + "_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
		if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal("this step returned an error")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		})
	}
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal("this step returned an error")
	}
	t.Cleanup(pool.Close)
	return pool, schema
}

// statement is one traced query: its SQL, arguments, rows returned, and
// the time it started, so a statement that starts early and ends late is
// still seen as early.
type statement struct {
	sql     string
	args    []any
	rows    int64
	started time.Time
}

// statementTracer records every statement a pool runs, with the row count
// from its command tag.
type statementTracer struct {
	mu   sync.Mutex
	list []statement
}

type traceStartKey struct{}

type traceStart struct {
	data pgx.TraceQueryStartData
	at   time.Time
}

func (s *statementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, traceStartKey{}, traceStart{data: data, at: time.Now()})
}

func (s *statementTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	start, _ := ctx.Value(traceStartKey{}).(traceStart)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, statement{sql: start.data.SQL, args: start.data.Args, rows: data.CommandTag.RowsAffected(), started: start.at})
}

func (s *statementTracer) take() []statement {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.list
	s.list = nil
	return out
}

// startReads classifies the statements that read the log or its index.
type startReads struct {
	repair, repairRows             int64
	unfinished, unfinishedRows     int64
	findGeneration, findRows       int64
	generationReads, eventRows     int64
	tails, tailRows                int64
	firstTailFrom                  int64
	otherEventReads                []string
	streamsRead                    map[string]int64
	eventLogInserts, indexRowReads int64
}

func classify(statements []statement) startReads {
	out := startReads{streamsRead: map[string]int64{}, firstTailFrom: -1}
	streamArg := func(st statement) string {
		if len(st.args) > 1 {
			if stream, ok := st.args[1].(string); ok {
				return stream
			}
		}
		return ""
	}
	for _, st := range statements {
		sql := st.sql
		switch {
		case strings.Contains(sql, "FROM event_log_streams s"):
			out.repair++
			out.repairRows += st.rows
		case strings.Contains(sql, "FROM event_log_job_index\nWHERE workspace_id = $1 AND state IN"):
			out.unfinished++
			out.unfinishedRows += st.rows
		case strings.Contains(sql, "FROM event_log_job_index WHERE workspace_id = $1 AND stream_id = $2"):
			out.indexRowReads++
		case strings.Contains(sql, "ORDER BY version DESC\nLIMIT 1"):
			out.findGeneration++
			out.findRows += st.rows
			out.streamsRead[streamArg(st)] += st.rows
		case strings.Contains(sql, "AND version >= $3 AND version <= $4"):
			out.generationReads++
			out.eventRows += st.rows
			out.streamsRead[streamArg(st)] += st.rows
		case strings.Contains(sql, "FROM event_log\nWHERE workspace_id = $1 AND position > $2"):
			if out.firstTailFrom < 0 && len(st.args) > 1 {
				out.firstTailFrom, _ = st.args[1].(int64)
			}
			out.tails++
			out.tailRows += st.rows
		case strings.Contains(sql, "INSERT INTO event_log ("):
			out.eventLogInserts++
		case strings.Contains(sql, "FROM event_log\n") || strings.Contains(sql, "FROM event_log "):
			out.otherEventReads = append(out.otherEventReads, strings.Join(strings.Fields(sql), " "))
			out.streamsRead[streamArg(st)] += st.rows
		}
	}
	return out
}

// TestRuntimeStartReadsOnlyUnfinishedJobsIntegration: a workspace log holds
// 100,000 finished jobs, each enqueued and completed, seeded with set-based
// SQL and indexed by the migration fill, and four unfinished jobs, one of them on a stream with
// two finished generations. A runtime start reads one repair comparison
// that returns no row, the four unfinished index rows, and only the events
// of those jobs' current generation, and no event_log row of a finished
// job. A second start with a handler then runs all four
// (req-quiet-idle-runtime AC-5.1, AC-5.2).
func TestRuntimeStartReadsOnlyUnfinishedJobsIntegration(t *testing.T) {
	const finished = 100_000
	databaseURL := dispatchIntegrationDatabaseURL(t)
	setup, schema := jobIndexPool(t, databaseURL, "job_index_start", "", nil)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	// The runtime reads only the log's tables, so the driver's schema is
	// enough; the migration fill itself is covered by
	// TestMigration155FillsJobIndexIntegration.
	if err := pglog.EnsureSchema(ctx, setup); err != nil {
		t.Fatal("this step returned an error")
	}
	ws := "job-index-" + core.NewTaskID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedStarted := time.Now()
	if _, err := setup.Exec(ctx, `
INSERT INTO event_log (workspace_id, position, stream_id, version, kind, actor_id, actor_role, payload, at)
SELECT $1, (g - 1) * 2 + v, 'job/finished:' || g, v,
       CASE v WHEN 1 THEN 'job.enqueued' ELSE 'job.completed' END,
       'queue', 'system',
       CASE v WHEN 1 THEN jsonb_build_object('kind', 'finished', 'key', g::text, 'args', '{}'::jsonb, 'max_attempts', 3)
              ELSE jsonb_build_object('attempt', 1) END,
       $2
FROM generate_series(1, $3::integer) AS g, generate_series(1, 2) AS v`, ws, now.Add(-time.Hour), finished); err != nil {
		t.Fatal("this step returned an error")
	}
	if _, err := setup.Exec(ctx, `
INSERT INTO event_log_streams (workspace_id, stream_id, version)
SELECT $1, 'job/finished:' || g, 2 FROM generate_series(1, $2::integer) AS g`, ws, finished); err != nil {
		t.Fatal("this step returned an error")
	}
	if _, err := setup.Exec(ctx, `INSERT INTO event_log_positions (workspace_id, position) VALUES ($1, $2)`, ws, finished*2); err != nil {
		t.Fatal("this step returned an error")
	}
	t.Logf("seeded in %s", time.Since(seedStarted).Round(time.Millisecond))
	fillStarted := time.Now()
	filled, err := pglog.FillJobIndex(ctx, setup)
	t.Logf("filled in %s", time.Since(fillStarted).Round(time.Millisecond))
	if err != nil {
		t.Fatal("this step returned an error")
	}
	if filled < finished {
		t.Fatalf("fill folded %d streams, want at least %d", filled, finished)
	}
	t.Logf("seeded %d finished jobs (%d events) and filled the index in %s", finished, finished*2, time.Since(seedStarted).Round(time.Millisecond))

	// The unfinished jobs are written through the driver, as a daemon's
	// store writes them.
	log := logqueue.Notify(pglog.New(setup), changes.NewHub())
	appendJob := func(key string, expected eventlog.Version, kind string, payload any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal("this step returned an error")
		}
		if _, err := log.Append(ctx, ws, jobindex.StreamFor("demo", key), expected, []eventlog.NewEvent{{Kind: kind, ActorID: "test", ActorRole: "system", Payload: raw}}); err != nil {
			t.Fatal("this step returned an error")
		}
	}
	enqueue := func(key string, expected eventlog.Version) {
		appendJob(key, expected, jobindex.KindEnqueued, jobindex.EnqueuedPayload{Kind: "demo", Key: key, Args: json.RawMessage(`{}`), MaxAttempts: 3})
	}
	claim := func(key string, expected eventlog.Version, at time.Time) {
		appendJob(key, expected, jobindex.KindClaimed, jobindex.ClaimedPayload{Attempt: 1, Worker: "old", ClaimedAt: at})
	}
	enqueue("available", 0)
	enqueue("scheduled", 0)
	claim("scheduled", 1, now)
	appendJob("scheduled", 2, jobindex.KindFailed, jobindex.OutcomePayload{Attempt: 1, Error: "boom", NextAt: now.Add(-time.Second)})
	enqueue("running", 0)
	claim("running", 1, now.Add(-time.Hour))
	for generation := 0; generation < 2; generation++ {
		head := eventlog.Version(generation * 3)
		enqueue("again", head)
		claim("again", head+1, now)
		appendJob("again", head+2, jobindex.KindCompleted, jobindex.OutcomePayload{Attempt: 1})
	}
	enqueue("again", 6)
	unfinished := map[string]bool{"job/demo:available": true, "job/demo:scheduled": true, "job/demo:running": true, "job/demo:again": true}
	// Current generations: available 1 event, scheduled 3, running 2, and
	// again 1 (its two finished generations hold 6 more).
	const currentGenerationEvents = 7
	var head int64
	if err := setup.QueryRow(ctx, `SELECT position FROM event_log_positions WHERE workspace_id = $1`, ws).Scan(&head); err != nil {
		t.Fatal("this step returned an error")
	}

	// First start: no handler, so the load is all that reads.
	tracer := &statementTracer{}
	traced, _ := jobIndexPool(t, databaseURL, "", schema, tracer)
	daemonLog := logqueue.Notify(pglog.New(traced), changes.NewHub())
	loaded := make(chan string, 4)
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if strings.Contains(line, "loaded") {
			loaded <- line
		}
	}
	tracer.take()
	started := time.Now()
	rt := logqueue.NewRuntime(daemonLog, logqueue.Options{Workspaces: []string{ws}, Logf: logf})
	if err := rt.Start(ctx); err != nil {
		t.Fatal("this step returned an error")
	}
	var line string
	select {
	case line = <-loaded:
	case <-time.After(30 * time.Second):
		t.Fatal("runtime did not load the job index")
	}
	loadTime := time.Since(started)
	waitFor := time.Now().Add(10 * time.Second)
	for classify(tracerSnapshot(tracer)).tails == 0 && time.Now().Before(waitFor) {
		time.Sleep(5 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatal("this step returned an error")
	}
	cancel()
	reads := classify(tracer.take())
	t.Logf("start-up on %d finished and 4 unfinished jobs (%s; load %s): repair comparison %d statement, %d rows; unfinished index read %d statement, %d rows; current-generation lookups %d statements, %d rows; current-generation event reads %d statements, %d rows; tails %d statements from position %d, %d rows; other event_log reads %d",
		finished, line, loadTime.Round(time.Millisecond), reads.repair, reads.repairRows, reads.unfinished, reads.unfinishedRows,
		reads.findGeneration, reads.findRows, reads.generationReads, reads.eventRows, reads.tails, reads.firstTailFrom, reads.tailRows, len(reads.otherEventReads))
	if reads.repair != 1 || reads.repairRows != 0 {
		t.Fatalf("repair comparison: %d statements returned %d rows, want 1 statement and no row", reads.repair, reads.repairRows)
	}
	if reads.unfinished != 1 || reads.unfinishedRows != 4 {
		t.Fatalf("unfinished index read: %d statements returned %d rows, want 1 statement and 4 rows", reads.unfinished, reads.unfinishedRows)
	}
	if reads.findGeneration != 4 || reads.findRows != 4 || reads.generationReads != 4 || reads.eventRows != currentGenerationEvents {
		t.Fatalf("current-generation reads: %d lookups (%d rows), %d reads (%d rows), want 4 (4), 4 (%d)", reads.findGeneration, reads.findRows, reads.generationReads, reads.eventRows, currentGenerationEvents)
	}
	if reads.tails == 0 || reads.firstTailFrom != head || reads.tailRows != 0 {
		t.Fatalf("tails: %d from %d returned %d rows, want tails from the head %d returning no row", reads.tails, reads.firstTailFrom, reads.tailRows, head)
	}
	if len(reads.otherEventReads) != 0 {
		t.Fatalf("unexpected event_log reads: %d", len(reads.otherEventReads))
	}
	for stream := range reads.streamsRead {
		if !unfinished[stream] {
			t.Fatalf("start-up read event_log rows of %q, which is not an unfinished job", stream)
		}
	}

	// Second start: the handler runs every unfinished job; the running one
	// after rescue of its dead claim.
	ran := make(chan string, 8)
	rt = logqueue.NewRuntime(daemonLog, logqueue.Options{Workspaces: []string{ws}, RescueStuckAfter: time.Minute})
	rt.Register(queue.Registration{Kind: "demo", Handle: func(_ context.Context, job queue.Job) error {
		ran <- job.ID
		return nil
	}, RetryDelay: func(int) time.Duration { return 10 * time.Millisecond }})
	if err := rt.Start(ctx); err != nil {
		t.Fatal("this step returned an error")
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rt.StopAndCancel(stop)
	})
	want := map[string]bool{"job/demo:available@1": true, "job/demo:scheduled@1": true, "job/demo:running@1": true, "job/demo:again@3": true}
	deadline := time.After(30 * time.Second)
	for len(want) > 0 {
		select {
		case id := <-ran:
			delete(want, id)
		case <-deadline:
			t.Fatalf("jobs that did not run: %v", want)
		}
	}
	for stream := range classify(tracer.take()).streamsRead {
		if strings.HasPrefix(stream, "job/finished:") {
			t.Fatalf("the running runtime read finished stream %s", stream)
		}
	}
}

func tracerSnapshot(tracer *statementTracer) []statement {
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	return append([]statement(nil), tracer.list...)
}

// TestEmailSendScheduledFirstRunIsQuietUntilDueIntegration: on PostgreSQL an
// email_send job enqueued with a later first run is stored scheduled, in its
// stream and in its job index row. Once the runtime's one catch-up for the
// enqueue arms the alarm at the first run, the runtime starts no statement
// until that time, no claim either, and the registered email worker sends at
// the first run, within the five-second budget, and completes the job
// (feature-email-and-operator-notifications, Change;
// component-email-delivery invariant 8; req-quiet-idle-runtime REQ-1,
// AC-2.4). The enqueue's own statements, the start reads, and the catch-up
// are not idle time. Failure messages hold counts, states, and durations only.
func TestEmailSendScheduledFirstRunIsQuietUntilDueIntegration(t *testing.T) {
	const lead = 4 * time.Second
	databaseURL := dispatchIntegrationDatabaseURL(t)
	setup, schema := jobIndexPool(t, databaseURL, "email_send_scheduled", "", nil)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if err := pglog.EnsureSchema(ctx, setup); err != nil {
		t.Fatal("event log schema setup failed")
	}
	ws := "email-" + core.NewTaskID()
	hub := changes.NewHub()
	tracer := &statementTracer{}
	traced, _ := jobIndexPool(t, databaseURL, "", schema, tracer)
	// The setup log and the daemon log share one notice hub, as one daemon's
	// store and runtime do; only the daemon's pool is traced.
	setupLog := logqueue.Notify(pglog.New(setup), hub)
	daemonLog := logqueue.Notify(pglog.New(traced), hub)

	sent := make(chan time.Time, 4)
	sender := &fakeSender{onSend: func() { sent <- time.Now() }}
	d := &Dispatcher{MailSender: sender, emailLogf: func(string, ...any) {}}
	var email *queue.Registration
	for _, registration := range d.Registrations(&ShutdownMarker{}) {
		if registration.Kind == (queue.EmailSendArgs{}).Kind() {
			email = &registration
		}
	}
	if email == nil {
		t.Fatal("no email_send registration")
	}
	// The deadline source sends a real statement on the traced pool, as the
	// daemon's store does, and stores no deadline.
	var deadlineReads atomic.Int32
	deadlines := func(ctx context.Context, _ string, _ time.Time) (time.Time, bool, error) {
		deadlineReads.Add(1)
		var next *time.Time
		if err := traced.QueryRow(ctx, `SELECT NULL::timestamptz`).Scan(&next); err != nil {
			return time.Time{}, false, err
		}
		return time.Time{}, false, nil
	}
	var runtimeLines atomic.Int32
	rt := logqueue.NewRuntime(daemonLog, logqueue.Options{
		Workspaces: []string{ws}, WorkerID: "test", Changes: hub, Deadlines: deadlines,
		Logf: func(string, ...any) { runtimeLines.Add(1) },
	})
	rt.Register(*email)
	if err := rt.Start(ctx); err != nil {
		t.Fatal("runtime did not start")
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rt.StopAndCancel(stop)
	})
	// settle waits until the traced pool starts no new statement for 300ms.
	settle := func(what string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		last := len(tracerSnapshot(tracer))
		for quiet := 0; quiet < 3; {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the runtime did not settle", what)
			}
			time.Sleep(100 * time.Millisecond)
			if now := len(tracerSnapshot(tracer)); now == last {
				quiet++
			} else {
				last, quiet = now, 0
			}
		}
	}
	waitStart := time.Now().Add(10 * time.Second)
	for classify(tracerSnapshot(tracer)).tails == 0 || deadlineReads.Load() == 0 {
		if time.Now().After(waitStart) {
			t.Fatal("the runtime did not catch up and fire at start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	settle("start")

	args := queue.EmailSendArgs{
		WorkspaceID: ws, IdempotencyKey: "scheduled-" + core.NewTaskID(), To: "person@example.test", Subject: "subject", Text: "text",
	}
	enqueuedAt := time.Now().UTC()
	due := enqueuedAt.Add(lead)
	inserted, err := logqueue.EnqueueAt(ctx, setupLog, ws, args.Kind(), args.UniqueKey(), args, queue.EmailSendMaxAttempts, enqueuedAt, due)
	if err != nil || !inserted {
		t.Fatalf("enqueue inserted=%t failed=%t", inserted, err != nil)
	}
	stream := logqueue.StreamFor(args.Kind(), args.UniqueKey())
	job, err := logqueue.Load(ctx, setupLog, ws, stream)
	if err != nil {
		t.Fatal("job stream did not load")
	}
	firstRun := job.ScheduledAt
	if job.State != logqueue.StateScheduled || job.Attempt != 0 || job.MaxAttempts != queue.EmailSendMaxAttempts || firstRun.Before(due) || firstRun.Sub(due) >= time.Microsecond {
		t.Fatalf("stream fold state=%s attempt=%d max=%d first run offset=%s", job.State, job.Attempt, job.MaxAttempts, firstRun.Sub(due))
	}
	row, found, err := pglog.New(setup).JobIndexRow(ctx, ws, stream)
	if err != nil || !found || row.State != logqueue.StateScheduled || !row.NextAt.Equal(firstRun) {
		t.Fatalf("index row found=%t state=%s next_at_matches=%t", found, row.State, row.NextAt.Equal(firstRun))
	}

	// The enqueue's one catch-up folds the job and arms the alarm at its
	// first run. The baseline needs enough lead time before the first run.
	for {
		if at, armed := rt.AlarmTarget(ws); armed && at.Equal(firstRun) {
			break
		}
		if time.Until(firstRun) < time.Second {
			t.Fatalf("the alarm did not arm at the first run with %s of lead time left", time.Until(firstRun).Round(time.Millisecond))
		}
		time.Sleep(5 * time.Millisecond)
	}
	settle("enqueue catch-up")
	baseline := time.Now()
	if time.Until(firstRun) < 500*time.Millisecond {
		t.Fatalf("only %s of lead time left after the baseline", time.Until(firstRun).Round(time.Millisecond))
	}
	time.Sleep(time.Until(firstRun.Add(-200 * time.Millisecond)))
	select {
	case <-sent:
		t.Fatal("the email was sent before its first run")
	default:
	}

	select {
	case at := <-sent:
		if at.Before(firstRun) {
			t.Fatalf("the email was sent %s before its first run", firstRun.Sub(at))
		}
		if late := at.Sub(firstRun); late > 5*time.Second {
			t.Fatalf("the email was sent %s after its first run; the budget is 5s", late)
		}
	case <-time.After(time.Until(firstRun) + 6*time.Second):
		t.Fatal("the email was never sent")
	}
	completeBy := time.Now().Add(10 * time.Second)
	for {
		job, err = logqueue.Load(ctx, setupLog, ws, stream)
		if err != nil {
			t.Fatal("job stream did not load")
		}
		if job.State == logqueue.StateCompleted {
			break
		}
		if time.Now().After(completeBy) {
			t.Fatalf("job state=%s, want completed", job.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Attempt != 1 || job.Generation != 1 || len(sender.sent()) != 1 {
		t.Fatalf("attempt=%d generation=%d sends=%d, want 1, 1, and 1", job.Attempt, job.Generation, len(sender.sent()))
	}
	// No runtime statement started between the baseline and the first run.
	early, claims := 0, 0
	for _, st := range tracerSnapshot(tracer) {
		if st.started.Before(baseline) {
			continue
		}
		if st.started.Before(firstRun) {
			early++
		}
		if strings.Contains(st.sql, "INSERT INTO event_log (") {
			claims++
		}
	}
	if early != 0 {
		t.Fatalf("the runtime started %d statements while the job waited", early)
	}
	if claims == 0 {
		t.Fatal("the runtime appended no claim at the first run")
	}
}
