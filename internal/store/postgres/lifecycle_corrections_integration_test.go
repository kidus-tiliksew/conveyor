package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// correctionSecret has the form of a credential. The fixtures put it where a
// corrupt row or a database message can carry one.
var correctionSecret = "ghp_" + strings.Repeat("aB3", 12)

// requireSafeDriverFailure requires err to be the store's own error for a
// refused insert, and the log to hold exactly one driver line for it, with the
// database's error code and without its text. A failure never prints either
// one, because a failing text can hold the fixture secret.
func requireSafeDriverFailure(t *testing.T, err error, captured *driverLogCapture) {
	t.Helper()
	if !errors.Is(err, store.ErrBackendOperation) {
		t.Fatal("the failure is not the store's own backend error")
	}
	var driverErr *pgconn.PgError
	if errors.As(err, &driverErr) || strings.Contains(err.Error(), correctionSecret) || strings.Contains(err.Error(), "refused by the fixture") {
		t.Fatal("the returned error carries the database's error")
	}
	if line := parseDriverLogLine(t, onlyDriverLogLine(t, captured)); line.state != "P0001" || line.message != serverMessageOmitted {
		t.Fatalf("driver log line has sqlstate=%s, want P0001 with the message omitted", line.state)
	}
	captured.mu.Lock()
	defer captured.mu.Unlock()
	if logged := captured.buf.String(); strings.Contains(logged, correctionSecret) || strings.Contains(logged, "refused by the fixture") {
		t.Fatal("the log carries the database's text")
	}
}

// TestLifecycleCorrectionGateErrors: a refused upgrade reaches the start-up
// log, so what it says about a later failure and about corrupt identifiers
// holds no database text and no credential. It needs no database.
func TestLifecycleCorrectionGateErrors(t *testing.T) {
	refusal := &lifecycleBlockedError{migration: "035_fixture.sql", findings: []workspaceLifecycleFindings{{workspace: "gate", violations: []store.LifecycleAuditViolation{
		{Space: core.WorkOrderLifecycle, Entity: correctionSecret, TaskID: correctionSecret, EventID: 7, Reason: "edge is absent from the canonical table"},
	}}}}
	const text = "migration 035_fixture.sql blocked by 1 non-canonical lifecycle edge(s): "
	if strings.Contains(refusal.Error(), correctionSecret) {
		t.Fatal("the refusal holds a raw identifier")
	}
	if !strings.HasPrefix(refusal.Error(), text) || !strings.Contains(refusal.Error(), "EventID:7") {
		t.Fatalf("refusal=%q, want %q and the finding", refusal.Error(), text)
	}
	for _, step := range []string{"record lifecycle history corrections", "roll back blocked migration"} {
		t.Run(step, func(t *testing.T) {
			captured := captureDriverLog(t)
			err := joinBlockedUpgradeError(refusal, step, fmt.Errorf("insert: %w", &pgconn.PgError{Code: "P0001", Message: correctionSecret + " refused by the fixture", Detail: correctionSecret}))
			requireSafeDriverFailure(t, err, captured)
			var blocked *lifecycleBlockedError
			if !errors.As(err, &blocked) || blocked != refusal || !strings.HasPrefix(err.Error(), text) || !strings.Contains(err.Error(), step+": ") {
				t.Fatal("the joined error lost the refusal or the label of the failed step")
			}
		})
	}
}

// correctionStore migrates a fresh schema and seeds two bad task edges in one
// workspace. It returns the store, the start-up context and the two tasks.
func correctionStore(t *testing.T, tracer pgx.QueryTracer) (*Store, context.Context, []string) {
	t.Helper()
	pool, _ := isolatedPool(t, "history_corrections", tracer)
	base := store.WithActor(t.Context(), store.SystemActor("startup-check"))
	if err := migrateControlPlane(base, pool); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	workspace := "corrections-" + core.NewTaskID()
	ctx := store.WithWorkspace(base, workspace)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	var tasks []string
	for _, suffix := range []string{"-a", "-b"} {
		id := core.NewTaskID() + suffix
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		postgresSeedEvents(t, st, ctx, 0, []core.Event{{ID: 1, TaskID: id, Kind: "task.state_changed", At: time.Now().UTC(),
			Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskClaiming})}})
		tasks = append(tasks, id)
	}
	return st, ctx, tasks
}

