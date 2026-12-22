package s2log

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/logtest"
)

// Tests accept driver DSNs only, and never create, drop or clear a database.
func integrationDB(t *testing.T) *sql.DB {
	t.Helper()
	raw := os.Getenv("CONVEYOR_TEST_SINGLESTORE_URL")
	if raw == "" {
		t.Skip("CONVEYOR_TEST_SINGLESTORE_URL is unset")
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	if !strings.HasSuffix(cfg.DBName, "_test") {
		t.Fatal("SingleStore integration database must end in _test")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 10 * time.Second
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	cfg.Params = map[string]string{"time_zone": "'+00:00'", "sql_mode": "'STRICT_ALL_TABLES'"}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(16)
	t.Cleanup(func() { db.Close() })
	if err = db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = EnsureSchema(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}
func TestSingleStoreLogConformance(t *testing.T) {
	logtest.Run(t, func(t *testing.T) eventlog.Store { return New(integrationDB(t)) })
}
func TestCallerTransactionIntegration(t *testing.T) {
	db := integrationDB(t)
	st := New(db)
	ws := t.Name() + time.Now().Format("150405.000000000")
	stream := eventlog.StreamID("task/atomic")
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx := WithTx(t.Context(), tx)
	if _, err = st.Append(ctx, ws, stream, eventlog.ExpectNew, []eventlog.NewEvent{{Kind: "created"}}); err != nil {
		t.Fatal(err)
	}
	if head, err := st.Head(ctx, ws, stream); err != nil || head != 1 {
		t.Fatalf("inside tx: %d %v", head, err)
	}
	if head, err := st.Head(t.Context(), ws, stream); err != nil || head != 0 {
		t.Fatalf("before commit: %d %v", head, err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if head, err := st.Head(context.Background(), ws, stream); err != nil || head != 0 {
		t.Fatalf("after rollback: %d %v", head, err)
	}
	tx, err = db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = st.Append(WithTx(t.Context(), tx), ws, stream, eventlog.ExpectNew, []eventlog.NewEvent{{Kind: "created"}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if head, err := st.Head(t.Context(), ws, stream); err != nil || head != 1 {
		t.Fatalf("after commit: %d %v", head, err)
	}
}

func TestScopedReadsAndAppendRecencyIntegration(t *testing.T) {
	db := integrationDB(t)
	st := New(db)
	ctx := t.Context()
	ws := t.Name() + time.Now().Format("150405.000000000")
	other := ws + "-other"
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := old.Add(24 * time.Hour)
	for _, item := range []struct {
		workspace string
		stream    eventlog.StreamID
		at        time.Time
	}{
		{ws, "task/a", newer}, {ws, "task/b", newer}, {other, "task/a", newer},
		{ws, "task/a", old}, {ws, "task/b", old}, {ws, "task/a", old},
	} {
		if _, err := st.Append(ctx, item.workspace, item.stream, eventlog.ExpectAny, []eventlog.NewEvent{{Kind: "created", At: item.at}}); err != nil {
			t.Fatal(err)
		}
	}
	stream, err := st.Read(ctx, ws, "task/a", 1, 1)
	if err != nil || len(stream) != 1 || stream[0].Workspace != ws || stream[0].Stream != "task/a" || stream[0].Version != 2 || stream[0].Position != 3 {
		t.Fatalf("stream after version: %+v, %v", stream, err)
	}
	tail, err := st.Tail(ctx, ws, 2, 2)
	if err != nil || len(tail) != 2 || tail[0].Workspace != ws || tail[0].Stream != "task/a" || tail[0].Position != 3 || tail[1].Workspace != ws || tail[1].Stream != "task/b" || tail[1].Position != 4 {
		t.Fatalf("tail after position: %+v, %v", tail, err)
	}
	rows, err := db.QueryContext(ctx, `SELECT position, stream_id, at FROM event_log WHERE workspace_id=? ORDER BY position DESC LIMIT 2`, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var positions []int64
	for rows.Next() {
		var position int64
		var stream string
		var at time.Time
		if err := rows.Scan(&position, &stream, &at); err != nil {
			t.Fatal(err)
		}
		if (position == 5 && stream != "task/a") || (position == 4 && stream != "task/b") {
			t.Errorf("recent position %d has stream %q", position, stream)
		}
		if !at.Equal(old) {
			t.Errorf("recent append timestamp = %v, want backdated %v", at, old)
		}
		positions = append(positions, position)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || positions[0] != 5 || positions[1] != 4 {
		t.Fatalf("recent positions = %v", positions)
	}
}

// The rows an append locks, by table: the workspace position first, then the
// stream head. The job index row is written after both.
const (
	positionRow = "event_log_positions"
	headRow     = "event_log_streams"
	indexRow    = "event_log_job_index"
)

// lockPhase bounds each wait of the lock tests. A wait polls the server's own
// view of the state it needs, so elapsed time never decides an outcome.
const lockPhase = 5 * time.Second

// claimFixture is one committed, available job at stream version 1, and the
// claim that moves it to version 2. Its times are whole microseconds in UTC.
type claimFixture struct {
	db        *sql.DB
	log       *Store
	ws        string
	stream    eventlog.StreamID
	claimedAt time.Time
}

func newClaimFixture(t *testing.T, db *sql.DB) *claimFixture {
	t.Helper()
	enqueuedAt := time.Date(2026, 11, 1, 12, 0, 0, 123456000, time.UTC)
	f := &claimFixture{db: db, log: New(db), ws: t.Name() + time.Now().Format("150405.000000000"), stream: jobindex.StreamFor("demo", "k"), claimedAt: enqueuedAt.Add(time.Minute)}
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

// sessionID is the node and connection pair that names a session in
// information_schema.MV_BLOCKED_QUERIES.
type sessionID struct{ node, id int64 }

// lockSession is one pinned connection.
type lockSession struct {
	name string
	conn *sql.Conn
	id   sessionID
}

// lockStep is one statement, or one append, that a session runs in its open
// transaction and that can wait for a row lock. value and err are set before
// done closes.
type lockStep struct {
	session *lockSession
	what    string
	done    chan struct{}
	value   int64
	err     error
}

func (s *lockStep) finished() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// blockedOn is one row the server shows for a waiting statement.
type blockedOn struct {
	blocker   sessionID
	kind      string
	statement string
}

// lockFixture runs one append against sessions that hold or probe the rows
// it locks.
type lockFixture struct {
	*claimFixture
	ctx      context.Context
	observer *lockSession
	sessions []*lockSession
	steps    []*lockStep
}

func newLockFixture(t *testing.T, db *sql.DB) *lockFixture {
	t.Helper()
	// t.Context ends before cleanups run, which would cancel the sessions'
	// transactions before the cleanup below joins them.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	f := &lockFixture{claimFixture: newClaimFixture(t, db), ctx: ctx}
	// Cancelling rolls back every open transaction and stops every statement
	// that still waits, so the steps end before the pool closes.
	t.Cleanup(func() {
		cancel()
		deadline := time.After(lockPhase)
		for _, step := range f.steps {
			select {
			case <-step.done:
			case <-deadline:
				t.Errorf("%s did not stop: %s", step.session.name, step.what)
				return
			}
		}
		for _, s := range f.sessions {
			_ = s.conn.Close()
		}
	})
	f.observer = f.session(t, "observer")
	return f
}

func (f *lockFixture) session(t *testing.T, name string) *lockSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, lockPhase)
	defer cancel()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatalf("connect the %s session: %v", name, err)
	}
	s := &lockSession{name: name, conn: conn}
	f.sessions = append(f.sessions, s)
	if err := conn.QueryRowContext(ctx, `SELECT @@aggregator_id, CONNECTION_ID()`).Scan(&s.id.node, &s.id.id); err != nil {
		t.Fatalf("identify the %s session: %v", name, err)
	}
	return s
}

// begin opens a transaction that lives until the test ends it or the fixture
// stops.
func (f *lockFixture) begin(t *testing.T, s *lockSession) *sql.Tx {
	t.Helper()
	tx, err := s.conn.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatalf("%s: begin: %v", s.name, err)
	}
	return tx
}

func (f *lockFixture) start(s *lockSession, what string, run func() (int64, error)) *lockStep {
	step := &lockStep{session: s, what: what, done: make(chan struct{})}
	f.steps = append(f.steps, step)
	go func() {
		defer close(step.done)
		step.value, step.err = run()
	}()
	return step
}

// lock selects one existing row by its whole primary key, for update.
func (f *lockFixture) lock(s *lockSession, tx *sql.Tx, table string) *lockStep {
	query, args := `SELECT version FROM `+table+` WHERE workspace_id = ? AND stream_id = ? FOR UPDATE`, []any{f.ws, string(f.stream)}
	if table == positionRow {
		query, args = `SELECT position FROM `+table+` WHERE workspace_id = ? FOR UPDATE`, []any{f.ws}
	}
	return f.start(s, "lock the "+table+" row", func() (int64, error) {
		var value int64
		err := tx.QueryRowContext(f.ctx, query, args...).Scan(&value)
		return value, err
	})
}

// observe reads what the server shows blocking the statement s runs.
func (f *lockFixture) observe(ctx context.Context, s *lockSession) ([]blockedOn, error) {
	rows, err := f.observer.conn.QueryContext(ctx, `
SELECT COALESCE(BLOCKING_NODE_ID, 0), COALESCE(BLOCKING_ID, 0), COALESCE(BLOCKING_TYPE, ''), COALESCE(QUERY_TEXT, '')
FROM information_schema.MV_BLOCKED_QUERIES
WHERE NODE_ID = ? AND ID = ?`, s.id.node, s.id.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []blockedOn
	for rows.Next() {
		var b blockedOn
		if err := rows.Scan(&b.blocker.node, &b.blocker.id, &b.kind, &b.statement); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// await polls until ready reports true for what the server shows of step's
// session. It fails when the phase ends first.
func (f *lockFixture) await(t *testing.T, step *lockStep, phase string, ready func([]blockedOn) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, lockPhase)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	var last []blockedOn
	for {
		seen, err := f.observe(ctx, step.session)
		if err == nil {
			if len(seen) > 0 {
				last = seen
			}
			if ready(seen) {
				return
			}
		} else if ctx.Err() == nil {
			t.Fatalf("%s: observe %s: %v", phase, step.session.name, err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: not reached for %s stream %s: %s %+v %s, finished=%v; last seen blocked %+v",
				phase, f.ws, f.stream, step.session.name, step.session.id, step.what, step.finished(), last)
		case <-ticker.C:
		}
	}
}

// requireBlocked waits until the server shows step's session waiting for a
// row lock of blocker's session, in a statement on table, and for no other
// session.
func (f *lockFixture) requireBlocked(t *testing.T, phase string, step *lockStep, blocker *lockSession, table string) {
	t.Helper()
	f.await(t, step, phase, func(seen []blockedOn) bool {
		if step.finished() {
			t.Fatalf("%s: %s %+v did not wait for %s %+v on %s: %s finished with %d, %v",
				phase, step.session.name, step.session.id, blocker.name, blocker.id, table, step.what, step.value, step.err)
		}
		for _, b := range seen {
			if b.blocker != blocker.id || !strings.Contains(b.kind, "row lock") || !strings.Contains(b.statement, table) {
				return false
			}
		}
		return len(seen) > 0
	})
}

// requireDone waits for step's own result.
func (f *lockFixture) requireDone(t *testing.T, phase string, step *lockStep) int64 {
	t.Helper()
	f.await(t, step, phase, func([]blockedOn) bool { return step.finished() })
	if step.err != nil {
		t.Fatalf("%s: %s: %s: %v", phase, step.session.name, step.what, step.err)
	}
	return step.value
}

// requireFree locks table's row in a probe session while the append waits,
// which proves that the append does not hold it, and rolls the probe back.
func (f *lockFixture) requireFree(t *testing.T, phase string, table string, waiting *lockStep) {
	t.Helper()
	probe := f.session(t, "probe of "+table)
	tx := f.begin(t, probe)
	step := f.lock(probe, tx, table)
	f.await(t, step, phase, func(seen []blockedOn) bool {
		locked := slices.ContainsFunc(seen, func(b blockedOn) bool { return strings.Contains(b.kind, "row lock") })
		if locked && !step.finished() {
			t.Fatalf("%s: the %s row is already locked: %s %+v waits %+v, and %s is %+v",
				phase, table, probe.name, probe.id, seen, waiting.session.name, waiting.session.id)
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

func (f *lockFixture) rollback(t *testing.T, s *lockSession, tx *sql.Tx) {
	t.Helper()
	if err := tx.Rollback(); err != nil {
		t.Fatalf("%s: rollback: %v", s.name, err)
	}
}

// TestSingleStoreAppendLockOrderIntegration: an append locks the workspace
// position row, then the stream head row, then writes the job index row, and
// holds both locks until its caller commits (component-durable-queue,
// rule 4). Each case holds one of the two rows and asks SingleStore which
// session waits for which.
func TestSingleStoreAppendLockOrderIntegration(t *testing.T) {
	db := integrationDB(t)
	for _, held := range []string{positionRow, headRow} {
		t.Run("holding_"+held, func(t *testing.T) {
			f := newLockFixture(t, db)
			holder, appender := f.session(t, "holder"), f.session(t, "appender")
			positionProbe, headProbe := f.session(t, "position probe"), f.session(t, "head probe")
			holderTx, appendTx := f.begin(t, holder), f.begin(t, appender)
			positionTx, headTx := f.begin(t, positionProbe), f.begin(t, headProbe)

			f.requireDone(t, "hold the "+held+" row", f.lock(holder, holderTx, held))
			claim := f.claim(t)
			appending := f.start(appender, "append the claim at head 1", func() (int64, error) {
				head, err := f.log.Append(WithTx(f.ctx, appendTx), f.ws, f.stream, 1, claim)
				return int64(head), err
			})
			f.requireBlocked(t, "the append waits for the held row", appending, holder, held)

			var position *lockStep
			if held == positionRow {
				f.requireFree(t, "the append does not lock the stream head before the position", headRow, appending)
			} else {
				f.requireFree(t, "the append does not touch the job index before it holds the stream head", indexRow, appending)
				position = f.lock(positionProbe, positionTx, positionRow)
				f.requireBlocked(t, "the append already holds the position", position, appender, positionRow)
			}

			f.rollback(t, holder, holderTx)
			if head := f.requireDone(t, "the append finishes once the row is free", appending); head != 2 {
				t.Fatalf("append returned head %d, want 2", head)
			}
			if position == nil {
				position = f.lock(positionProbe, positionTx, positionRow)
			}
			head := f.lock(headProbe, headTx, headRow)
			f.requireBlocked(t, "the append holds the position until its caller commits", position, appender, positionRow)
			f.requireBlocked(t, "the append holds the stream head until its caller commits", head, appender, headRow)

			if err := appendTx.Commit(); err != nil {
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
			if got, err := f.log.Head(f.ctx, f.ws, f.stream); err != nil || got != 2 {
				t.Fatalf("durable head=%d err=%v, want 2", got, err)
			}
		})
	}
}

func equalRows(a, b jobindex.Row) bool {
	return a.Workspace == b.Workspace && a.Stream == b.Stream && a.Kind == b.Kind && a.State == b.State &&
		a.Generation == b.Generation && a.Version == b.Version && a.NextAt.Equal(b.NextAt) && a.ClaimedAt.Equal(b.ClaimedAt)
}

// TestSingleStoreClaimRollbackRestoresJobIndexRowIntegration: a claim inside
// a caller's transaction changes an existing index row there, a rollback
// restores the whole old row with the old history and head, and a commit
// leaves the row of a full fold (component-durable-queue, step 6).
func TestSingleStoreClaimRollbackRestoresJobIndexRowIntegration(t *testing.T) {
	db := integrationDB(t)
	f := newClaimFixture(t, db)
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
	claimInTx := func() *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		inside := WithTx(ctx, tx)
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
	if err := claimInTx().Rollback(); err != nil {
		t.Fatal(err)
	}
	head, row, events := stored()
	if !equalRows(row, oldRow) {
		t.Fatalf("index row survived the rollback: %+v, want %+v", row, oldRow)
	}
	if head != oldHead || !reflect.DeepEqual(events, oldEvents) {
		t.Fatalf("after rollback head=%d events=%+v, want head %d events %+v", head, events, oldHead, oldEvents)
	}

	if err := claimInTx().Commit(); err != nil {
		t.Fatal(err)
	}
	head, row, events = stored()
	job, err := jobindex.Fold(f.ws, f.stream, events)
	if err != nil {
		t.Fatal(err)
	}
	if want := jobindex.RowOf(job); head != 2 || len(events) != 2 || !equalRows(row, want) || row.State != jobindex.StateRunning {
		t.Fatalf("after commit head=%d events=%d row=%+v, full fold=%+v", head, len(events), row, want)
	}
}

// tableIndex is one index of a table: whether it is the primary key, whether
// it is unique, as a primary key also is, and its columns in key order.
type tableIndex struct {
	name    string
	primary bool
	unique  bool
	columns []string
}

var schemaIndex = regexp.MustCompile(`(?i)\b(PRIMARY KEY|UNIQUE(?:\s+(?:KEY|INDEX))?|SORT KEY|SHARD KEY|KEY|INDEX)\s*(\w*)\s*\(([^)]*)\)`)

// schemaIndexes reads a table's indexes from the driver's DDL.
func schemaIndexes(t *testing.T, table string) []tableIndex {
	t.Helper()
	for _, statement := range strings.Split(Schema, ";") {
		if !strings.Contains(statement, "TABLE IF NOT EXISTS "+table+" (") {
			continue
		}
		var out []tableIndex
		for _, match := range schemaIndex.FindAllStringSubmatch(statement, -1) {
			kind := strings.ToUpper(match[1])
			columns := strings.Split(match[3], ",")
			for i := range columns {
				columns[i] = strings.TrimSpace(columns[i])
			}
			primary := kind == "PRIMARY KEY"
			out = append(out, tableIndex{name: strings.TrimSpace(match[1] + " " + match[2]), primary: primary, unique: primary || strings.HasPrefix(kind, "UNIQUE"), columns: columns})
		}
		return out
	}
	t.Fatalf("Schema does not create %s", table)
	return nil
}

// liveIndexes reads a table's indexes from the test database. The server's
// constraint type tells a primary key from a unique secondary index.
func liveIndexes(t *testing.T, ctx context.Context, db *sql.DB, table string) []tableIndex {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
SELECT s.INDEX_NAME, COALESCE(c.CONSTRAINT_TYPE, ''), s.NON_UNIQUE, s.COLUMN_NAME
FROM information_schema.STATISTICS s
LEFT JOIN information_schema.TABLE_CONSTRAINTS c
  ON c.TABLE_SCHEMA = s.TABLE_SCHEMA AND c.TABLE_NAME = s.TABLE_NAME AND c.CONSTRAINT_NAME = s.INDEX_NAME
WHERE s.TABLE_SCHEMA = DATABASE() AND s.TABLE_NAME = ?
ORDER BY s.INDEX_NAME, s.SEQ_IN_INDEX`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []tableIndex
	for rows.Next() {
		var name, constraint, column string
		var nonUnique int
		if err := rows.Scan(&name, &constraint, &nonUnique, &column); err != nil {
			t.Fatal(err)
		}
		if len(out) == 0 || out[len(out)-1].name != name {
			out = append(out, tableIndex{name: name, primary: constraint == "PRIMARY KEY", unique: nonUnique == 0})
		}
		out[len(out)-1].columns = append(out[len(out)-1].columns, column)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// requireStreamKeys checks that event_log's stream key is an index without
// uniqueness, that no unique index of event_log implies a unique stream
// version, and that a stream head row has the primary key. A unique secondary
// index on the same columns is not enough.
func requireStreamKeys(t *testing.T, source string, events, heads []tableIndex) {
	t.Helper()
	streamKey, headKey := []string{"workspace_id", "stream_id", "version"}, []string{"workspace_id", "stream_id"}
	found := false
	for _, index := range events {
		if slices.Equal(index.columns, streamKey) && !index.unique {
			found = true
		}
		implied := !slices.ContainsFunc(index.columns, func(column string) bool { return !slices.Contains(streamKey, column) })
		if index.unique && implied {
			t.Fatalf("%s: event_log index %s %v is unique, so stream versions no longer depend on the append's locks alone", source, index.name, index.columns)
		}
	}
	if !found {
		t.Fatalf("%s: event_log has no index on %v: %+v", source, streamKey, events)
	}
	if !slices.ContainsFunc(heads, func(index tableIndex) bool { return index.primary && slices.Equal(index.columns, headKey) }) {
		t.Fatalf("%s: event_log_streams has no primary key on %v: %+v", source, headKey, heads)
	}
}

// TestSingleStoreStreamVersionsStayUniqueIntegration: no unique key guards a
// stream's versions on SingleStore, so only the append's locks and version
// check do. Two writers that expect the same head, at once and one after the
// other with an append to another stream between them, leave one winner, one
// version conflict that writes nothing, and no duplicate version
// (component-durable-queue, rule 4).
func TestSingleStoreStreamVersionsStayUniqueIntegration(t *testing.T) {
	db := integrationDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	requireStreamKeys(t, "Schema", schemaIndexes(t, "event_log"), schemaIndexes(t, "event_log_streams"))
	requireStreamKeys(t, "live database", liveIndexes(t, ctx, db, "event_log"), liveIndexes(t, ctx, db, "event_log_streams"))

	log := New(db)
	ws := t.Name() + time.Now().Format("150405.000000000")
	const third = eventlog.StreamID("task/third")
	type result struct {
		writer string
		head   eventlog.Version
		err    error
	}
	write := func(stream eventlog.StreamID, expected eventlog.Version, writer string) result {
		head, err := log.Append(ctx, ws, stream, expected, []eventlog.NewEvent{{Kind: "raced", ActorID: writer}})
		return result{writer: writer, head: head, err: err}
	}
	var position int64
	appendThird := func(step string) {
		t.Helper()
		if _, err := log.Append(ctx, ws, third, eventlog.ExpectAny, []eventlog.NewEvent{{Kind: "third"}}); err != nil {
			t.Fatalf("%s: append to the third stream: %v", step, err)
		}
		position++
	}
	// check requires one winner and one conflict at expected, and the stored
	// state that only the winner's append leaves.
	check := func(step string, stream eventlog.StreamID, expected eventlog.Version, results [2]result) {
		t.Helper()
		var winner string
		for _, r := range results {
			var conflict *eventlog.VersionConflictError
			switch {
			case r.err == nil && winner == "":
				if r.head != expected+1 {
					t.Fatalf("%s: %s won with head %d, want %d", step, r.writer, r.head, expected+1)
				}
				winner = r.writer
			case r.err == nil:
				t.Fatalf("%s: %s and %s both appended at expected version %d", step, winner, r.writer, expected)
			case !errors.As(r.err, &conflict) || conflict.Expected != expected || conflict.Actual != expected+1:
				t.Fatalf("%s: %s failed with %v, want a version conflict at %d", step, r.writer, r.err, expected)
			}
		}
		if winner == "" {
			t.Fatalf("%s: no writer won: %+v", step, results)
		}
		position++
		if head, err := log.Head(ctx, ws, stream); err != nil || head != expected+1 {
			t.Fatalf("%s: head=%d err=%v, want %d", step, head, err, expected+1)
		}
		events, err := log.Read(ctx, ws, stream, expected, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].ActorID != winner || events[0].Version != expected+1 {
			t.Fatalf("%s: events after version %d=%+v, want one by %s", step, expected, events, winner)
		}
	}
	// checkWorkspace requires every counted append, and nothing else, in the
	// workspace's position, and reads event_log itself for duplicates.
	checkWorkspace := func(step string) {
		t.Helper()
		var stored int64
		if err := db.QueryRowContext(ctx, `SELECT position FROM event_log_positions WHERE workspace_id = ?`, ws).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != position {
			t.Fatalf("%s: workspace position=%d, want %d", step, stored, position)
		}
		rows, err := db.QueryContext(ctx, `
SELECT stream_id, version, COUNT(*)
FROM event_log
WHERE workspace_id = ?
GROUP BY stream_id, version
HAVING COUNT(*) > 1
ORDER BY stream_id, version`, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var duplicates []string
		for rows.Next() {
			var stream string
			var version, count int64
			if err := rows.Scan(&stream, &version, &count); err != nil {
				t.Fatal(err)
			}
			duplicates = append(duplicates, fmt.Sprintf("%s@%d x%d", stream, version, count))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(duplicates) > 0 {
			t.Fatalf("%s: duplicate stream versions in event_log: %v", step, duplicates)
		}
	}

	targets := []eventlog.StreamID{"task/raced-a", "task/raced-b"}
	heads := map[eventlog.StreamID]eventlog.Version{}
	for round := range 32 {
		stream := targets[round%len(targets)]
		step := fmt.Sprintf("round %d, %s, at once", round, stream)
		start := make(chan struct{})
		finished := make(chan result, 2)
		for _, writer := range []string{"writer-1", "writer-2"} {
			go func() {
				<-start
				finished <- write(stream, heads[stream], writer)
			}()
		}
		close(start)
		check(step, stream, heads[stream], [2]result{<-finished, <-finished})
		heads[stream]++
		appendThird(step)
		checkWorkspace(step)

		step = fmt.Sprintf("round %d, %s, staggered", round, stream)
		first := write(stream, heads[stream], "writer-1")
		appendThird(step)
		check(step, stream, heads[stream], [2]result{first, write(stream, heads[stream], "writer-2")})
		heads[stream]++
		checkWorkspace(step)
	}
}