func countCorrections(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE kind=$1`, store.TaskHistoryCorrected).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// refuseCorrectionInserts installs a trigger that refuses every correction
// insert from the nth on, with a message that holds correctionSecret. Its sequence keeps counting through a rollback, so
// the returned reader proves how many inserts ran.
func refuseCorrectionInserts(t *testing.T, pool *pgxpool.Pool, nth int) (attempts func() int, remove func()) {
	t.Helper()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE SEQUENCE correction_attempts`)
	exec(fmt.Sprintf(`CREATE FUNCTION refuse_correction() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NEW.kind = '%s' THEN
		IF nextval('correction_attempts') >= %d THEN RAISE EXCEPTION '%s refused by the fixture'; END IF;
	END IF;
	RETURN NEW;
END $$`, store.TaskHistoryCorrected, nth, correctionSecret))
	exec(`CREATE TRIGGER refuse_correction BEFORE INSERT ON events FOR EACH ROW EXECUTE FUNCTION refuse_correction()`)
	attempts = func() int {
		t.Helper()
		var count int
		if err := pool.QueryRow(t.Context(), `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM correction_attempts`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	return attempts, func() { t.Helper(); exec(`DROP TRIGGER refuse_correction ON events`) }
}

// TestLifecycleCorrectionRollbackIntegration: a refused second insert takes
// the first correction with it, and the run without the refusal writes both.
func TestLifecycleCorrectionRollbackIntegration(t *testing.T) {
	st, ctx, _ := correctionStore(t, nil)
	attempts, remove := refuseCorrectionInserts(t, st.pool, 2)
	captured := captureDriverLog(t)
	written, err := st.RecordLifecycleHistoryCorrections(ctx)
	if err == nil || written != 0 || attempts() != 2 {
		t.Fatalf("written=%d attempts=%d failed=%t, want the second insert refused", written, attempts(), err != nil)
	}
	requireSafeDriverFailure(t, err, captured)
	if got := countCorrections(t, st.pool); got != 0 {
		t.Fatalf("a refused batch left %d corrections", got)
	}
	remove()
	if written, err = st.RecordLifecycleHistoryCorrections(ctx); err != nil || written != 2 || countCorrections(t, st.pool) != 2 {
		t.Fatalf("written=%d stored=%d err=%v, want 2", written, countCorrections(t, st.pool), err)
	}
}

// awaitCorrectionWaiter returns once a session waits for the workspace's
// correction lock, and fails when done answers first. Without done it returns
// once no session waits, so a cancelled waiter is not taken for the next one.
func awaitCorrectionWaiter(t *testing.T, st *Store, workspace string, done <-chan correctionOutcome) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for {
		select {
		case result := <-done:
			t.Fatalf("the repair finished without waiting for the workspace lock: %+v", result)
		case <-ctx.Done():
			t.Fatalf("the workspace lock never reached the state waited=%t", done != nil)
		default:
		}
		var waiting bool
		if err := st.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE locktype='advisory' AND NOT granted AND objsubid=1
				AND classid::bigint=((hashtextextended($1,0)>>32)&4294967295)
				AND objid::bigint=(hashtextextended($1,0)&4294967295))`, "conveyor:lifecycle-corrections:"+workspace).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == (done != nil) {
			return
		}
	}
}

type correctionOutcome struct {
	written int
	err     error
}

// TestLifecycleCorrectionLockIntegration: a run waits for the workspace lock
// and reads the stored corrections only after it holds it. A run whose
// context ends while it waits returns, so a held lock cannot stop start-up.
func TestLifecycleCorrectionLockIntegration(t *testing.T) {
	statements := &auditTailStatements{}
	st, ctx, tasks := correctionStore(t, statements)
	workspace, _ := store.WorkspaceFromContext(ctx)
	holder, err := st.begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(t.Context()) //nolint:errcheck
	if err = lockLifecycleCorrections(ctx, holder, workspace); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context) <-chan correctionOutcome {
		done := make(chan correctionOutcome, 1)
		go func() {
			written, err := st.RecordLifecycleHistoryCorrections(ctx)
			done <- correctionOutcome{written, err}
		}()
		return done
	}

	bounded, stop := context.WithCancel(ctx)
	defer stop()
	ended := run(bounded)
	awaitCorrectionWaiter(t, st, workspace, ended)
	stop()
	if got := <-ended; got.err == nil || got.written != 0 {
		t.Fatalf("a run whose context ended returned %+v, want an error", got)
	}
	awaitCorrectionWaiter(t, st, workspace, nil)

	waiting := run(ctx)
	awaitCorrectionWaiter(t, st, workspace, waiting)
	violations, err := auditLifecycleWorkspaceTx(ctx, holder, workspace)
	if err != nil || len(violations) != 2 {
		t.Fatalf("violations=%+v err=%v, want 2", violations, err)
	}
	competing := store.PendingLifecycleCorrections(violations, nil)[0]
	if err = insertEvent(ctx, st.queries.WithTx(holder), competing.Event()); err != nil {
		t.Fatal(err)
	}
	if err = holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-waiting; got.err != nil || got.written != 1 {
		t.Fatalf("the waiting run returned %+v, want only the correction the holder did not write", got)
	}
	for _, id := range tasks {
		var count int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE task_id=$1 AND kind=$2`, id, store.TaskHistoryCorrected).Scan(&count); err != nil || count != 1 {
			t.Fatalf("task %s has %d corrections err=%v, want 1", id, count, err)
		}
	}
	runAuditTailIntegration(t, st, statements)
}

// gateWorkspaces are the two workspaces of a blocked upgrade.
var gateWorkspaces = []string{"gate-one", "gate-two"}

// seedGateHistory writes the history of an old installation: a valid and a bad
// task edge in each workspace, and in the first a bad edge of an order whose
// corrupt ID has the form of a credential. The events table gains its
// workspace column at version 8.
func seedGateHistory(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workspaceColumn bool) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	event := func(task string, job any, kind, payload string) {
		t.Helper()
		if workspaceColumn {
			exec(`INSERT INTO events (workspace_id,task_id,job_id,kind,actor_id,actor_role,payload_json,at) SELECT t.workspace_id,t.id,$2,$3,'fixture','system',$4::jsonb,clock_timestamp() FROM tasks t WHERE t.id=$1`, task, job, kind, payload)
			return
		}
		exec(`INSERT INTO events (task_id,job_id,kind,actor_id,actor_role,payload_json,at) VALUES ($1,$2,$3,'fixture','system',$4::jsonb,clock_timestamp())`, task, job, kind, payload)
	}
	for _, workspace := range gateWorkspaces {
		task := workspace + "-task"
		exec(`INSERT INTO workspaces (id,name) VALUES ($1,$1)`, workspace)
		exec(`INSERT INTO repos (workspace_id,name,url,default_base) VALUES ($1,'repo','https://example.test/repo','main')`, workspace)
		exec(`INSERT INTO tasks (id,workspace_id,source,title,escalation_level,repo_name,base_branch,branch,state,created_at) VALUES ($1,$2,'fixture',$1,'L2','repo','main',$1,'queued',now())`, task, workspace)
		event(task, nil, "task.created", `{"state":"queued"}`)
		event(task, nil, "task.state_changed", `{"from":"queued","to":"running","command":"dispatch.start"}`)
		event(task, nil, "task.state_changed", `{"from":"running","to":"claiming"}`)
	}
	task := gateWorkspaces[0] + "-task"
	exec(`INSERT INTO jobs (id,task_id,stage,harness,runner,confinement_tier,state,started_at) VALUES ($2,$1,'implement','fixture','fixture','fixture','completed',now())`, task, correctionSecret)
	event(task, correctionSecret, "work_order.created", `{"state":"queued"}`)
	event(task, correctionSecret, "work_order.updated", `{"state":"completed"}`)
}

func gateEvents(t *testing.T, ctx context.Context, pool *pgxpool.Pool, corrections bool) []string {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT e::text FROM events e WHERE (kind=$1)=$2 ORDER BY id`, store.TaskHistoryCorrected, corrections)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func gateVersion(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version) FROM conveyor_schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// gatePool opens a one-connection pool on a fresh schema that holds the bad
// history at version.
func gatePool(t *testing.T, ctx context.Context, version int) *pgxpool.Pool {
	t.Helper()
	_, schema := isolatedPool(t, "history_gate", nil)
	poolConfig, err := pgxpool.ParseConfig(integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
	poolConfig.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	seedAt := min(version, 8)
	if err = migrateControlPlaneToVersion(ctx, pool, seedAt); err != nil {
		t.Fatal(err)
	}
	seedGateHistory(t, ctx, pool, seedAt == 8)
	if seedAt < 8 {
		// Migration 8 updates events, which the append-only trigger of the
		// first migration refuses. An installation this old therefore reaches
		// the audit only when its operator has disabled that trigger.
		if _, err = pool.Exec(ctx, `ALTER TABLE events DISABLE TRIGGER events_append_only`); err != nil {
			t.Fatal(err)
		}
	}
	if err = migrateControlPlaneToVersion(ctx, pool, version); err != nil {
		t.Fatal(err)
	}
	return pool
}

// TestLifecycleCorrectionGateIntegration: a blocked upgrade stays refused and
// commits one correction for each fault through a pool of one connection, on a
// schema with and without the events workspace column. A second attempt is
// refused again and writes nothing.
func TestLifecycleCorrectionGateIntegration(t *testing.T) {
	for _, c := range []struct {
		name    string
		version int
	}{{"Version34", 34}, {"BeforeWorkspaceColumn", 7}} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			pool := gatePool(t, ctx, c.version)
			originals := gateEvents(t, ctx, pool, false)
			const refusal = "blocked by 3 non-canonical lifecycle edge(s)"
			err := Migrate(ctx, pool)
			if err == nil || strings.Contains(err.Error(), correctionSecret) {
				t.Fatalf("first attempt failed=%t, want a refusal without the raw order ID", err != nil)
			}
			if !strings.Contains(err.Error(), refusal) || strings.Contains(err.Error(), "record lifecycle history corrections") {
				t.Fatalf("first attempt err=%v, want only %q", err, refusal)
			}
			if got := gateVersion(t, ctx, pool); got != c.version {
				t.Fatalf("schema version=%d after the refusal, want %d", got, c.version)
			}
			rows, err := pool.Query(ctx, `SELECT t.workspace_id, e.task_id, COALESCE(e.job_id,''), e.actor_id, e.actor_role, e.payload_json->>'space', e.payload_json->>'entity',
				e.payload_json->>'from', e.payload_json->>'to', e.payload_json->>'prior_state', e.payload_json->>'reason',
				EXISTS (SELECT 1 FROM events o WHERE o.id=(e.payload_json->>'corrected_event_id')::bigint AND o.task_id=e.task_id AND o.kind IN ('task.state_changed','work_order.updated'))
				FROM events e JOIN tasks t ON t.id=e.task_id WHERE e.kind=$1`, store.TaskHistoryCorrected)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for rows.Next() {
				values, err := rows.Values()
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, fmt.Sprint(values...))
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			const absent = "edge is absent from the canonical table"
			gateOrder, _ := redact.New(nil).Redact(correctionSecret)
			want := []string{
				fmt.Sprint("gate-one", "gate-one-task", "", "startup-check", "system", "task", "gate-one-task", "running", "claiming", "running", absent, true),
				fmt.Sprint("gate-one", "gate-one-task", "", "startup-check", "system", "work_order", gateOrder, "", "completed", "queued", absent, true),
				fmt.Sprint("gate-two", "gate-two-task", "", "startup-check", "system", "task", "gate-two-task", "running", "claiming", "running", absent, true),
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("corrections=%q, want %q", got, want)
			}
			if c.version >= 8 {
				var misplaced int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM events e JOIN tasks t ON t.id=e.task_id WHERE e.workspace_id<>t.workspace_id`).Scan(&misplaced); err != nil || misplaced != 0 {
					t.Fatalf("events outside their task's workspace=%d err=%v", misplaced, err)
				}
			}
			corrections := gateEvents(t, ctx, pool, true)
			if err := Migrate(ctx, pool); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("second attempt err=%v, want %q", err, refusal)
			}
			if again := gateEvents(t, ctx, pool, true); !slices.Equal(again, corrections) {
				t.Fatalf("second attempt changed the corrections:\n got %q\nwant %q", again, corrections)
			}
			if after := gateEvents(t, ctx, pool, false); !slices.Equal(after, originals) {
				t.Fatalf("a refused upgrade changed earlier events:\n got %q\nwant %q", after, originals)
			}
			if got := gateVersion(t, ctx, pool); got != c.version {
				t.Fatalf("schema version=%d after the second refusal, want %d", got, c.version)
			}
		})
	}
	t.Run("EmptyHistoryUpgrades", func(t *testing.T) {
		pool, _ := isolatedPool(t, "history_gate_empty", nil)
		if err := migrateControlPlaneToVersion(t.Context(), pool, 35); err != nil {
			t.Fatal(err)
		}
		if got := gateVersion(t, t.Context(), pool); got != 35 || countCorrections(t, pool) != 0 {
			t.Fatalf("schema version=%d corrections=%d, want 35 and 0", got, countCorrections(t, pool))
		}
	})
}

// TestLifecycleCorrectionGateFailureIntegration: when the corrections cannot
// be written, the refusal still names the bad history and adds the write
// error, and no correction stays behind.
func TestLifecycleCorrectionGateFailureIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := gatePool(t, ctx, 34)
	attempts, remove := refuseCorrectionInserts(t, pool, 2)
	captured := captureDriverLog(t)
	err := Migrate(ctx, pool)
	requireSafeDriverFailure(t, err, captured)
	const failedStep = "record lifecycle history corrections: "
	var blocked *lifecycleBlockedError
	if !errors.As(err, &blocked) || !strings.Contains(err.Error(), "blocked by 3 non-canonical") || !strings.Contains(err.Error(), failedStep) {
		t.Fatalf("err=%v, want the refusal and the failed step", err)
	}
	if got := countCorrections(t, pool); got != 0 || attempts() != 2 {
		t.Fatalf("corrections=%d attempts=%d, want 0 after the second insert failed", got, attempts())
	}
	// The database's own error does hold the secret, so the checks above
	// looked for text that was really there.
	if _, rawErr := pool.Exec(ctx, `INSERT INTO events (workspace_id,task_id,kind,actor_id,actor_role,payload_json) SELECT workspace_id,id,$1::text,'fixture','system','{}'::jsonb FROM tasks LIMIT 1`, store.TaskHistoryCorrected); rawErr == nil || !strings.Contains(rawErr.Error(), correctionSecret) {
		t.Fatal("the fixture trigger did not raise the credential-shaped text")
	}
	remove()
	if err = Migrate(ctx, pool); !errors.As(err, &blocked) || strings.Contains(err.Error(), failedStep) {
		t.Fatalf("err=%v, want the refusal alone", err)
	}
	if got := countCorrections(t, pool); got != 3 || gateVersion(t, ctx, pool) != 34 {
		t.Fatalf("corrections=%d version=%d, want 3 and 34", got, gateVersion(t, ctx, pool))
	}
}

// auditTailStatements records the text of every statement of a pool.
type auditTailStatements struct {
	mu  sync.Mutex
	sql []string
}

func (s *auditTailStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sql = append(s.sql, data.SQL)
	return ctx
}

func (*auditTailStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (s *auditTailStatements) drain() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	drained := s.sql
	s.sql = nil
	return drained
}

// auditTailWorkspace makes a workspace with running tasks for one case, so no
// case depends on the mark another one left.
func auditTailWorkspace(t *testing.T, st *Store, tasks int) (context.Context, string, []string) {
	t.Helper()
	workspace := "audit-tail-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("startup-check")), workspace)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range tasks {
		id := core.NewTaskID()
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ctx, workspace, ids
}

func auditTailMove(taskID string, from, to core.TaskState) core.Event {
	return core.Event{TaskID: taskID, Kind: "task.state_changed", At: time.Now().UTC(), Payload: core.JSONPayload(map[string]any{"from": from, "to": to})}
}

func auditTailAppend(t *testing.T, st *Store, ctx context.Context, event core.Event) {
	t.Helper()
	if err := st.AppendEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
}

func auditTailStart(t *testing.T, st *Store, ctx context.Context, want int) map[store.LifecycleAuditStep][]int {
	t.Helper()
	steps := map[store.LifecycleAuditStep][]int{}
	written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{Observe: func(step store.LifecycleAuditStep, rows int) { steps[step] = append(steps[step], rows) }})
	if err != nil || written != want {
		t.Fatalf("the start wrote %d corrections, err=%v, want %d; steps=%v", written, err, want, steps)
	}
	return steps
}

func auditTailCorrected(t *testing.T, st *Store, ctx context.Context, workspace string) []int64 {
	t.Helper()
	rows, err := st.pool.Query(ctx, `SELECT (payload_json->>'corrected_event_id')::bigint FROM events WHERE workspace_id=$1 AND kind=$2 ORDER BY 1`, workspace, store.TaskHistoryCorrected)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// auditTailMark is the stored progress of a workspace.
func auditTailMark(t *testing.T, st *Store, workspace string) (progress string) {
	t.Helper()
	if err := st.pool.QueryRow(t.Context(), `SELECT progress FROM lifecycle_audit_heads WHERE workspace_id=$1`, workspace).Scan(&progress); err != nil {
		t.Fatal(err)
	}
	return progress
}

// auditTailFacts is the stored mark, states and ledger of a workspace.
func auditTailFacts(t *testing.T, st *Store, ctx context.Context, workspace string) []string {
	t.Helper()
	rows, err := st.pool.Query(ctx, `SELECT 'head '||h::text FROM lifecycle_audit_heads h WHERE workspace_id=$1
UNION ALL SELECT 'state '||s::text FROM lifecycle_audit_states s WHERE workspace_id=$1
UNION ALL SELECT 'event '||e::text FROM events e WHERE workspace_id=$1
UNION ALL SELECT 'counter '||r::text FROM workspace_activity_revisions r WHERE workspace_id=$1 ORDER BY 1`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func runAuditTailIntegration(t *testing.T, st *Store, statements *auditTailStatements) {
	t.Run("AuditTailIdle", func(t *testing.T) {
		ctx, workspace, tasks := auditTailWorkspace(t, st, 1)
		auditTailAppend(t, st, ctx, auditTailMove(tasks[0], core.TaskRunning, core.TaskClaiming))
		auditTailStart(t, st, ctx, 1)
		before := auditTailFacts(t, st, ctx, workspace)
		statements.drain()
		auditTailStart(t, st, ctx, 0)
		sent := statements.drain()
		read := map[string]int{}
		for _, query := range sent {
			read[query]++
			if strings.Contains(query, " events") || strings.Contains(query, "lifecycle_audit_states") {
				t.Fatalf("a start with nothing new sent %q", query)
			}
		}
		if read[lifecycleAuditMarkSQL] != 1 || read[lifecycleAuditCountersSQL] != 1 || len(sent) != 5 {
			t.Fatalf("a start with nothing new sent %q, want its lock, the mark and the counters in one transaction", sent)
		}
		if after := auditTailFacts(t, st, ctx, workspace); !slices.Equal(after, before) {
			t.Fatalf("a start with nothing new changed\n%q\nto\n%q", before, after)
		}
	})

	// The first check of thousands of events sends the same statements as the
	// check of a few, and only one of them reads the history in order.
	t.Run("AuditTailCost", func(t *testing.T) {
		counts := map[int][2]int{}
		for _, events := range []int{8, 4000} {
			ctx, workspace, tasks := auditTailWorkspace(t, st, 8)
			if _, err := st.pool.Exec(ctx, `INSERT INTO events (workspace_id,task_id,kind,actor_id,actor_role,payload_json,at)
SELECT $1,($2::text[])[1+n%8],'task.state_changed','fixture','system',
	CASE WHEN (n/8)%2=0 THEN '{"from":"running","to":"queued","command":"stage.advance"}' ELSE '{"from":"queued","to":"running","command":"dispatch.start"}' END::jsonb,
	clock_timestamp()+n*interval '1 microsecond' FROM generate_series(0,$3::int-1) AS n`, workspace, tasks, events); err != nil {
				t.Fatal(err)
			}
			// It follows the seeded events, which lie up to some milliseconds ahead.
			change := func(taskID string) core.Event {
				event := auditTailMove(taskID, core.TaskMerged, core.TaskRunning)
				event.At = event.At.Add(time.Minute)
				return event
			}
			auditTailAppend(t, st, ctx, change(tasks[0]))
			statements.drain()
			steps := auditTailStart(t, st, ctx, 2)
			if read := steps[store.LifecycleAuditReadHistory]; len(read) != 1 || read[0] < events {
				t.Fatalf("the first check read the history in parts of %v events, want one part with at least %d", read, events)
			}
			sent, ordered := statements.drain(), 0
			for _, query := range sent {
				if strings.Contains(query, lifecycleAuditOrderSQL) {
					ordered++
				}
			}
			counts[events] = [2]int{len(sent), ordered}

			// The same change afterwards reads the same, whatever is behind it.
			auditTailAppend(t, st, ctx, change(tasks[1]))
			steps = auditTailStart(t, st, ctx, 2)
			for _, step := range []store.LifecycleAuditStep{store.LifecycleAuditReadKeys, store.LifecycleAuditReadHistory, store.LifecycleAuditReadStates} {
				if !slices.Equal(steps[step], []int{1}) {
					t.Fatalf("after %d events one change read %v, want one row in %s", events, steps, step)
				}
			}
		}
		if counts[8] != counts[4000] || counts[8][1] != 1 {
			t.Fatalf("statements and ordered reads of the history by its size=%v, want equal counts and one ordered read", counts)
		}
	})

	// A transaction takes a low event ID and commits after a higher one was
	// checked.
	t.Run("AuditTailHeld", func(t *testing.T) {
		for _, commits := range []bool{true, false} {
			ctx, workspace, tasks := auditTailWorkspace(t, st, 2)
			auditTailStart(t, st, ctx, 0)
			held, err := st.begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Rollback(t.Context()) //nolint:errcheck
			low, err := insertEventWithID(ctx, st.queries.WithTx(held), auditTailMove(tasks[0], core.TaskRunning, core.TaskClaiming))
			if err != nil {
				t.Fatal(err)
			}
			auditTailAppend(t, st, ctx, core.Event{TaskID: tasks[1], Kind: "fixture.higher"})
			var highest int64
			var visible bool
			if err = st.pool.QueryRow(ctx, `SELECT max(id), bool_or(id=$2) FROM events WHERE workspace_id=$1`, workspace, low).Scan(&highest, &visible); err != nil || visible || highest <= low {
				t.Fatalf("held event %d visible=%t highest=%d err=%v, want it hidden below a higher one", low, visible, highest, err)
			}
			if steps := auditTailStart(t, st, ctx, 0); len(steps[store.LifecycleAuditReadKeys]) != 1 || steps[store.LifecycleAuditReadMaxID] != nil {
				t.Fatalf("steps=%v, want only the higher event read", steps)
			}
			if steps := auditTailStart(t, st, ctx, 0); steps[store.LifecycleAuditReadKeys] != nil {
				t.Fatalf("steps=%v, want the mark to cover the higher event", steps)
			}
			if !commits {
				if err = held.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
					t.Fatalf("steps=%v after the rollback, want nothing new", steps)
				}
				continue
			}
			if err = held.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			auditTailStart(t, st, ctx, 1)
			if got := auditTailCorrected(t, st, ctx, workspace); !slices.Equal(got, []int64{low}) {
				t.Fatalf("corrected events=%v, want %d", got, low)
			}
			auditTailStart(t, st, ctx, 0)
		}
	})

	// A writer holds the task row that a correction has to refer to, and then
	// commits its own event through the counter row.
	t.Run("AuditTailLocks", func(t *testing.T) {
		ctx, workspace, tasks := auditTailWorkspace(t, st, 1)
		auditTailStart(t, st, ctx, 0)
		auditTailAppend(t, st, ctx, auditTailMove(tasks[0], core.TaskRunning, core.TaskClaiming))
		writer, err := st.begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(t.Context()) //nolint:errcheck
		if _, err = writer.Exec(ctx, `SELECT 1 FROM tasks WHERE id=$1 FOR UPDATE`, tasks[0]); err != nil {
			t.Fatal(err)
		}
		if err = insertEvent(ctx, st.queries.WithTx(writer), core.Event{TaskID: tasks[0], Kind: "fixture.writer"}); err != nil {
			t.Fatal(err)
		}
		holder := int32(0)
		if err = writer.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
			t.Fatal(err)
		}
		done := make(chan correctionOutcome, 1)
		var steps []store.LifecycleAuditStep
		go func() {
			written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{Observe: func(step store.LifecycleAuditStep, _ int) { steps = append(steps, step) }})
			done <- correctionOutcome{written, err}
		}()
		bounded, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		for waiting := ""; !strings.Contains(waiting, "INSERT INTO events"); {
			select {
			case got := <-done:
				t.Fatalf("the start finished while the writer held the task row: %+v", got)
			default:
			}
			if err = st.pool.QueryRow(bounded, `SELECT COALESCE(max(query),'') FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, holder).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if err = writer.Commit(bounded); err != nil {
			t.Fatalf("the writer did not commit beside the start: %v", err)
		}
		if got := <-done; got.err != nil || got.written != 1 {
			t.Fatalf("the start returned %+v, want one correction", got)
		}
		// The writer's event moves the counters, so the start tries twice. The
		// first try gets past its wait and reaches the counters. In a deadlock
		// the server would end that try, and the second one would hide it.
		try := []store.LifecycleAuditStep{store.LifecycleAuditReadHead, store.LifecycleAuditReadCounters, store.LifecycleAuditReadKeys, store.LifecycleAuditReadStates,
			store.LifecycleAuditReadHistory, store.LifecycleAuditAppend, store.LifecycleAuditSaveStates, store.LifecycleAuditLockCounters}
		if want := append(slices.Repeat(try, 2), store.LifecycleAuditSaveHead); !slices.Equal(steps, want) {
			t.Fatalf("the start took the steps %v, want %v", steps, want)
		}
		if got := auditTailCorrected(t, st, ctx, workspace); len(got) != 1 {
			t.Fatalf("corrected events=%v, want one", got)
		}
		auditTailStart(t, st, ctx, 0)
	})

	// Another server commits an event during each try. A full check still keeps
	// its part, a comparison that moved counters spoil saves nothing, and the
	// start ends after a bounded number of tries.
	t.Run("AuditTailBusy", func(t *testing.T) {
		ctx, ws, tasks := auditTailWorkspace(t, st, 1)
		auditTailAppend(t, st, ctx, auditTailMove(tasks[0], core.TaskRunning, core.TaskClaiming))
		saved, tries, commits := []string{}, 0, 0
		written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{Observe: func(step store.LifecycleAuditStep, _ int) {
			switch step {
			case store.LifecycleAuditReadHead:
				tries++
				if commits > 0 {
					saved = append(saved, auditTailMark(t, st, ws))
				}
			case store.LifecycleAuditReadHistory:
				commits++
				auditTailAppend(t, st, ctx, core.Event{TaskID: tasks[0], Kind: "fixture.busy"})
			}
		}})
		if written != 1 || !errors.Is(err, store.ErrRetryable) || commits != tries || tries < 3 || tries > 10 {
			t.Fatalf("written=%d err=%v commits=%d tries=%d, want the first part and then a bounded end", written, err, commits, tries)
		}
		for _, mark := range saved {
			if mark != saved[0] || mark != auditTailMark(t, st, ws) {
				t.Fatalf("marks=%q, want the first part's mark to stay", saved)
			}
		}
		auditTailStart(t, st, ctx, 0)
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want everything covered once the writes end", steps)
		}
	})

	// A counter that is lower than the mark, or gone, never proves that nothing
	// is new.
	t.Run("AuditTailCounter", func(t *testing.T) {
		for _, change := range []string{`UPDATE workspace_activity_revisions SET event_count=event_count-2 WHERE workspace_id=$1`, `DELETE FROM workspace_activity_revisions WHERE workspace_id=$1`} {
			ctx, ws, tasks := auditTailWorkspace(t, st, 1)
			auditTailStart(t, st, ctx, 0)
			auditTailAppend(t, st, ctx, auditTailMove(tasks[0], core.TaskRunning, core.TaskClaiming))
			if _, err := st.pool.Exec(ctx, change, ws); err != nil {
				t.Fatal(err)
			}
			if steps := auditTailStart(t, st, ctx, 1); steps[store.LifecycleAuditReadMaxID] == nil || steps[store.LifecycleAuditReadKeys] != nil {
				t.Fatalf("steps=%v after %q, want a full check", steps, change)
			}
		}
	})

	// A stored state can be lost while the mark is good. The change is then not
	// judged as the first event of a new task or order.
	t.Run("AuditTailLostState", func(t *testing.T) {
		for _, c := range []struct {
			space       core.LifecycleSpace
			corrections int
		}{{core.TaskLifecycle, 1}, {core.WorkOrderLifecycle, 0}} {
			ctx, ws, tasks := auditTailWorkspace(t, st, 1)
			job := tasks[0] + "-order"
			if err := st.CreateJob(ctx, core.Job{ID: job, TaskID: tasks[0], Stage: core.StageImplement, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			auditTailAppend(t, st, ctx, core.Event{TaskID: tasks[0], JobID: job, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderQueued})})
			auditTailStart(t, st, ctx, 0)
			mark := auditTailMark(t, st, ws)
			result, err := st.pool.Exec(ctx, `DELETE FROM lifecycle_audit_states WHERE workspace_id=$1 AND space=$2`, ws, string(c.space))
			if err != nil {
				t.Fatal(err)
			}
			if n := result.RowsAffected(); n != 1 {
				t.Fatalf("%d states of %s lost, want 1", n, c.space)
			}
			if after := auditTailMark(t, st, ws); after != mark {
				t.Fatalf("the mark changed from %s to %s", mark, after)
			}
			change := core.Event{TaskID: tasks[0], JobID: job, Kind: "work_order.claimed"}
			if c.space == core.TaskLifecycle {
				change = auditTailMove(tasks[0], core.TaskQueued, core.TaskRunning)
			}
			auditTailAppend(t, st, ctx, change)
			steps := auditTailStart(t, st, ctx, c.corrections)
			if prior := steps[store.LifecycleAuditReadPrior]; len(prior) != 1 || prior[0] == 0 || steps[store.LifecycleAuditReadMaxID] == nil {
				t.Fatalf("a lost %s state took the steps %v, want its earlier events found and then a full check", c.space, steps)
			}
			events, err := st.ListEvents(ctx, tasks[0])
			if err != nil {
				t.Fatal(err)
			}
			want, got := map[store.LifecycleCorrectionKey]bool{}, map[store.LifecycleCorrectionKey]bool{}
			for _, pending := range store.PendingLifecycleCorrections(store.AuditLifecycleHistory(events), nil) {
				want[pending.Correction.Key()] = true
			}
			for _, event := range events {
				if event.Kind == store.TaskHistoryCorrected {
					key, err := store.DecodeLifecycleCorrectionKey(event.Payload)
					if err != nil {
						t.Fatal(err)
					}
					got[key] = true
				}
			}
			if len(want) != c.corrections || !maps.Equal(got, want) {
				t.Fatalf("corrected %v after a lost %s state, the full audit finds %v", got, c.space, want)
			}
			if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
				t.Fatalf("steps=%v, want the full check to cover everything", steps)
			}
		}
	})

	// One commit adds an event to the judged part of a full check and a later
	// event of the same task behind it, exactly between the count of that part
	// and the ordered read.
	t.Run("AuditTailJoined", func(t *testing.T) {
		ctx, ws, tasks := auditTailWorkspace(t, st, 2)
		joined, other := tasks[0], tasks[1]
		base := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
		move := func(task string, second int, from, to core.TaskState) core.Event {
			event := auditTailMove(task, from, to)
			event.At = base.Add(time.Duration(second) * time.Second)
			return event
		}
		auditTailAppend(t, st, ctx, move(other, 10, core.TaskRunning, core.TaskQueued))
		held, err := st.begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Rollback(t.Context()) //nolint:errcheck
		var pair [2]int64
		for i, event := range []core.Event{move(joined, 5, core.TaskRunning, core.TaskQueued), move(joined, 20, core.TaskQueued, core.TaskRunning)} {
			if pair[i], err = insertEventWithID(ctx, st.queries.WithTx(held), event); err != nil {
				t.Fatal(err)
			}
		}
		// This event has a higher ID, so the pair lies below the check's floor.
		auditTailAppend(t, st, ctx, move(other, 30, core.TaskQueued, core.TaskRunning))
		visible := func() (n int64) {
			t.Helper()
			if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE id=ANY($1)`, pair[:]).Scan(&n); err != nil {
				t.Error(err)
			}
			return n
		}
		var prefixes []int
		var steps []store.LifecycleAuditStep
		written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{PartEvents: 3, Observe: func(step store.LifecycleAuditStep, rows int) {
			steps = append(steps, step)
			if step != store.LifecycleAuditReadPrefix {
				return
			}
			if prefixes = append(prefixes, rows); len(prefixes) == 1 {
				if n := visible(); n != 0 {
					t.Errorf("%d events of the pair are visible before their commit", n)
				}
				if err := held.Commit(ctx); err != nil {
					t.Error(err)
				}
				if n := visible(); n != 2 {
					t.Errorf("%d events of the pair are visible after their commit, want 2", n)
				}
			}
		}})
		if err != nil || written != 0 {
			t.Fatalf("written=%d err=%v steps=%v, want no correction of a valid history", written, err, steps)
		}
		if want := []int{3, 4, 4}; len(prefixes) < 3 || !slices.Equal(prefixes[:3], want) {
			t.Fatalf("counts of the judged part=%v, want %v: before the read, after it, and at the next try", prefixes, want)
		}
		first := slices.Index(steps, store.LifecycleAuditReadPrefix)
		refused := []store.LifecycleAuditStep{store.LifecycleAuditReadPrefix, store.LifecycleAuditReadStates, store.LifecycleAuditReadRecorded, store.LifecycleAuditReadHistory, store.LifecycleAuditReadPrefix, store.LifecycleAuditReadHead}
		if !slices.Equal(steps[first:first+len(refused)], refused) {
			t.Fatalf("steps=%v, want the part to write nothing and to end with its second count", steps)
		}
		var corrections, last int64
		if err = st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM events WHERE workspace_id=$1 AND kind=$2),(SELECT last_id FROM lifecycle_audit_states WHERE workspace_id=$1 AND entity=$3)`,
			ws, store.TaskHistoryCorrected, joined).Scan(&corrections, &last); err != nil {
			t.Fatal(err)
		}
		if mark := auditTailMark(t, st, ws); corrections != 0 || last != pair[1] || !strings.Contains(mark, `"complete":true`) || !strings.Contains(mark, `"judged":6,`) {
			t.Fatalf("corrections=%d last event of the task=%d mark=%s, want none, %d and all 6 events judged", corrections, last, mark, pair[1])
		}
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want both events covered", steps)
		}
	})

	// It comes last, because its trigger and sequence stay in the schema.
	t.Run("AuditTailRefusal", func(t *testing.T) {
		ctx, workspace, tasks := auditTailWorkspace(t, st, 2)
		auditTailStart(t, st, ctx, 0)
		for _, id := range tasks {
			auditTailAppend(t, st, ctx, auditTailMove(id, core.TaskRunning, core.TaskClaiming))
		}
		before := auditTailFacts(t, st, ctx, workspace)
		attempts, remove := refuseCorrectionInserts(t, st.pool, 2)
		captured := captureDriverLog(t)
		written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{})
		if err == nil || written != 0 || attempts() != 2 {
			t.Fatalf("written=%d attempts=%d failed=%t, want the second insert refused", written, attempts(), err != nil)
		}
		requireSafeDriverFailure(t, err, captured)
		if after := auditTailFacts(t, st, ctx, workspace); !slices.Equal(after, before) {
			t.Fatalf("a refused page changed\n%q\nto\n%q", before, after)
		}
		remove()
		auditTailStart(t, st, ctx, 2)
		if after := auditTailFacts(t, st, ctx, workspace); slices.Equal(after, before) {
			t.Fatal("the page without the refusal stored nothing, so the comparison above proves nothing")
		}
	})
}
