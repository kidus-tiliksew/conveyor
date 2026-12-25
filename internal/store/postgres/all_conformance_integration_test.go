package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// conformanceSchema is the one migrated schema that the conformance run and
// the ordinary identity tests share. The migrations take seconds on a slow CI
// runner, so the schema is migrated once per test binary, and each fixture
// starts with a reset that undoes only what the last one changed. Tests that
// use it run serially. A test that changes the schema itself, or that reads
// how it was installed, takes a schema of its own (newInstalledIdentityStore).
var conformanceSchema struct {
	once sync.Once
	err  error
	*fixtureSchema
}

const (
	// fixtureResetLimit bounds one reset, so a blocked reset fails long before
	// the test binary's own limit.
	fixtureResetLimit = 30 * time.Second
	// fixtureCloseLimit bounds the wait for a finished fixture's connections,
	// and the reset's wait for one lock. Only a leak ever reaches it.
	fixtureCloseLimit = 5 * time.Second
)

// fixtureSchema is one migrated schema and the store that uses it now.
type fixtureSchema struct {
	admin  *pgxpool.Pool
	config *pgxpool.Config
	name   string
	// fresh is what the reset restores, read right after the migrations.
	fresh fixtureState
	// broken is the first failure to close or reset a fixture. No later test
	// gets a store, because nobody knows what the schema holds.
	broken error
	opened int
	// live holds every store that its test has not closed yet, in the order
	// they were opened. pool is the last fixture's pool.
	live []*fixtureStore
	pool *pgxpool.Pool
	// closeLimit is fixtureCloseLimit, or less in the tests that leak on
	// purpose. resetting, when set, runs right before each reset transaction.
	closeLimit time.Duration
	resetting  func()
}

// fixtureStore is one store on the schema: a test's own one, or an extra one
// that extraStore opened beside it. A leak report names the test that holds
// it. tag is the application name of its connections.
type fixtureStore struct {
	*Store
	holder, tag string
}

// fixtureSequence is a sequence's stored position. A sequence that handed out
// its first value differs from an unused one only in called.
type fixtureSequence struct {
	last   int64
	called bool
}

// fixtureState is the part of a schema that ordinary test writes change.
type fixtureState struct {
	populated []string
	sequences map[string]fixtureSequence
	// org and ledger hold whole rows as JSON.
	org    string
	ledger string
}

// fixtureResetPlan is the work that turns one state back into the fresh one.
type fixtureResetPlan struct {
	empty     []string
	sequences map[string]fixtureSequence
	org       bool
}

// fixtureOrgColumns are the organization columns that production writes. The
// singleton row itself stays, because a trigger forbids deleting it.
var fixtureOrgColumns = []string{"name", "created_at"}

// planFixtureReset compares a used schema with the fresh one. A sequence that
// the fresh schema did not have restarts at its catalog start.
func planFixtureReset(fresh, used fixtureState, starts map[string]int64) fixtureResetPlan {
	plan := fixtureResetPlan{empty: used.populated, sequences: map[string]fixtureSequence{}, org: used.org != fresh.org}
	for name, at := range used.sequences {
		want, known := fresh.sequences[name]
		if !known {
			want = fixtureSequence{last: starts[name]}
		}
		if at != want {
			plan.sequences[name] = want
		}
	}
	return plan
}

func TestMain(m *testing.M) {
	code := m.Run()
	if conformanceSchema.fixtureSchema != nil {
		if err := conformanceSchema.drop(); err != nil {
			fmt.Fprintf(os.Stderr, "drop conformance schema %s: %v\n", conformanceSchema.name, err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// openFixtureSchema migrates a new schema and records its fresh state. It
// returns the schema with an error once the schema exists, so that the caller
// can still drop it.
func openFixtureSchema(databaseURL string) (*fixtureSchema, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	f := &fixtureSchema{admin: admin, config: poolConfig, closeLimit: fixtureCloseLimit, name: "conformance_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")}
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{f.name}.Sanitize()); err != nil {
		admin.Close()
		return nil, err
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = f.name
	// A handover empties the pools of tests that still run. A minimum size in
	// the database URL would refill them while the reset starts.
	poolConfig.MinConns, poolConfig.MinIdleConns = 0, 0
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig.Copy())
	if err != nil {
		return f, err
	}
	defer pool.Close()
	if err = migrateControlPlaneToVersion(ctx, pool, 0); err != nil {
		return f, fmt.Errorf("migrate conformance schema: %w", err)
	}
	if err = pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		f.fresh, _, err = f.read(ctx, tx)
		return err
	}); err != nil {
		return f, err
	}
	// The reset empties tables, so refuse a migration set that seeds rows into
	// an empty database.
	if len(f.fresh.populated) > 0 {
		return f, fmt.Errorf("fresh schema holds seeded rows in %s", strings.Join(f.fresh.populated, ", "))
	}
	var orgs []json.RawMessage
	if err = json.Unmarshal([]byte(f.fresh.org), &orgs); err != nil {
		return f, err
	}
	if len(orgs) != 1 {
		return f, fmt.Errorf("fresh schema holds %d organization rows, want the one seeded by migration 081", len(orgs))
	}
	return f, nil
}

// read returns what the schema holds now. It finds the tables and sequences in
// the catalog each time, so a new table needs no entry here. starts holds each
// sequence's catalog start.
func (f *fixtureSchema) read(ctx context.Context, tx pgx.Tx) (state fixtureState, starts map[string]int64, err error) {
	rows, err := tx.Query(ctx, `SELECT c.relname::text, c.relkind='S', coalesce(s.seqstart,0) FROM pg_class c
		JOIN pg_namespace n ON n.oid=c.relnamespace LEFT JOIN pg_sequence s ON s.seqrelid=c.oid
		WHERE n.nspname=$1 AND c.relkind IN ('r','p','S') AND c.relname NOT IN ('orgs','conveyor_schema_migrations') ORDER BY c.relname`, f.name)
	if err != nil {
		return state, nil, err
	}
	var tables, sequences []string
	starts = map[string]int64{}
	var name string
	var sequence bool
	var start int64
	if _, err = pgx.ForEachRow(rows, []any{&name, &sequence, &start}, func() error {
		if sequence {
			sequences = append(sequences, name)
			starts[name] = start
		} else {
			tables = append(tables, name)
		}
		return nil
	}); err != nil {
		return state, nil, err
	}
	if state.populated, err = f.populated(ctx, tx, tables); err != nil {
		return state, nil, err
	}
	state.sequences = map[string]fixtureSequence{}
	if len(sequences) > 0 {
		probes := make([]string, len(sequences))
		for i, sequence := range sequences {
			probes[i] = fmt.Sprintf("SELECT %d, last_value, is_called FROM %s", i, f.quoted(sequence))
		}
		if rows, err = tx.Query(ctx, strings.Join(probes, " UNION ALL ")); err != nil {
			return state, nil, err
		}
		var i int
		var at fixtureSequence
		if _, err = pgx.ForEachRow(rows, []any{&i, &at.last, &at.called}, func() error {
			state.sequences[sequences[i]] = at
			return nil
		}); err != nil {
			return state, nil, err
		}
	}
	err = tx.QueryRow(ctx, `SELECT (SELECT coalesce(json_agg(o ORDER BY o.id),'[]')::text FROM `+f.quoted("orgs")+` o),
		(SELECT coalesce(json_agg(m ORDER BY m.version),'[]')::text FROM `+f.quoted("conveyor_schema_migrations")+` m)`).Scan(&state.org, &state.ledger)
	return state, starts, err
}

func (f *fixtureSchema) quoted(name string) string {
	return pgx.Identifier{f.name, name}.Sanitize()
}

// populated returns the tables that hold a row.
func (f *fixtureSchema) populated(ctx context.Context, tx pgx.Tx, tables []string) ([]string, error) {
	if len(tables) == 0 {
		return nil, nil
	}
	probes := make([]string, len(tables))
	for i, table := range tables {
		probes[i] = fmt.Sprintf("SELECT %d WHERE EXISTS (SELECT 1 FROM %s)", i, f.quoted(table))
	}
	rows, err := tx.Query(ctx, strings.Join(probes, " UNION ALL "))
	if err != nil {
		return nil, err
	}
	var held []string
	var i int
	_, err = pgx.ForEachRow(rows, []any{&i}, func() error {
		held = append(held, tables[i])
		return nil
	})
	return held, err
}

// reset returns the schema to its fresh state in one transaction. Any error
// rolls all of it back.
func (f *fixtureSchema) reset(ctx context.Context) error {
	return pgx.BeginFunc(ctx, f.admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout=%d; SET LOCAL search_path=%s", f.closeLimit.Milliseconds(), pgx.Identifier{f.name}.Sanitize())); err != nil {
			return err
		}
		// Replica mode turns off foreign keys, append-only guards and row
		// triggers for this transaction alone, so the delete order is free and
		// a delete writes no other row.
		if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role=replica"); err != nil {
			return fmt.Errorf("the test database user cannot turn triggers off for the reset: %w", err)
		}
		used, starts, err := f.read(ctx, tx)
		if err != nil {
			return err
		}
		plan := planFixtureReset(f.fresh, used, starts)
		if statements := f.statements(plan); len(statements) > 0 {
			if _, err = tx.Exec(ctx, strings.Join(statements, "; ")); err != nil {
				return err
			}
		}
		if plan.org {
			assignments := make([]string, len(fixtureOrgColumns))
			for i, column := range fixtureOrgColumns {
				assignments[i] = column + "=seeded." + column
			}
			orgs := f.quoted("orgs")
			if _, err = tx.Exec(ctx, `UPDATE `+orgs+` o SET `+strings.Join(assignments, ", ")+` FROM json_populate_recordset(NULL::`+orgs+`, $1::json) AS seeded WHERE o.id=seeded.id`, f.fresh.org); err != nil {
				return err
			}
		}
		// Read everything again, so a table that kept a row or a changed
		// ledger stops the run instead of reaching a test.
		now, starts, err := f.read(ctx, tx)
		if err != nil {
			return err
		}
		if left := planFixtureReset(f.fresh, now, starts); len(left.empty) > 0 || len(left.sequences) > 0 || left.org || now.ledger != f.fresh.ledger {
			return fmt.Errorf("the reset left a changed schema: rows in %v, sequences %v, organization changed %t, migration ledger changed %t", left.empty, left.sequences, left.org, now.ledger != f.fresh.ledger)
		}
		return nil
	})
}

// statements renders the deletes and the sequence restarts. RESTART alone
// leaves a sequence unused, so one nextval marks a used one.
func (f *fixtureSchema) statements(plan fixtureResetPlan) []string {
	var statements []string
	for _, table := range plan.empty {
		statements = append(statements, "DELETE FROM "+f.quoted(table))
	}
	for name, want := range plan.sequences {
		statements = append(statements, fmt.Sprintf("ALTER SEQUENCE %s RESTART WITH %d", f.quoted(name), want.last))
		if want.called {
			statements = append(statements, "SELECT nextval("+quoteLiteral(f.quoted(name))+")")
		}
	}
	return statements
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// next disconnects every open store, resets the schema and connects a new
// store for holder.
func (f *fixtureSchema) next(holder string) (*fixtureStore, error) {
	if f.broken != nil {
		return nil, f.broken
	}
	if err := f.disconnect(); err != nil {
		return nil, f.fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), fixtureResetLimit)
	defer cancel()
	if f.resetting != nil {
		f.resetting()
	}
	if err := f.reset(ctx); err != nil {
		return nil, f.fail(fmt.Errorf("reset schema %s for %s: %w%s", f.name, holder, err, f.lockDetail()))
	}
	f.opened++
	tag := fmt.Sprintf("%s:%d", f.name, f.opened)
	// A new pool, tracer, read ledger, hub and store carry nothing over from
	// the last test: no session setting, prepared statement, encryption key,
	// subscription or read count.
	poolConfig := f.config.Copy()
	poolConfig.ConnConfig.RuntimeParams["application_name"] = tag
	reads := dbmetrics.NewReadLedger()
	poolConfig.ConnConfig.Tracer = newRequestTracer(poolConfig.ConnConfig.Tracer, time.Now, nil)
	poolConfig.ConnConfig.DialFunc = countingDialFunc(poolConfig.ConnConfig.DialFunc, reads)
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, f.fail(err)
	}
	st := newStore(pool)
	st.reads = reads
	f.pool = pool
	return &fixtureStore{Store: st, holder: holder, tag: tag}, nil
}

// extraStore opens one more store beside st, with a pool of its own, as a
// second or a restarted daemon does. change, when set, edits the pool's
// settings. A test must not open such a pool itself: the fixture has to know
// it, to end its sessions at a handover and to bound its close.
func (f *fixtureSchema) extraStore(t testing.TB, st *Store, change func(*pgxpool.Config)) *Store {
	t.Helper()
	beside := slices.IndexFunc(f.live, func(open *fixtureStore) bool { return open.Store == st })
	if beside < 0 {
		t.Fatalf("the store is not open on the shared test schema")
	}
	f.opened++
	extra := &fixtureStore{holder: t.Name(), tag: fmt.Sprintf("%s:x%d", f.live[beside].tag, f.opened)}
	config := st.pool.Config()
	config.ConnConfig.RuntimeParams["application_name"] = extra.tag
	if change != nil {
		change(config)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("open an extra pool: %v", err)
	}
	extra.Store = newStore(pool)
	return f.own(t, extra)
}

// own closes opened when t ends. The cleanup runs after every cleanup that
// the test itself adds later, also when the test fails or panics, and blames
// a leaked session on the test that left it.
func (f *fixtureSchema) own(t testing.TB, opened *fixtureStore) *Store {
	f.live = append(f.live, opened)
	t.Cleanup(func() {
		started := time.Now()
		if err := f.finish(opened); err != nil {
			t.Errorf("close the test's store: %v", err)
		}
		t.Logf("fixture closed in %s", time.Since(started).Round(time.Millisecond))
	})
	return opened.Store
}

// fail keeps the first failure, which every later request for a store returns.
func (f *fixtureSchema) fail(err error) error {
	if f.broken == nil {
		f.broken = err
	}
	return err
}

// bounded runs wait, which can block for good on a leaked connection, and
// reports whether it returned within the close limit.
func (f *fixtureSchema) bounded(wait func()) bool {
	done := make(chan struct{})
	go func() { defer close(done); wait() }()
	limit := time.NewTimer(f.closeLimit)
	defer limit.Stop()
	select {
	case <-done:
		return true
	case <-limit.C:
		return false
	}
}

// disconnect ends every session of the stores that are still open when the
// next one is requested. Their tests are parents that still run, so a closed
// listener stays closed but each pool can connect again after the reset. No
// session can stay, not even an idle one: it can still hold a subscription and
// hear the next test's notices.
func (f *fixtureSchema) disconnect() error {
	if !f.bounded(func() {
		for _, open := range f.live {
			open.peers.close()
		}
	}) {
		return f.leak(f.name+":", f.live, "a change listener that did not stop")
	}
	for _, open := range f.live {
		open.pool.Reset()
	}
	return f.awaitSessions(f.name+":", f.live)
}

// finish closes a store when its test ends. Closing a pool waits for every
// borrowed connection, so the wait is bounded. An earlier failure does not
// stop it: a test can leak from more than one store, and each leak is reported
// and ended.
func (f *fixtureSchema) finish(last *fixtureStore) error {
	f.live = slices.DeleteFunc(f.live, func(open *fixtureStore) bool { return open == last })
	closed := f.bounded(last.Close)
	stores := []*fixtureStore{last}
	if !closed {
		return f.fail(f.leak(last.tag, stores, fmt.Sprintf("%d borrowed connections", last.pool.Stat().AcquiredConns())))
	}
	if err := f.awaitSessions(last.tag, stores); err != nil {
		return f.fail(err)
	}
	return nil
}

// leak ends the sessions of a tag that its stores left open, and describes
// them.
func (f *fixtureSchema) leak(tag string, stores []*fixtureStore, what string) error {
	names := make([]string, len(stores))
	for i, open := range stores {
		names[i] = open.tag + " of " + open.holder
	}
	detail, err := f.endSessions(tag)
	return errors.Join(fmt.Errorf("test stores [%s] left %s: %s", strings.Join(names, ", "), what, detail), err)
}

// fixtureSessions lists the sessions of one store and its extra stores, or of
// every store when $1 ends with a colon, with the locks that each one holds or
// waits for.
const fixtureSessions = `SELECT a.pid, a.application_name, coalesce(a.state,'')||' '||left(coalesce(a.query,''),120)||' ['||coalesce(string_agg(l.locktype||' '||coalesce(l.relation::regclass::text,'')||' '||l.mode||CASE WHEN l.granted THEN '' ELSE ' waiting' END, ', '),'no locks')||']'
	FROM pg_stat_activity a LEFT JOIN pg_locks l ON l.pid=a.pid
	WHERE a.datname=current_database() AND a.pid<>pg_backend_pid()
	AND (CASE WHEN right($1,1)=':' THEN starts_with(a.application_name,$1) ELSE a.application_name=$1 OR starts_with(a.application_name,$1||':') END)
	GROUP BY a.pid, a.application_name, a.state, a.query
	ORDER BY a.pid`

func (f *fixtureSchema) sessions(ctx context.Context, tag string) (pids []int32, detail string, err error) {
	rows, err := f.admin.Query(ctx, fixtureSessions, tag)
	if err != nil {
		return nil, "", err
	}
	var lines []string
	var pid int32
	var application, state string
	_, err = pgx.ForEachRow(rows, []any{&pid, &application, &state}, func() error {
		pids = append(pids, pid)
		lines = append(lines, fmt.Sprintf("pid %d (%s) %s", pid, application, state))
		return nil
	})
	return pids, strings.Join(lines, "; "), err
}

// awaitSessions waits until the tag has no session and its stores have no
// borrowed connection. A server process ends a moment after its client
// disconnects, so the first look can still see it.
func (f *fixtureSchema) awaitSessions(tag string, stores []*fixtureStore) error {
	ctx, cancel := context.WithTimeout(context.Background(), fixtureResetLimit)
	defer cancel()
	for deadline := time.Now().Add(f.closeLimit); ; {
		pids, _, err := f.sessions(ctx, tag)
		if err != nil {
			return err
		}
		var borrowed int32
		for _, open := range stores {
			borrowed += open.pool.Stat().AcquiredConns()
		}
		if len(pids) == 0 && borrowed == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return f.leak(tag, stores, fmt.Sprintf("%d borrowed connections and %d open sessions", borrowed, len(pids)))
		}
		if _, err = f.admin.Exec(ctx, "SELECT pg_sleep(0.002)"); err != nil {
			return err
		}
	}
}

// endSessions describes the tag's sessions and ends them, so that a leak in
// one test cannot block the drop of the schema.
func (f *fixtureSchema) endSessions(tag string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fixtureCloseLimit)
	defer cancel()
	pids, detail, err := f.sessions(ctx, tag)
	if err != nil {
		return "", err
	}
	_, err = f.admin.Exec(ctx, "SELECT pg_terminate_backend(pid, 2000) FROM unnest($1::int[]) AS pid", pids)
	return detail, err
}

// lockDetail names the sessions that hold locks in the schema when a reset
// fails, also those of a test's own connections.
func (f *fixtureSchema) lockDetail() string {
	ctx, cancel := context.WithTimeout(context.Background(), fixtureCloseLimit)
	defer cancel()
	var detail *string
	if err := f.admin.QueryRow(ctx, `SELECT string_agg(DISTINCT 'pid '||l.pid||' '||coalesce(a.state,'')||' '||l.relation::regclass::text||' '||l.mode, '; ')
		FROM pg_locks l JOIN pg_class c ON c.oid=l.relation JOIN pg_namespace n ON n.oid=c.relnamespace LEFT JOIN pg_stat_activity a ON a.pid=l.pid
		WHERE n.nspname=$1 AND l.pid<>pg_backend_pid() AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())`, f.name).Scan(&detail); err != nil || detail == nil {
		return ""
	}
	return " (locks held: " + *detail + ")"
}

// drop closes every store that is still open and removes the schema.
func (f *fixtureSchema) drop() error {
	var err error
	for len(f.live) > 0 {
		err = errors.Join(err, f.finish(f.live[len(f.live)-1]))
	}
	ctx, cancel := context.WithTimeout(context.Background(), fixtureResetLimit)
	defer cancel()
	_, dropErr := f.admin.Exec(ctx, fmt.Sprintf("SET lock_timeout=%d; DROP SCHEMA %s CASCADE", fixtureResetLimit.Milliseconds()/2, pgx.Identifier{f.name}.Sanitize()))
	closed := make(chan struct{})
	go func() { defer close(closed); f.admin.Close() }()
	select {
	case <-closed:
	case <-ctx.Done():
		err = errors.Join(err, errors.New("the admin pool still had borrowed connections"))
	}
	return errors.Join(err, dropErr)
}

// open hands t a store on the freshly reset schema and closes it when t ends.
func (f *fixtureSchema) open(t testing.TB) *Store {
	t.Helper()
	started := time.Now()
	fixture, err := f.next(t.Name())
	if err != nil {
		t.Fatalf("no store on the shared test schema: %v", err)
	}
	st := f.own(t, fixture)
	t.Logf("fixture reset in %s", time.Since(started).Round(time.Millisecond))
	return st
}

// conformanceStore returns a new store on the shared schema with every table
// empty and no forge encryption key configured.
func conformanceStore(t *testing.T) *Store {
	t.Helper()
	databaseURL := integrationDatabaseURL(t)
	conformanceSchema.once.Do(func() { conformanceSchema.fixtureSchema, conformanceSchema.err = openFixtureSchema(databaseURL) })
	if conformanceSchema.err != nil {
		t.Fatal(conformanceSchema.err)
	}
	return conformanceSchema.open(t)
}

// TestFixtureResetModel checks the reset's decisions on records in memory. It
// needs no database, so it also runs where the SQL tests skip.
func TestFixtureResetModel(t *testing.T) {
	type org map[string]string
	seed := org{"id": "deployment", "singleton": "true", "name": "Conveyor", "created_at": "2026-01-01"}
	encode := func(o org) string { return string(core.JSONPayload([]org{o})) }
	fresh := fixtureState{org: encode(seed), sequences: map[string]fixtureSequence{"seeded": {last: 2, called: true}, "unused": {last: 1}, "still": {last: 1}}}
	changed := org{"id": "deployment", "singleton": "true", "name": "Renamed", "created_at": "2026-02-02"}
	used := fixtureState{populated: []string{"events", "new_table"}, org: encode(changed), sequences: map[string]fixtureSequence{
		"seeded": {last: 9, called: true}, "unused": {last: 1, called: true}, "still": {last: 1}, "new_table_id_seq": {last: 41, called: true},
	}}
	starts := map[string]int64{"seeded": 1, "unused": 1, "still": 1, "new_table_id_seq": 40}

	// Apply the plan to the records and compare them whole.
	plan := planFixtureReset(fresh, used, starts)
	rows := map[string]int{"events": 3, "new_table": 1, "jobs": 0}
	for _, table := range plan.empty {
		rows[table] = 0
	}
	if want := map[string]int{"events": 0, "new_table": 0, "jobs": 0}; !maps.Equal(rows, want) {
		t.Fatalf("rows after the reset = %v, want %v", rows, want)
	}
	after := maps.Clone(used.sequences)
	maps.Copy(after, plan.sequences)
	wantSequences := map[string]fixtureSequence{"seeded": {last: 2, called: true}, "unused": {last: 1}, "still": {last: 1}, "new_table_id_seq": {last: 40}}
	if !maps.Equal(after, wantSequences) {
		t.Fatalf("sequences after the reset = %v, want %v", after, wantSequences)
	}
	if _, moved := plan.sequences["still"]; moved || !plan.org {
		t.Fatalf("plan = %+v, want the organization restored and the unmoved sequence left alone", plan)
	}
	restored := maps.Clone(changed)
	for _, column := range fixtureOrgColumns {
		restored[column] = seed[column]
	}
	if !maps.Equal(restored, seed) {
		t.Fatalf("organization after the reset = %v, want %v", restored, seed)
	}
	clean := planFixtureReset(fresh, fixtureState{org: fresh.org, sequences: maps.Clone(fresh.sequences)}, starts)
	if len(clean.empty) != 0 || len(clean.sequences) != 0 || clean.org {
		t.Fatalf("plan for a fresh schema = %+v, want no work", clean)
	}
}

// fixtureDump reads every table, whole, and every sequence of the schema. It
// shares no code with the reset that it judges.
func fixtureDump(t *testing.T, f *fixtureSchema) map[string]string {
	t.Helper()
	rows, err := f.admin.Query(t.Context(), `SELECT table_name::text, true FROM information_schema.tables WHERE table_schema=$1 AND table_type='BASE TABLE'
		UNION ALL SELECT sequencename::text, false FROM pg_sequences WHERE schemaname=$1`, f.name)
	if err != nil {
		t.Fatal(err)
	}
	reads := map[string]string{}
	var name string
	var table bool
	if _, err = pgx.ForEachRow(rows, []any{&name, &table}, func() error {
		relation := pgx.Identifier{f.name, name}.Sanitize()
		if table {
			reads[name] = `SELECT coalesce(json_agg(x ORDER BY x::text),'[]')::text FROM ` + relation + ` x`
		} else {
			reads[name] = `SELECT last_value||' called='||is_called FROM ` + relation
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dump := map[string]string{}
	for name, read := range reads {
		var content string
		if err = f.admin.QueryRow(t.Context(), read).Scan(&content); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		dump[name] = content
	}
	return dump
}

// fixtureDifference names the relations that differ between two dumps.
func fixtureDifference(got, want map[string]string) []string {
	var out []string
	for name := range want {
		if _, ok := got[name]; !ok {
			out = append(out, name+" is missing")
		}
	}
	for name, content := range got {
		if expected, ok := want[name]; !ok || content != expected {
			out = append(out, fmt.Sprintf("%s = %.300s, want %.300s", name, content, expected))
		}
	}
	slices.Sort(out)
	return out
}

// TestFixtureReset commits rows, moved sequences and a changed organization,
// and proves that the next fixture holds exactly what a new installation
// holds, with foreign keys and guards in force.
func TestFixtureReset(t *testing.T) {
	st := conformanceStore(t)
	f := conformanceSchema.fixtureSchema
	baseline := fixtureDump(t, f)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "fixture-reset")
	write := func(st *Store) {
		t.Helper()
		if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig("fixture-reset")); err != nil {
			t.Fatal(err)
		}
		task := isolationTask("fixture-reset", "fixture-reset-task")
		task.State = core.TaskQueued
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	write(st)
	t.Cleanup(func() {
		if _, err := f.admin.Exec(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS `+f.quoted("fixture_extra")+`, `+f.quoted("fixture_unused")+`; DROP SEQUENCE IF EXISTS `+f.quoted("fixture_standalone")); err != nil {
			t.Error(err)
		}
	})
	// The empty table's sequence and the interventions sequence hand out one
	// value each, so only is_called tells them from unused ones.
	if _, err := st.pool.Exec(ctx, `CREATE TABLE fixture_extra (id bigserial PRIMARY KEY, note text); CREATE TABLE fixture_unused (id bigserial PRIMARY KEY); CREATE SEQUENCE fixture_standalone START 7;
		INSERT INTO fixture_extra (note) VALUES ('sentinel');
		SELECT nextval('fixture_unused_id_seq'), nextval('interventions_id_seq'), nextval('fixture_standalone'), nextval('fixture_standalone');
		UPDATE orgs SET name='Renamed', created_at='2001-02-03T04:05:06Z'`); err != nil {
		t.Fatal(err)
	}
	dirty := fixtureDump(t, f)
	for name, want := range map[string]string{"fixture_unused_id_seq": "1 called=true", "interventions_id_seq": "1 called=true", "fixture_standalone": "8 called=true", "fixture_extra_id_seq": "1 called=true", "fixture_unused": "[]"} {
		if dirty[name] != want {
			t.Fatalf("%s before the reset = %s, want %s", name, dirty[name], want)
		}
	}
	for _, name := range []string{"events", "tasks", "workspaces", "repos", "events_id_seq", "orgs"} {
		if dirty[name] == baseline[name] {
			t.Fatalf("%s did not change before the reset", name)
		}
	}
	if !strings.Contains(dirty["fixture_extra"], "sentinel") || !strings.Contains(dirty["orgs"], "Renamed") || !strings.Contains(dirty["orgs"], "2001-02-03") {
		t.Fatalf("the committed changes are missing: %s %s", dirty["fixture_extra"], dirty["orgs"])
	}

	st = conformanceStore(t)
	clean := fixtureDump(t, f)
	want := maps.Clone(baseline)
	maps.Copy(want, map[string]string{"fixture_extra": "[]", "fixture_extra_id_seq": "1 called=false", "fixture_unused": "[]", "fixture_unused_id_seq": "1 called=false", "fixture_standalone": "7 called=false"})
	if diff := fixtureDifference(clean, want); len(diff) > 0 {
		t.Fatalf("after the reset: %s", strings.Join(diff, "; "))
	}

	// A second installation is the control. Each schema keeps its own
	// installation times, which the baseline comparison above covers.
	control, err := openFixtureSchema(integrationDatabaseURL(t))
	if control != nil {
		t.Cleanup(func() {
			if err := control.drop(); err != nil {
				t.Error(err)
			}
		})
	}
	if err != nil {
		t.Fatal(err)
	}
	times := regexp.MustCompile(`"(created_at|applied_at)":"[^"]+"`)
	installed := fixtureDump(t, control)
	for _, dump := range []map[string]string{installed, clean} {
		for _, name := range []string{"orgs", "conveyor_schema_migrations"} {
			if !times.MatchString(dump[name]) {
				t.Fatalf("%s holds no installation time: %.200s", name, dump[name])
			}
			dump[name] = times.ReplaceAllString(dump[name], `"$1":""`)
		}
	}
	for _, name := range []string{"fixture_extra", "fixture_extra_id_seq", "fixture_unused", "fixture_unused_id_seq", "fixture_standalone"} {
		delete(clean, name)
	}
	if diff := fixtureDifference(clean, installed); len(diff) > 0 {
		t.Fatalf("against a new installation: %s", strings.Join(diff, "; "))
	}

	// The reset ran with triggers and foreign keys off. The store it hands out
	// refuses a bad row and accepts a good one.
	var role string
	if err = st.pool.QueryRow(ctx, `SHOW session_replication_role`).Scan(&role); err != nil || role != "origin" {
		t.Fatalf("session_replication_role = %q, err %v, want origin", role, err)
	}
	refused := func(code, statement string) {
		t.Helper()
		_, err := st.pool.Exec(ctx, statement)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code {
			t.Fatalf("%s: err %v, want SQLSTATE %s", statement, err, code)
		}
	}
	const repo = `INSERT INTO repos (workspace_id, name, url, default_base) VALUES `
	refused("23503", repo+`('nowhere','repo','https://example.test/repo','main')`)
	refused("P0001", `DELETE FROM orgs`)
	write(st)
	refused("P0001", `DELETE FROM events`)
	if tag, err := st.pool.Exec(ctx, repo+`('fixture-reset','second','https://example.test/second','main')`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("a good row after the reset: rows=%d err=%v", tag.RowsAffected(), err)
	}
}

// fixtureProbe stands in for a test that ends badly. It runs its cleanups in
// the order and at the moment that the testing package runs them.
type fixtureProbe struct {
	testing.TB
	cleanups []func()
	failures []string
}

func (p *fixtureProbe) Helper()             {}
func (p *fixtureProbe) Logf(string, ...any) {}
func (p *fixtureProbe) Cleanup(fn func())   { p.cleanups = append(p.cleanups, fn) }
func (p *fixtureProbe) Errorf(format string, args ...any) {
	p.failures = append(p.failures, fmt.Sprintf(format, args...))
}
func (p *fixtureProbe) Fatalf(format string, args ...any) {
	p.Errorf(format, args...)
	runtime.Goexit()
}

// run executes body as a test's goroutine and returns its panic, if any.
func (p *fixtureProbe) run(body func()) (panicked any) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			panicked = recover()
			for len(p.cleanups) > 0 {
				last := p.cleanups[len(p.cleanups)-1]
				p.cleanups = p.cleanups[:len(p.cleanups)-1]
				last()
			}
		}()
		body()
	}()
	<-done
	return panicked
}

// TestFixtureSessions proves that a fixture's connections, transaction, locks,
// listener and settings end with it, and that a leak is refused with its
// session and lock instead of a wait. It leaks on a schema of its own.
func TestFixtureSessions(t *testing.T) {
	// A minimum pool size in the URL must not reach the fixture's pools.
	databaseURL, err := url.Parse(integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	values := databaseURL.Query()
	values.Set("pool_min_conns", "2")
	values.Set("pool_min_idle_conns", "1")
	databaseURL.RawQuery = values.Encode()
	if config, err := pgxpool.ParseConfig(databaseURL.String()); err != nil || config.MinConns != 2 || config.MinIdleConns != 1 {
		t.Fatalf("the URL sets no minimum pool size: %v", err)
	}
	f, err := openFixtureSchema(databaseURL.String())
	if f != nil {
		t.Cleanup(func() {
			if err := f.drop(); err != nil {
				t.Error(err)
			}
		})
	}
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "fixture-sessions")
	query := func(statement string, args ...any) (count int) {
		t.Helper()
		if err := f.admin.QueryRow(ctx, statement, args...).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	live := func(pid uint32) bool {
		t.Helper()
		return query(`SELECT count(*) FROM pg_stat_activity WHERE pid=$1`, int64(pid)) == 1
	}
	const lockKey, held = 7402112, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND granted AND pid=$1 AND objid=$2`
	lock := func(conn *pgxpool.Conn, statement string) uint32 {
		t.Helper()
		if _, err := conn.Exec(ctx, statement, lockKey); err != nil {
			t.Fatal(err)
		}
		pid := conn.Conn().PgConn().PID()
		if query(held, int64(pid), lockKey) != 1 {
			t.Fatal("the lock is not held")
		}
		return pid
	}
	free := func(st *Store) {
		t.Helper()
		var got bool
		if err := pgx.BeginFunc(ctx, st.pool, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockKey).Scan(&got)
		}); err != nil || !got {
			t.Fatalf("take the lock again = %t, err %v", got, err)
		}
	}

	t.Run("a clean handover", func(t *testing.T) {
		probe := &fixtureProbe{TB: t}
		first := f.open(probe)
		if config := first.pool.Config(); config.MinConns != 0 || config.MinIdleConns != 0 {
			t.Fatalf("the fixture's pool refills itself to %d connections, %d idle", config.MinConns, config.MinIdleConns)
		}
		first.ConfigureGitHubAppKeyEncryptionKey([]byte("fixture key"))
		if !first.EnablePeers(ctx) || !first.peers.listening() {
			t.Fatal("the first store does not listen")
		}
		conn, err := first.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pid := lock(conn, `SELECT pg_advisory_lock($1)`)
		conn.Release()
		listener := uint32(query(`SELECT coalesce(max(pid),0) FROM pg_stat_activity WHERE application_name=$1`, listenerApplicationName(f.live[len(f.live)-1].tag)))
		if !live(pid) || !live(listener) || string(first.gitHubAppEncryptionKey) != "fixture key" {
			t.Fatalf("before the handover: session %d or listener %d is gone, or the key is missing", pid, listener)
		}
		old := first.Changes().Subscribe("fixture-sessions", changes.Workspace)
		defer old.Close()

		resets := 0
		f.resetting = func() {
			resets++
			if live(pid) || live(listener) {
				t.Errorf("the reset started while session %d or listener %d of the last fixture was live", pid, listener)
			}
		}
		defer func() { f.resetting = nil }()
		second := f.open(probe)
		if resets != 1 {
			t.Fatalf("the handover ran %d resets, want 1", resets)
		}
		free(second)
		if len(second.gitHubAppEncryptionKey) != 0 {
			t.Fatal("the new store kept the last encryption key")
		}
		notices := second.Changes().Subscribe("fixture-sessions", changes.Workspace)
		defer notices.Close()
		if _, err = second.BootstrapWorkspaceConfig(ctx, isolationConfig("fixture-sessions")); err != nil {
			t.Fatal(err)
		}
		if err = second.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
			return insertWorkspaceEvent(ctx, q, core.Event{Kind: "decision.proposed", Payload: core.JSONPayload(map[string]any{"workspace_id": "fixture-sessions"})})
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-notices.C():
		case <-time.After(10 * time.Second):
			t.Fatal("the new store published no notice")
		}
		select {
		case n := <-old.C():
			t.Fatalf("the closed store's subscriber got %+v", n)
		default:
		}
		probe.run(func() {})
		if len(probe.failures) != 0 {
			t.Fatalf("a clean fixture failed: %q", probe.failures)
		}
	})

	// A parent test and its extra store go on after a subtest took a fixture.
	// The extra store's session is idle, holds no lock and has no special name,
	// but it listens.
	t.Run("an idle listener of a running test", func(t *testing.T) {
		probe := &fixtureProbe{TB: t}
		parent := f.open(probe)
		extra := f.extraStore(probe, parent, func(config *pgxpool.Config) { config.MaxConns = 1 })
		session := func(st *Store) (pid uint32, channels int) {
			t.Helper()
			if err := st.pool.QueryRow(ctx, `SELECT pg_backend_pid(), (SELECT count(*) FROM pg_listening_channels())`).Scan(&pid, &channels); err != nil {
				t.Fatal(err)
			}
			return pid, channels
		}
		conn, err := extra.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = conn.Exec(ctx, `LISTEN fixture_idle`); err != nil {
			t.Fatal(err)
		}
		conn.Release()
		if _, err = f.admin.Exec(ctx, `SELECT pg_notify('fixture_idle','before the handover')`); err != nil {
			t.Fatal(err)
		}
		if conn, err = extra.pool.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		notice, err := conn.Conn().WaitForNotification(bounded)
		conn.Release()
		if err != nil || notice.Payload != "before the handover" {
			t.Fatalf("the idle session heard %+v, err %v", notice, err)
		}
		parentPID, _ := session(parent)
		extraPID, channels := session(extra)
		if channels != 1 || query(`SELECT count(*) FROM pg_stat_activity a WHERE pid=$1 AND state='idle' AND NOT EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid=a.pid)`, int64(extraPID)) != 1 {
			t.Fatalf("session %d is not an idle listener without a lock: %d channels", extraPID, channels)
		}
		resets := 0
		f.resetting = func() {
			resets++
			if live(parentPID) || live(extraPID) {
				t.Errorf("the reset started while session %d of the parent or session %d of its extra store was live", parentPID, extraPID)
			}
		}
		defer func() { f.resetting = nil }()
		// The parent's stores connect again after a handover, so the next one
		// has to end their new sessions as well.
		for handover := 1; handover <= 2; handover++ {
			f.open(probe)
			if resets != handover {
				t.Fatalf("%d handovers ran %d resets", handover, resets)
			}
			oldParent, oldExtra := parentPID, extraPID
			parentPID, _ = session(parent)
			if extraPID, channels = session(extra); channels != 0 || parentPID == oldParent || extraPID == oldExtra {
				t.Fatalf("after handover %d: parent session %d then %d, extra session %d then %d with %d channels", handover, oldParent, parentPID, oldExtra, extraPID, channels)
			}
		}
		if probe.run(func() {}); len(probe.failures) != 0 {
			t.Fatalf("stores that their fixture owns failed: %q", probe.failures)
		}
		if live(parentPID) || live(extraPID) {
			t.Fatalf("session %d or %d outlived the test", parentPID, extraPID)
		}
	})

	// The fixture cannot reset a pool that it does not know, so it refuses the
	// handover and names the idle session.
	t.Run("an idle session of an unknown pool", func(t *testing.T) {
		f.closeLimit = 250 * time.Millisecond
		defer func() { f.broken, f.closeLimit = nil, fixtureCloseLimit }()
		probe := &fixtureProbe{TB: t}
		pool, err := pgxpool.NewWithConfig(ctx, f.open(probe).pool.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		var pid uint32
		if err = pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil || !live(pid) {
			t.Fatalf("the unknown pool's session %d, err %v", pid, err)
		}
		resets := 0
		f.resetting = func() { resets++ }
		defer func() { f.resetting = nil }()
		var handed *Store
		probe.run(func() { handed = f.open(probe) })
		if report := strings.Join(probe.failures, "\n"); handed != nil || resets != 0 || !strings.Contains(report, fmt.Sprintf("pid %d", pid)) || !strings.Contains(report, "1 open sessions") {
			t.Fatalf("store handed out = %t after %d resets, report %q, want a refusal that names session %d", handed != nil, resets, report, pid)
		}
		if live(pid) {
			t.Fatalf("session %d outlived the refusal", pid)
		}
	})

	// The test fails while it holds a connection of its extra store, or of both
	// its stores. The cleanups run in their real order, the extra store's first.
	for _, both := range []bool{false, true} {
		name := "a failed test with a borrowed extra connection"
		if both {
			name = "a failed test with borrowed connections of both stores"
		}
		t.Run(name, func(t *testing.T) {
			f.closeLimit = 250 * time.Millisecond
			defer func() { f.broken, f.closeLimit = nil, fixtureCloseLimit }()
			probe := &fixtureProbe{TB: t}
			type borrowed struct {
				conn *pgxpool.Conn
				tag  string
				err  error
			}
			held, ended := make(chan []borrowed, 1), make(chan struct{})
			go func() {
				defer close(ended)
				probe.run(func() {
					parent := f.open(probe)
					stores := []*Store{f.extraStore(probe, parent, nil)}
					if both {
						stores = append(stores, parent)
					}
					var all []borrowed
					for _, st := range stores {
						conn, err := st.pool.Acquire(ctx)
						all = append(all, borrowed{conn, st.pool.Config().ConnConfig.RuntimeParams["application_name"], err})
					}
					held <- all
					probe.Fatalf("the test failed")
				})
			}()
			var leaks []borrowed
			select {
			case leaks = <-held:
			case <-ended:
				t.Fatalf("the test never borrowed a connection: %q", probe.failures)
			}
			var pids []uint32
			release := func() {
				for _, leak := range leaks {
					leak.conn.Release()
				}
			}
			for _, leak := range leaks {
				if leak.err != nil {
					t.Fatal(leak.err)
				}
				pids = append(pids, leak.conn.Conn().PgConn().PID())
			}
			select {
			case <-ended:
			case <-time.After(fixtureCloseLimit):
				release()
				<-ended
				t.Fatalf("the cleanup waited for borrowed sessions %v until the test released them", pids)
			}
			for _, pid := range pids {
				if live(pid) {
					t.Errorf("session %d outlived the refusal", pid)
				}
			}
			release()
			if len(probe.failures) != 1+len(leaks) || probe.failures[0] != "the test failed" {
				t.Fatalf("report %q, want the failure and %d refusals", probe.failures, len(leaks))
			}
			for i, leak := range leaks {
				if report := probe.failures[1+i]; !strings.Contains(report, "1 borrowed") || !strings.Contains(report, "["+leak.tag+" of ") || !strings.Contains(report, fmt.Sprintf("pid %d ", pids[i])) {
					t.Fatalf("report %q, want a refusal of session %d of %s", report, pids[i], leak.tag)
				}
			}
			if len(f.live) != 0 || query(`SELECT count(*) FROM pg_stat_activity WHERE starts_with(application_name,$1)`, f.name+":") != 0 {
				t.Fatalf("%d stores or a session stayed open", len(f.live))
			}
		})
	}

	// Each case ends a test in one way. A test that cleans up ends its session,
	// and one that does not is refused.
	begin := func(conn *pgxpool.Conn) uint32 {
		return lock(conn, `WITH open AS (SELECT set_config('fixture.open','1',true)) SELECT pg_advisory_lock($1) FROM open`)
	}
	for _, tc := range []struct {
		name string
		// leak takes the resource on st and returns its session.
		leak func(t *testing.T, probe *fixtureProbe, st *Store) uint32
		end  func(probe *fixtureProbe)
		// report is what the refusal names beside the session, or empty when
		// the test cleaned up.
		report []string
	}{
		{"a failed test that rolls back", func(t *testing.T, probe *fixtureProbe, st *Store) uint32 {
			tx, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			probe.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
				t.Fatal(err)
			}
			return tx.Conn().PgConn().PID()
		}, func(probe *fixtureProbe) { probe.Fatalf("the test failed") }, nil},
		{"a failed test with an open transaction", func(t *testing.T, _ *fixtureProbe, st *Store) uint32 {
			tx, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
				t.Fatal(err)
			}
			return tx.Conn().PgConn().PID()
		}, func(probe *fixtureProbe) { probe.Fatalf("the test failed") }, []string{"1 borrowed", "idle in transaction", "ExclusiveLock"}},
		{"a panic with a borrowed connection", func(t *testing.T, _ *fixtureProbe, st *Store) uint32 {
			conn, err := st.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return begin(conn)
		}, func(*fixtureProbe) { panic("the test panicked") }, []string{"1 borrowed", "advisory", "ExclusiveLock"}},
		{"a second pool with a session lock", func(t *testing.T, _ *fixtureProbe, st *Store) uint32 {
			pool, err := pgxpool.NewWithConfig(ctx, st.pool.Config())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			conn, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			return begin(conn)
		}, func(*fixtureProbe) {}, []string{"1 open sessions", "idle", "advisory"}},
		{"a second store that listens", func(t *testing.T, _ *fixtureProbe, st *Store) uint32 {
			pool, err := pgxpool.NewWithConfig(ctx, st.pool.Config())
			if err != nil {
				t.Fatal(err)
			}
			second := newStore(pool)
			t.Cleanup(second.Close)
			if !second.EnablePeers(ctx) || !second.peers.listening() {
				t.Fatal("the second store does not listen")
			}
			return second.peers.conn.PgConn().PID()
		}, func(*fixtureProbe) {}, []string{"1 open sessions", ":changes-listener"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.broken, f.closeLimit = nil, 250*time.Millisecond
			defer func() { f.broken, f.closeLimit = nil, fixtureCloseLimit }()
			probe := &fixtureProbe{TB: t}
			var pid uint32
			var tag string
			reached := false
			panicked := probe.run(func() {
				st := f.open(probe)
				tag = f.live[len(f.live)-1].tag
				pid = tc.leak(t, probe, st)
				reached = live(pid)
				tc.end(probe)
			})
			if !reached || strings.Contains(tc.name, "panic") != (panicked != nil) {
				t.Fatalf("session live before the end = %t, panic = %v", reached, panicked)
			}
			report := strings.Join(probe.failures, "\n")
			// The session is gone either way: closed by its test, or ended by
			// the refusal.
			if live(pid) {
				t.Fatalf("session %d outlived its fixture", pid)
			}
			if tc.report == nil {
				if report != "the test failed" {
					t.Fatalf("a test that cleaned up reported %q", report)
				}
				free(f.open(t))
				return
			}
			for _, part := range append([]string{tag, fmt.Sprintf("pid %d", pid)}, tc.report...) {
				if !strings.Contains(report, part) {
					t.Fatalf("report %q does not name %q", report, part)
				}
			}
			// Nobody gets a store after a leak, and the reason stays the first.
			next := &fixtureProbe{TB: t}
			var handed *Store
			next.run(func() { handed = f.open(next) })
			if handed != nil || len(next.failures) != 1 || !strings.Contains(next.failures[0], tag) {
				t.Fatalf("after a leak: store %v, failures %q", handed, next.failures)
			}
		})
	}

	// A lock that no fixture owns stops the reset at its lock limit, and the
	// transaction leaves the rows as they were.
	t.Run("a blocked reset hands out nothing", func(t *testing.T) {
		probe := &fixtureProbe{TB: t}
		probe.run(func() {
			if _, err := f.open(probe).BootstrapWorkspaceConfig(ctx, isolationConfig("fixture-sessions")); err != nil {
				probe.Errorf("%v", err)
			}
		})
		if len(probe.failures) != 0 {
			t.Fatal(probe.failures)
		}
		before := fixtureDump(t, f)
		tx, err := f.admin.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
		if _, err = tx.Exec(ctx, `LOCK TABLE `+f.quoted("workspaces")+` IN SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		f.closeLimit = 250 * time.Millisecond
		defer func() { f.broken, f.closeLimit = nil, fixtureCloseLimit }()
		blocked := &fixtureProbe{TB: t}
		var handed *Store
		blocked.run(func() { handed = f.open(blocked) })
		if report := strings.Join(blocked.failures, "\n"); handed != nil || !strings.Contains(report, "55P03") || !strings.Contains(report, fmt.Sprintf("pid %d", tx.Conn().PgConn().PID())) || !strings.Contains(report, "workspaces ShareLock") {
			t.Fatalf("store %v, report %q, want the lock timeout and its holder", handed, report)
		}
		if diff := fixtureDifference(fixtureDump(t, f), before); len(diff) > 0 {
			t.Fatalf("the failed reset changed %s", strings.Join(diff, "; "))
		}
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		f.broken, f.closeLimit = nil, fixtureCloseLimit
		if f.open(t); len(fixtureDifference(fixtureDump(t, f), before)) == 0 {
			t.Fatal("the reset after the release removed nothing")
		}
	})
}

// TestFixtureAccounting proves that a fixture counts its own reads only, and
// that each metric drains by itself.
func TestFixtureAccounting(t *testing.T) {
	read := func(st *Store, label string, times int) {
		t.Helper()
		for range times {
			var size int
			if err := st.pool.QueryRow(dbmetrics.WithReadLabel(t.Context(), label), `SELECT length(x) FROM (SELECT repeat('a',1000) AS x) AS s`).Scan(&size); err != nil || size != 1000 {
				t.Fatalf("size=%d err=%v", size, err)
			}
		}
	}
	first := conformanceStore(t)
	firstReads := first.reads
	read(first, "FixtureOld", 2)
	if got := readAccountingTotals(first.ReadStats(1000))["FixtureOld"]; got.Queries != 2 || got.Rows != 2 || got.Bytes == 0 {
		t.Fatalf("the first fixture counted %+v, want 2 queries and 2 rows", got)
	}
	// These reads stay undrained when the fixture ends.
	read(first, "FixtureOld", 3)

	second := conformanceStore(t)
	read(second, "FixtureNew", 4)
	ledger := newConformanceReadLedger(second)
	// A new connection's handshake counts as unlabeled bytes with no query.
	labeled := func(drained map[string]uint64) map[string]uint64 {
		delete(drained, dbmetrics.UnlabeledRead)
		return drained
	}
	if got, want := labeled(ledger.drainQueries()), map[string]uint64{"FixtureNew": 4}; !maps.Equal(got, want) {
		t.Fatalf("queries = %v, want %v", got, want)
	}
	read(second, "FixtureNew", 1)
	if got, want := labeled(ledger.drainRows()), map[string]uint64{"FixtureNew": 5}; !maps.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	if got, want := labeled(ledger.drainQueries()), map[string]uint64{"FixtureNew": 1}; !maps.Equal(got, want) {
		t.Fatalf("queries after the rows drain = %v, want %v", got, want)
	}
	if got := labeled(ledger.drainBytes()); len(got) != 1 || got["FixtureNew"] == 0 {
		t.Fatalf("bytes = %v, want the new label alone", got)
	}
	if got := labeled(ledger.drainBytes()); len(got) != 0 {
		t.Fatalf("a second drain = %v, want nothing", got)
	}
	if second.reads == firstReads || second == first || second.pool == first.pool {
		t.Fatal("the second fixture shares a store, pool or read ledger with the first")
	}
}

func TestPostgresConformanceIntegration(t *testing.T) {
	integrationDatabaseURL(t)
	storetest.RunAll(t, storetest.Factory{
		ClaimService: func(st store.Store, cfg *config.Config) func(context.Context, string, core.WorkOrderClaim) (core.WorkOrder, error) {
			service := &workorder.Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
			return service.Claim
		},
		ListPage: func(st store.Store) func(context.Context, store.LiveWorkOrderQuery, func(context.Context, []core.WorkOrder) []core.WorkOrder) ([]core.WorkOrder, int, error) {
			service := &workorder.Service{Store: st}
			return func(ctx context.Context, q store.LiveWorkOrderQuery, project func(context.Context, []core.WorkOrder) []core.WorkOrder) ([]core.WorkOrder, int, error) {
				page, err := service.ListPage(ctx, q, project)
				return page.Items, page.Total, err
			}
		},
		UsageService: func(st store.Store) storetest.UsageServiceFuncs {
			service := &workorder.Service{Store: st}
			return storetest.UsageServiceFuncs{
				Report: func(ctx context.Context, id, session string, usage store.WorkOrderUsage) (core.WorkOrder, error) {
					return service.ReportUsage(ctx, id, session, workorder.UsageReport{TokensIn: usage.TokensIn, TokensOut: usage.TokensOut,
						CacheReadTokens: usage.CacheReadTokens, CacheWriteTokens: usage.CacheWriteTokens, CostUSD: usage.CostUSD, Model: usage.ResolvedModel, RateLimit: usage.RateLimit})
				},
				Progress: service.Progress,
			}
		},
		ReviewSweep: func(ctx context.Context, st store.Store, cfg *config.Config, head string, now time.Time) (int, error) {
			service := &workorder.Service{
				Store:          st,
				ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
				ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
					return githubtrigger.ReviewTarget{Number: 7, HeadSHA: head}, nil
				},
			}
			return service.SweepAutomaticReviewRecovery(ctx, now)
		},
		ProductionCapable: true,
		Capabilities:      storetest.Capabilities{Identity: true, Membership: true, Tokens: true},
		New: func(t *testing.T, repos []config.Repo) storetest.Fixture {
			t.Helper()
			st := conformanceStore(t)
			workspace := "conformance-" + core.NewTaskID()
			ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
			cfg := &config.Config{Workspace: workspace, Repos: repos, Routing: config.Routing{Stages: map[string]config.StageRoute{
				"implement": {Timeout: time.Hour}, "review": {Execution: config.ExecutionMCP, Timeout: time.Hour},
			}}}
			if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			reads := newConformanceReadLedger(st)
			return storetest.Fixture{ArtifactListStatements: storetest.ArtifactListStatementsExactlyTwo, DrainReadBytes: reads.drainBytes, DrainReadQueries: reads.drainQueries, DrainReadRows: reads.drainRows, VerificationClaimReads: verificationClaimReads(workspace), RestoreSupersededDeliveries: func(t *testing.T, ctx context.Context, taskID string) {
				t.Helper()
				tag, err := st.pool.Exec(ctx, `UPDATE verification_publication_deliveries SET state='pending', body=jsonb_set(body, '{State}', '"pending"') WHERE workspace_id=$1 AND task_id=$2 AND state='superseded'`, workspace, taskID)
				if err != nil || tag.RowsAffected() == 0 {
					t.Fatalf("restore superseded delivery: %v, rows %d", err, tag.RowsAffected())
				}
			}, DeliveryPassSkipsHeldKeys: true, HoldDeliveryKey: func(t *testing.T, ctx context.Context, key string) func() {
				t.Helper()
				tx, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err = lockVerificationDeliveryTx(ctx, tx, key); err != nil {
					t.Fatalf("take the delivery lock: %v", err)
				}
				return func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }
			}, HoldTaskRow: func(t *testing.T, ctx context.Context, taskID string) func() {
				t.Helper()
				tx, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var id string
				if err = tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace, taskID).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }
			}, SummaryWorker: func(st store.Store, cfg *config.Config, forge storetest.SummaryForge) queue.Registration {
				d := dispatch.New(st, cfg, nil)
				d.ReadVerificationPR, d.WriteVerificationPR = forge.Read, forge.Write
				d.WorkspaceGitHubApps, d.GitHubApps = forge.Apps, forge.Client
				for _, registration := range d.Registrations(nil) {
					if registration.Kind == (queue.VerificationPublicationArgs{}).Kind() {
						return registration
					}
				}
				panic("the daemon registers no verification summary job")
			}, RestoreHistoricalDelivery: func(t *testing.T, ctx context.Context, taskID string, generation int, state, errorClass string, next *time.Time) {
				t.Helper()
				var raw []byte
				if err := st.pool.QueryRow(ctx, `SELECT body FROM verification_publication_deliveries WHERE workspace_id=$1 AND task_id=$2 AND generation=$3 AND state='superseded'`, workspace, taskID, generation).Scan(&raw); err != nil {
					t.Fatalf("historical delivery generation %d: %v", generation, err)
				}
				var d core.VerificationDelivery
				if err := json.Unmarshal(raw, &d); err != nil {
					t.Fatal(err)
				}
				d.State, d.ErrorClass, d.NextAttemptAt = state, errorClass, next
				body, err := json.Marshal(d)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.pool.Exec(ctx, `UPDATE verification_publication_deliveries SET state=$4, body=$5, next_attempt_at=$6 WHERE workspace_id=$1 AND task_id=$2 AND generation=$3`, workspace, taskID, generation, state, body, next); err != nil {
					t.Fatal(err)
				}
			}, SeedForeignVerificationOperation: func(t *testing.T, ctx context.Context, taskID string) {
				t.Helper()
				tag, err := st.pool.Exec(ctx, `INSERT INTO verification_operations(workspace_id,id,task_id,context_id,run_id,logical_key,key_hash,state,body) SELECT workspace_id,id||'-malformed',task_id,context_id,run_id,logical_key||'-malformed',md5(id)||md5(id),'completed','{"ID":7,"StepID":7}'::jsonb FROM verification_operations WHERE workspace_id=$1 AND task_id=$2 LIMIT 1`, workspace, taskID)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed malformed operation: %v, rows %d", err, tag.RowsAffected())
				}
			}, ImplementerEvidenceRows: func(t *testing.T, ctx context.Context) storetest.ImplementerEvidenceRows {
				t.Helper()
				column := func(query string) (values []string) {
					rows, err := st.pool.Query(ctx, query, workspace)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					for rows.Next() {
						var value string
						if err = rows.Scan(&value); err != nil {
							t.Fatal(err)
						}
						values = append(values, value)
					}
					if err = rows.Err(); err != nil {
						t.Fatal(err)
					}
					return values
				}
				return storetest.ImplementerEvidenceRows{
					Staging: column(`SELECT attempt_id||'|'||upload_id||'|'||chunk_index||'|'||encode(sha256(CASE WHEN chunk_index<0 THEN convert_to(header::text,'UTF8') ELSE content END),'hex') FROM implementer_uploads WHERE workspace_id=$1`),
					Blobs:   column(`SELECT id FROM artifacts WHERE workspace_id=$1`),
					Links:   column(`SELECT artifact_id||'|'||COALESCE(task_id,'')||'|'||role FROM artifact_links WHERE workspace_id=$1`),
				}
			}, AwaitWorkspaceLockWait: func(t *testing.T, ctx context.Context, workspace string, done <-chan struct{}) {
				t.Helper()
				// The row lock on the workspace is the first lock that an
				// archive and a role change share, so a session that waits in
				// that statement for another session is the second command. The
				// relation lock names this fixture's own schema.
				for {
					select {
					case <-done:
						t.Fatal("the second command finished without waiting for the workspace lock")
					case <-ctx.Done():
						t.Fatalf("the second command never waited: %v", ctx.Err())
					default:
					}
					var waiting int
					if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity a WHERE a.query LIKE 'SELECT name,archived%FROM workspaces%FOR UPDATE%' AND cardinality(pg_blocking_pids(a.pid))>0
						AND EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid=a.pid AND l.relation='workspaces'::regclass AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&waiting); err != nil {
						t.Fatalf("read the waiting command: %v", err)
					}
					if waiting > 0 {
						return
					}
				}
			}, AwaitImplementerEvidenceWait: func(t *testing.T, ctx context.Context, taskID string, done <-chan struct{}) {
				t.Helper()
				// The upload's first statement is the task-operation lock, so
				// a session that waits in it for another session is the
				// second upload.
				for {
					select {
					case <-done:
						t.Fatal("the second upload finished without waiting for the task-operation lock")
					case <-ctx.Done():
						t.Fatalf("the second upload never waited: %v", ctx.Err())
					default:
					}
					var waiting int
					if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity a JOIN pg_locks l ON l.pid=a.pid AND NOT l.granted AND l.locktype='advisory'
						WHERE a.datname=current_database() AND a.query LIKE 'SELECT pg_advisory_xact_lock%' AND cardinality(pg_blocking_pids(a.pid))>0
						AND l.objid::bigint=(hashtext($1)::bigint & 4294967295)`, "conveyor:task-operation:"+workspace+":"+taskID).Scan(&waiting); err != nil {
						t.Fatalf("read the waiting upload: %v", err)
					}
					if waiting > 0 {
						return
					}
				}
			}, ReopenVerification: func(t *testing.T) store.Backend {
				return conformanceSchema.extraStore(t, st, nil)
			}, Backend: st, Context: ctx, Workspace: workspace, Config: cfg, ArtifactRepairEvents: func(ctx context.Context) ([]core.Event, error) {
				rows, err := st.pool.Query(ctx, `SELECT kind,actor_id,payload_json FROM events WHERE workspace_id=$1 AND kind='artifact.metadata_repaired' ORDER BY id`, workspaceFromArtifactContext(ctx))
				if err != nil {
					return nil, err
				}
				defer rows.Close()
				var result []core.Event
				for rows.Next() {
					var e core.Event
					if err := rows.Scan(&e.Kind, &e.ActorID, &e.Payload); err != nil {
						return nil, err
					}
					result = append(result, e)
				}
				return result, rows.Err()
			}, WorkspaceEvents: st.WorkspaceEventsForTest, SeedLegacy: postgresConformanceLegacySeed(st, ctx, workspace), SeedHistoricalLink: func(t *testing.T, ctx context.Context, link core.LineageLink) {
				if _, err := st.pool.Exec(ctx, `INSERT INTO links (workspace_id,src_type,src_id,dst_type,dst_id,kind,legacy_created_by_event,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
					link.Workspace, string(link.SrcType), link.SrcID, string(link.DstType), link.DstID, link.Kind, link.LegacyCreatedByEvent, link.CreatedAt); err != nil {
					t.Fatal(err)
				}
			}, SeedArtifact: func(t *testing.T, ctx context.Context, a core.Artifact, b []byte) {
				_, err := st.pool.Exec(ctx, `UPDATE artifacts SET content_type=$3,size_bytes=$4,content=$5 WHERE workspace_id=$1 AND id=$2`, a.Workspace, a.ID, a.ContentType, a.SizeBytes, b)
				if err != nil {
					t.Fatal(err)
				}
			}, ArtifactRowCounts: func(t *testing.T, ctx context.Context, workspace, id string) (artifacts, links int) {
				t.Helper()
				if err := st.pool.QueryRow(ctx, `SELECT COUNT(*) FROM artifacts WHERE workspace_id=$1 AND id=$2`, workspace, id).Scan(&artifacts); err != nil {
					t.Fatal(err)
				}
				if err := st.pool.QueryRow(ctx, `SELECT COUNT(*) FROM artifact_links WHERE workspace_id=$1 AND artifact_id=$2`, workspace, id).Scan(&links); err != nil {
					t.Fatal(err)
				}
				return artifacts, links
			}, ArtifactOwnerReason: func(_ storetest.ArtifactOwnerKind, workspace, _ string) string {
				return "artifact attachment does not belong to workspace " + workspace
			}, SeedEvents: func(t *testing.T, ctx context.Context, base int64, events []core.Event) []core.Event {
				return postgresSeedEvents(t, st, ctx, base, events)
			}, SetMapFinishedTimes: func(t *testing.T, ctx context.Context, times map[string]time.Time) {
				setMapFinishedTimes(t, st, ctx, workspace, times)
			}, SeedWorkspaceConfigYAML: func(t *testing.T, ctx context.Context, raw string) {
				// A row an earlier release wrote; the version is unchanged.
				tag, err := st.pool.Exec(ctx, `UPDATE workspaces SET config_yaml=$1 WHERE id=$2`, raw, workspace)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed workspace config: rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, WorkspaceConfigYAML: func(t *testing.T, ctx context.Context) string {
				var raw string
				if err := st.pool.QueryRow(ctx, `SELECT config_yaml FROM workspaces WHERE id=$1`, workspace).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				return raw
			}, SeedTaskIntakeKey: func(t *testing.T, ctx context.Context, taskID, key string) bool {
				// tasks_workspace_intake_key_idx refuses a duplicate key, so
				// PostgreSQL never holds one; the write proves the refusal.
				_, err := st.pool.Exec(ctx, `UPDATE tasks SET intake_key=$1 WHERE workspace_id=$2 AND id=$3`, key, workspace, taskID)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
					t.Fatalf("duplicate intake key write = %v, want a unique violation", err)
				}
				return false
			}, SeedRiskRating: func(t *testing.T, ctx context.Context, rating core.RiskRating) {
				// A reviewer rating a verdict recorded before verdicts stopped
				// stating a tier; no public writer accepts the source
				// (component-risk-review invariant 17).
				if err := st.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
					if err := lockWorkOrderTaskTx(ctx, tx, workspace, rating.TaskID); err != nil {
						return err
					}
					return insertRiskRatingTx(ctx, tx, q, rating)
				}); err != nil {
					t.Fatal(err)
				}
			}, SeedLifecycleCorrectionEdge: func(t *testing.T, ctx context.Context, event core.Event) core.Event {
				event.ID = 1
				return postgresSeedEvents(t, st, ctx, 0, []core.Event{event})[0]
			}, SeedStoredStaleWorkOrder: func(t *testing.T, ctx context.Context, orderID string, exhausted bool, scheduledAt time.Time) {
				// A row the retired queue clock left; no command writes stale
				// any more (component-work-orders invariant 5).
				var scheduled any
				if !scheduledAt.IsZero() {
					scheduled = scheduledAt
				}
				tag, err := st.pool.Exec(ctx, `UPDATE work_orders SET state='stale',
					retry_suppressed=CASE WHEN $3 THEN true ELSE retry_suppressed END,
					retry_suppression_reason=CASE WHEN $3 THEN 'automatic recovery exhausted' ELSE retry_suppression_reason END,
					automatic_recovery_count=CASE WHEN $3 THEN 2 ELSE automatic_recovery_count END,
					automatic_recovery_window_started_at=CASE WHEN $3 THEN now() - interval '1 hour' ELSE automatic_recovery_window_started_at END,
					next_automatic_recovery_at=CASE WHEN $4::timestamptz IS NOT NULL THEN $4::timestamptz WHEN $3 THEN NULL ELSE next_automatic_recovery_at END
					WHERE workspace_id=$1 AND id=$2`, workspace, orderID, exhausted, scheduled)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed stored stale rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, SeedStoredArchive: func(t *testing.T, ctx context.Context, tier, documentID string) {
				ws, _ := store.WorkspaceFromContext(ctx)
				table := map[string]string{core.DecisionSweepTierRequirement: "requirements", core.DecisionSweepTierSystemDesign: "system_designs"}[tier]
				tag, err := st.pool.Exec(ctx, `UPDATE `+table+` SET archived_at=now(),archived_by='earlier-release',updated_at=now() WHERE workspace_id=$1 AND id=$2 AND archived_at IS NULL`, ws, documentID)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed stored archive rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, ClaimIdentities: func(ctx context.Context, taskID string) ([]store.ClaimIdentity, error) {
				rows, err := st.pool.Query(ctx, `SELECT task_id,work_order_id,attempt_id,stage,session_id,client_token_hash,claimed_at
					FROM work_order_claim_identities WHERE workspace_id=$1 AND task_id=$2`, workspace, taskID)
				if err != nil {
					return nil, err
				}
				defer rows.Close()
				var identities []store.ClaimIdentity
				for rows.Next() {
					var identity store.ClaimIdentity
					if err = rows.Scan(&identity.TaskID, &identity.WorkOrderID, &identity.AttemptID, &identity.Stage, &identity.SessionID, &identity.ClientTokenHash, &identity.ClaimedAt); err != nil {
						return nil, err
					}
					identities = append(identities, identity)
				}
				if err = rows.Err(); err != nil {
					return nil, err
				}
				return identities, nil
			}, SeedClaimRulePins: func(t *testing.T, ctx context.Context, orderID string, pins storetest.ClaimRulePins) {
				tag, err := st.pool.Exec(ctx, `UPDATE work_orders SET required_model=$1,required_harness=$2,required_effort=$3,required_harness_config=$4::jsonb
					WHERE workspace_id=$5 AND id=$6`, pins.Model, pins.Harness, pins.Effort, string(harnessSnapshotJSON(pins.HarnessConfig)), workspace, orderID)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed execution pins rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, StoredClaimRulePins: func(t *testing.T, ctx context.Context, orderID string) storetest.ClaimRulePins {
				var pins storetest.ClaimRulePins
				var raw []byte
				if err := st.pool.QueryRow(ctx, `SELECT required_model,required_harness,required_effort,required_harness_config FROM work_orders
					WHERE workspace_id=$1 AND id=$2`, workspace, orderID).Scan(&pins.Model, &pins.Harness, &pins.Effort, &raw); err != nil {
					t.Fatal(err)
				}
				pins.HarnessConfig = storetest.DecodeClaimRuleHarness(t, raw)
				return pins
			}, SeedLegacySpecGate: func(t *testing.T, ctx context.Context, taskID string, version int) {
				if _, err := st.pool.Exec(ctx, `INSERT INTO legacy_spec_gate_versions (workspace_id,task_id,spec_version) VALUES ($1,$2,$3)`, workspace, taskID, version); err != nil {
					t.Fatal(err)
				}
			}, SeedStoredTaskHold: func(t *testing.T, ctx context.Context, taskID string) {
				// A row written before the hold retirement; no public writer
				// sets the column (DEC-125(3); component-persistence).
				tag, err := st.pool.Exec(ctx, `UPDATE tasks SET hold=true WHERE workspace_id=$1 AND id=$2`, workspace, taskID)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed stored hold rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, SeedVerificationAttemptAuthorization: func(t *testing.T, ctx context.Context, attemptID, authorizationID string) {
				// A row an ungated start wrote before this rule. The retention
				// guard refuses ordinary attempt updates, so only this isolated
				// transaction changes its trigger mode
				// (component-verification-service invariant 19).
				tx, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err = tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
					t.Fatal(err)
				}
				tag, err := tx.Exec(ctx, `UPDATE verification_attempts SET body=jsonb_set(body,'{ReplayAuthorizationID}',to_jsonb($3::text)) WHERE workspace_id=$1 AND id=$2`, workspace, attemptID, authorizationID)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed attempt authorization rows=%d err=%v", tag.RowsAffected(), err)
				}
				if err = tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}, SeedHistoricalVerification: func(t *testing.T, ctx context.Context, seed storetest.HistoricalVerificationSeed) {
				// Records an earlier release wrote while server grants
				// existed. The retention guard refuses ordinary updates, so
				// only this isolated transaction changes its trigger mode
				// (DEC-175(4)).
				if seed.Table != "verification_attempts" && seed.Table != "verification_contexts" && seed.Table != "verification_operations" {
					t.Fatalf("seed table %q is not a historical verification table", seed.Table)
				}
				tx, err := st.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err = tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
					t.Fatal(err)
				}
				for _, value := range seed.Set {
					tag, err := tx.Exec(ctx, `UPDATE `+seed.Table+` SET body=jsonb_set(body,$3::text[],$4::jsonb) WHERE workspace_id=$1 AND id=$2`, workspace, seed.ID, value.Path, string(value.Value))
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("seed historical verification rows=%d err=%v", tag.RowsAffected(), err)
					}
				}
				if seed.OrderID != "" {
					tag, err := tx.Exec(ctx, `UPDATE work_orders SET checkpoint=$3::jsonb WHERE workspace_id=$1 AND id=$2`, workspace, seed.OrderID, string(seed.Checkpoint))
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("seed historical checkpoint rows=%d err=%v", tag.RowsAffected(), err)
					}
				}
				if err = tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}, ReadVerificationOperationBody: func(t *testing.T, ctx context.Context, id string) json.RawMessage {
				var body json.RawMessage
				if err := st.pool.QueryRow(ctx, `SELECT body FROM verification_operations WHERE workspace_id=$1 AND id=$2`, workspace, id).Scan(&body); err != nil {
					t.Fatal(err)
				}
				return body
			}, SeedDashboardSessionTimes: func(t *testing.T, ctx context.Context, sessionID string, lastUsedAgo, expiresIn time.Duration) {
				// No public writer sets a session's stored times
				// (component-identity-membership).
				tag, err := st.pool.Exec(ctx, `UPDATE dashboard_sessions SET last_used_at=now()-$2::bigint*interval '1 microsecond',expires_at=now()+$3::bigint*interval '1 microsecond' WHERE id=$1`, sessionID, lastUsedAgo.Microseconds(), expiresIn.Microseconds())
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed dashboard session times rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, DashboardSessionTimes: func(t *testing.T, ctx context.Context, sessionID string) (time.Time, time.Time) {
				var lastUsed *time.Time
				var expires time.Time
				if err := st.pool.QueryRow(ctx, `SELECT last_used_at,expires_at FROM dashboard_sessions WHERE id=$1`, sessionID).Scan(&lastUsed, &expires); err != nil {
					t.Fatal(err)
				}
				if lastUsed == nil {
					return time.Time{}, expires.UTC()
				}
				return lastUsed.UTC(), expires.UTC()
			}, SeedCredentialLastUsed: func(t *testing.T, ctx context.Context, credentialID string, lastUsedAgo time.Duration) {
				// No public writer sets a credential's last use
				// (component-identity-membership).
				tag, err := st.pool.Exec(ctx, `UPDATE user_tokens SET last_used_at=now()-$2::bigint*interval '1 microsecond' WHERE id=$1`, credentialID, lastUsedAgo.Microseconds())
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("seed credential last use rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, SeedStoredAgentCredential: func(t *testing.T, ctx context.Context, userID, label string, revoked bool) (string, string) {
				return seedStoredAgentCredential(t, ctx, st, userID, label, revoked)
			}, CredentialLastUsed: func(t *testing.T, ctx context.Context, credentialID string) time.Time {
				var lastUsed *time.Time
				if err := st.pool.QueryRow(ctx, `SELECT last_used_at FROM user_tokens WHERE id=$1`, credentialID).Scan(&lastUsed); err != nil {
					t.Fatal(err)
				}
				if lastUsed == nil {
					return time.Time{}
				}
				return lastUsed.UTC()
			}, OAuthDeploymentEvents: func(t *testing.T, ctx context.Context) []core.Event {
				return oauthDeploymentEvents(t, ctx, st)
			}, DeploymentEvents: func(t *testing.T, ctx context.Context, kindPrefix string) []core.Event {
				return deploymentEvents(t, ctx, st, kindPrefix)
			}, ReactivateUser: func(t *testing.T, ctx context.Context, userID string) {
				t.Helper()
				tag, err := st.pool.Exec(ctx, `UPDATE users SET status='active' WHERE id=$1 AND status='deactivated'`, userID)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("reactivate account rows=%d err=%v", tag.RowsAffected(), err)
				}
			}, RevocationSnapshot: func(t *testing.T, ctx context.Context, email string) []storetest.RevocationRow {
				return revocationRows(t, ctx, st, email)
			}, AccountTokenRows: func(t *testing.T, ctx context.Context, userID string) []string {
				return accountTokenRows(t, ctx, st, userID)
			}, AwaitIdentityWait: func(t *testing.T, ctx context.Context, wait storetest.IdentityWait, done <-chan struct{}) {
				awaitIdentityWait(t, ctx, st, wait, done)
			}, AgeOAuthRecord: func(t *testing.T, ctx context.Context, table storetest.OAuthTable, id string, by time.Duration) {
				ageOAuthRecord(t, ctx, st, table, id, by)
			}, OAuthStoredRows: func(t *testing.T, ctx context.Context) []storetest.OAuthStoredRow {
				return oauthStoredRows(t, ctx, st)
			}, AgeEnvironmentKey: func(t *testing.T, ctx context.Context, keyID string, by time.Duration) {
				ageEnvironmentKey(t, ctx, st, keyID, by)
			}, StoredEnvironmentKey: func(t *testing.T, ctx context.Context, keyID string) storetest.EnvironmentStoredKey {
				return storedEnvironmentKey(t, ctx, st, keyID)
			}, CloseFeedbackReport: func(t *testing.T, ctx context.Context, reportID string, at time.Time) {
				closeFeedbackReport(t, ctx, st, reportID, at)
			}, SeedFeedbackReportLink: func(t *testing.T, ctx context.Context, link store.FeedbackReportLink) {
				seedFeedbackReportLink(t, ctx, st, link)
			}, PlanActAtomicFault: func(t *testing.T, ctx context.Context, request storetest.PlanActAtomicFaultRequest) storetest.PlanActAtomicFault {
				return planActAtomicFault(t, ctx, st, workspace, request)
			}, PlanActAtomicRows: func(t *testing.T, ctx context.Context, taskID string) []storetest.PlanActAtomicRow {
				return planActAtomicRows(t, ctx, st, workspace, taskID)
			}, SeedPlanActAtomicReplay: func(t *testing.T, ctx context.Context, replay storetest.PlanActAtomicReplay) {
				seedPlanActAtomicReplay(t, ctx, st, workspace, replay)
			}, LineageHTTP: func(*testing.T) http.Handler {
				// The shared-token operator fixture (component-lineage).
				server := httpapi.NewServer(st)
				server.Credentials = nil
				server.Workspace, server.BearerToken = workspace, storetest.LineageHTTPToken
				return server.Handler()
			}}
		},
	})
}

func workspaceFromArtifactContext(ctx context.Context) string {
	ws, _ := store.WorkspaceFromContext(ctx)
	return ws
}

// verificationClaimReadWorkspaces routes the backend's verification claim
// read observer to the conformance fixture of each workspace, so parallel
// fixtures never see each other's reads.
var (
	verificationClaimReadWorkspaces sync.Map
	verificationClaimReadInstall    sync.Once
)

// verificationClaimReads is the fixture's VerificationClaimReads: it records
// the tasks whose verification rows ReconcileVerificationClaims reads in the
// workspace, through the backend's internal read boundary.
func verificationClaimReads(workspaceID string) func(*testing.T) func() []string {
	return func(t *testing.T) func() []string {
		verificationClaimReadInstall.Do(func() {
			observe := func(workspace, taskID string) {
				if recorder, ok := verificationClaimReadWorkspaces.Load(workspace); ok {
					recorder.(*verificationClaimReadRecorder).add(taskID)
				}
			}
			verificationClaimReadObserver.Store(&observe)
		})
		recorder := &verificationClaimReadRecorder{}
		verificationClaimReadWorkspaces.Store(workspaceID, recorder)
		t.Cleanup(func() { verificationClaimReadWorkspaces.Delete(workspaceID) })
		return recorder.ids
	}
}

type verificationClaimReadRecorder struct {
	mu   sync.Mutex
	read []string
}

func (r *verificationClaimReadRecorder) add(taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.read = append(r.read, taskID)
}

func (r *verificationClaimReadRecorder) ids() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.read...)
}

// conformanceReadLedger keeps the store's read ledger in three pending maps
// (bytes, queries, rows per read label). Every ReadStats call drains the whole
// ledger, so each drain collects a fresh interval into all three maps, then
// returns and clears only the metric it was asked for. Reads collected while
// another metric was drained stay pending for that metric's next drain.
type conformanceReadLedger struct {
	st      *Store
	mu      sync.Mutex
	bytes   map[string]uint64
	queries map[string]uint64
	rows    map[string]uint64
}

func newConformanceReadLedger(st *Store) *conformanceReadLedger {
	return &conformanceReadLedger{
		st:      st,
		bytes:   map[string]uint64{},
		queries: map[string]uint64{},
		rows:    map[string]uint64{},
	}
}

// drainBytes returns the bytes per read label since the previous bytes drain.
func (l *conformanceReadLedger) drainBytes() map[string]uint64 {
	return l.drain(&l.bytes)
}

// drainQueries returns the queries per read label since the previous queries drain.
func (l *conformanceReadLedger) drainQueries() map[string]uint64 {
	return l.drain(&l.queries)
}

// drainRows returns the rows per read label since the previous rows drain.
func (l *conformanceReadLedger) drainRows() map[string]uint64 {
	return l.drain(&l.rows)
}

func (l *conformanceReadLedger) drain(pending *map[string]uint64) map[string]uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, total := range l.st.ReadStats(1 << 16).Top {
		l.bytes[total.Label] += total.Bytes
		l.queries[total.Label] += total.Queries
		l.rows[total.Label] += total.Rows
	}
	drained := *pending
	*pending = map[string]uint64{}
	return drained
}

// oauthDeploymentEvents reads the appended OAuth audit records.
func oauthDeploymentEvents(t *testing.T, ctx context.Context, st *Store) []core.Event {
	t.Helper()
	return deploymentEvents(t, ctx, st, "identity.oauth_")
}

// deploymentEvents reads the appended audit records whose kind starts with the
// literal kindPrefix from the deployment ledger itself; no workspace feed
// carries them.
func deploymentEvents(t *testing.T, ctx context.Context, st *Store, kindPrefix string) []core.Event {
	t.Helper()
	rows, err := st.pool.Query(ctx, `SELECT id,kind,actor_id,actor_role,payload_json,at FROM deployment_events WHERE starts_with(kind, $1) ORDER BY at,id`, kindPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		var event core.Event
		var role string
		if err := rows.Scan(&event.ID, &event.Kind, &event.ActorID, &role, &event.Payload, &event.At); err != nil {
			t.Fatal(err)
		}
		event.ActorRole = core.ActorRole(role)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

// revocationRows reads every stored identity row that belongs to email in one
// statement, ordered by table and key.
func revocationRows(t *testing.T, ctx context.Context, st *Store, email string) []storetest.RevocationRow {
	t.Helper()
	rows, err := st.pool.Query(ctx, `WITH owned AS (SELECT * FROM users WHERE email=$1)
SELECT 'users' AS source, id AS key, '' AS account, status AS value, NULL::timestamptz AS expires, NULL::timestamptz AS redeemed, to_jsonb(owned)::text AS record FROM owned
UNION ALL SELECT 'dashboard_sessions', s.id, s.user_id, '', NULL, NULL, to_jsonb(s)::text FROM dashboard_sessions s WHERE s.user_id IN (SELECT id FROM owned)
UNION ALL SELECT 'workspace_role_bindings', b.workspace_id, b.user_id, b.role, NULL, NULL, to_jsonb(b)::text FROM workspace_role_bindings b WHERE b.user_id IN (SELECT id FROM owned)
UNION ALL SELECT 'workspace_membership_invitations', i.workspace_id, '', i.role, NULL, NULL, to_jsonb(i)::text FROM workspace_membership_invitations i WHERE i.email=$1
UNION ALL SELECT 'invitation_signin_tokens', l.id, COALESCE(l.user_id,''), '', l.expires_at, l.redeemed_at, to_jsonb(l)::text FROM invitation_signin_tokens l WHERE l.email=$1 OR l.user_id IN (SELECT id FROM owned)
ORDER BY source, key, account`, email)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storetest.RevocationRow
	for rows.Next() {
		var row storetest.RevocationRow
		var expires, redeemed *time.Time
		if err := rows.Scan(&row.Table, &row.ID, &row.UserID, &row.Value, &expires, &redeemed, &row.Record); err != nil {
			t.Fatal(err)
		}
		if expires != nil {
			row.ExpiresAt = expires.UTC()
		}
		if redeemed != nil {
			row.RedeemedAt = redeemed.UTC()
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// accountTokenRows returns every stored access token of one account, with each
// column.
func accountTokenRows(t *testing.T, ctx context.Context, st *Store, userID string) []string {
	t.Helper()
	rows, err := st.pool.Query(ctx, `SELECT to_jsonb(t)::text FROM user_tokens t WHERE t.user_id=$1 ORDER BY t.id`, userID)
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

// identityWaitStatements holds the statement in which a write waits for each
// lock of an account status act.
var identityWaitStatements = map[storetest.IdentityWait]string{
	storetest.IdentityWaitAct:       `SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-bootstrap'))%`,
	storetest.IdentityWaitEmail:     `SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-email:'%`,
	storetest.IdentityWaitWorkspace: `SELECT %FROM workspaces WHERE id=$1 FOR UPDATE%`,
	storetest.IdentityWaitAccount:   `SELECT %FROM users WHERE id=$1%FOR UPDATE%`,
}

// awaitIdentityWait returns once a session waits in wait's statement for a
// session whose open transaction last ran the locking read of an account
// status act, so the reported blocker is the act that the test holds.
func awaitIdentityWait(t *testing.T, ctx context.Context, st *Store, wait storetest.IdentityWait, done <-chan struct{}) {
	t.Helper()
	statement, ok := identityWaitStatements[wait]
	if !ok {
		t.Fatalf("no statement is known for a wait for %s", wait)
	}
	for {
		select {
		case <-done:
			t.Fatalf("the write finished without waiting for %s", wait)
		case <-ctx.Done():
			t.Fatalf("the write never waited for %s: %v", wait, ctx.Err())
		default:
		}
		var waiting int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity a
			JOIN pg_locks l ON l.pid=a.pid AND NOT l.granted
			JOIN pg_stat_activity b ON b.pid=ANY(pg_blocking_pids(a.pid))
			WHERE a.datname=current_database() AND a.query LIKE $1
			AND b.state='idle in transaction' AND b.query LIKE 'SELECT id,status FROM users WHERE email=%FOR UPDATE'`, statement).Scan(&waiting); err != nil {
			t.Fatalf("read the waiting write: %v", err)
		}
		if waiting > 0 {
			return
		}
	}
}

// oauthTimeColumns lists every stored time of each OAuth table.
var oauthTimeColumns = map[storetest.OAuthTable][]string{
	storetest.OAuthClientsTable:            {"created_at", "unused_expires_at", "first_used_at"},
	storetest.OAuthAuthorizationCodesTable: {"created_at", "expires_at", "consumed_at"},
	storetest.OAuthGrantsTable:             {"created_at", "last_used_at", "revoked_at"},
	storetest.OAuthTokensTable:             {"created_at", "expires_at", "rotated_at"},
}

// ageOAuthRecord moves every stored time of one OAuth row back by by.
func ageOAuthRecord(t *testing.T, ctx context.Context, st *Store, table storetest.OAuthTable, id string, by time.Duration) {
	t.Helper()
	columns, ok := oauthTimeColumns[table]
	if !ok {
		t.Fatalf("unknown OAuth table %q", table)
	}
	sets := make([]string, 0, len(columns))
	for _, column := range columns {
		sets = append(sets, column+"="+column+"-$2::bigint*interval '1 microsecond'")
	}
	tag, err := st.pool.Exec(ctx, "UPDATE "+string(table)+" SET "+strings.Join(sets, ",")+" WHERE id=$1", id, by.Microseconds())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age %s row %s rows=%d err=%v", table, id, tag.RowsAffected(), err)
	}
}

// oauthStoredRows renders every OAuth row: its digest column apart and every
// other column as text.
func oauthStoredRows(t *testing.T, ctx context.Context, st *Store) []storetest.OAuthStoredRow {
	t.Helper()
	var out []storetest.OAuthStoredRow
	for _, table := range []struct {
		name   storetest.OAuthTable
		digest string
	}{
		{storetest.OAuthClientsTable, ""},
		{storetest.OAuthAuthorizationCodesTable, "code_hash"},
		{storetest.OAuthGrantsTable, ""},
		{storetest.OAuthTokensTable, "token_hash"},
	} {
		digest := "NULL::bytea"
		text := "to_jsonb(r)::text"
		if table.digest != "" {
			digest = "r." + table.digest
			text = "(to_jsonb(r)-'" + table.digest + "')::text"
		}
		rows, err := st.pool.Query(ctx, "SELECT r.id,"+digest+","+text+" FROM "+string(table.name)+" r ORDER BY r.id")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			row := storetest.OAuthStoredRow{Table: table.name}
			if err := rows.Scan(&row.ID, &row.Digest, &row.Text); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			out = append(out, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// decisionClockRace is one released order that cites a decision, with the
// writers and the order clock run against it on real transactions.
type decisionClockRace struct {
	st            *Store
	ctx, human    context.Context
	taskID, order string
	cited         string
}

func newDecisionClockRace(t *testing.T) *decisionClockRace {
	t.Helper()
	st := conformanceStore(t)
	workspaceID := "decision-race-" + strings.ToLower(core.NewTaskID())
	base, cancel := context.WithTimeout(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID), time.Minute)
	t.Cleanup(cancel)
	if _, err := st.BootstrapWorkspaceConfig(base, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	r := &decisionClockRace{st: st, ctx: base, human: store.WithActor(base, store.Actor{ID: "operator", Role: core.ActorHuman})}
	r.cited = storetest.ConfirmCitedDecision(t, st, base, "")
	r.taskID = core.NewTaskID()
	r.order = r.taskID + "-implement-1"
	now := time.Now().UTC()
	if err := st.CreateTask(base, core.Task{ID: r.taskID, Workspace: workspaceID, Repo: "conveyor", Title: "Decision race", BaseBranch: "main", Branch: "conveyor/task-" + r.taskID, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(base, core.Job{ID: r.order, TaskID: r.taskID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.CreateWorkOrder(base, st, core.WorkOrder{ID: r.order, TaskID: r.taskID, JobID: r.order, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(base, st, r.order, core.WorkOrderClaim{ClaimantID: "worker", SessionID: "session", ClientToken: "token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ReleaseWorkerClaim(base, st, r.order, "worker", core.WorkOrderRelease{
		SessionID: "session", Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Replace the cited decision.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: r.cited}}},
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

// hold blocks every insert into table from its own connection, so the next
// transaction that writes there stops with its earlier row locks held. It
// returns the holder's backend and its release.
func (r *decisionClockRace) hold(t *testing.T, table string) (uint32, func()) {
	t.Helper()
	conn, err := conformanceSchema.admin.Acquire(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.Begin(r.ctx)
	if err != nil {
		conn.Release()
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() {
		_ = tx.Rollback(context.WithoutCancel(r.ctx))
		conn.Release()
	})
	t.Cleanup(release)
	if _, err = tx.Exec(r.ctx, "LOCK TABLE "+pgx.Identifier{conformanceSchema.name, table}.Sanitize()+" IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	return conn.Conn().PgConn().PID(), release
}

// awaitBlockedBy returns the backend that waits for holder and runs a
// statement holding fragment. It reads the server's own lock view and fails
// when done reports that the waiting call returned instead.
func (r *decisionClockRace) awaitBlockedBy(t *testing.T, holder uint32, fragment string, done <-chan error) uint32 {
	t.Helper()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		var pid int64
		err := conformanceSchema.admin.QueryRow(r.ctx, `SELECT pid FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)) AND position($2::text in query)>0 LIMIT 1`, int64(holder), fragment).Scan(&pid)
		if err == nil {
			return uint32(pid)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("read blocked backends: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("the call returned (%v) instead of waiting at %q", err, fragment)
		case <-r.ctx.Done():
			t.Fatalf("nothing waited at %q: %v", fragment, r.ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *decisionClockRace) start(call func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- call() }()
	return done
}

func (r *decisionClockRace) finish(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-r.ctx.Done():
		t.Fatalf("%s never finished: %v", what, r.ctx.Err())
	}
	return nil
}

func (r *decisionClockRace) tick() error {
	_, err := taskops.New(r.st).TickOrderClock(r.ctx, time.Now().UTC())
	return err
}

func (r *decisionClockRace) confirm(id string) func() error {
	return func() error { _, err := r.st.ConfirmDecision(r.human, id); return err }
}

func (r *decisionClockRace) dismiss(id string) func() error {
	return func() error { _, err := r.st.DismissDecision(r.human, id); return err }
}

// requireDecision reads one decision's committed row.
func (r *decisionClockRace) requireDecision(t *testing.T, id string, status core.DecisionStatus, supersededBy string) {
	t.Helper()
	decision, err := r.st.GetDecision(r.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if decision.Status != status || decision.SupersededBy != supersededBy {
		t.Fatalf("%s is %s by %q, want %s by %q", id, decision.Status, decision.SupersededBy, status, supersededBy)
	}
}

// proposals lists the committed proposals that name the cited decision.
func (r *decisionClockRace) proposals(t *testing.T) []string {
	t.Helper()
	decisions, err := r.st.ListDecisions(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, decision := range decisions {
		if decision.Status == core.DecisionProposed && decision.Supersedes == r.cited {
			out = append(out, decision.ID)
		}
	}
	return out
}

func (r *decisionClockRace) propose(supersedes string) func() error {
	return func() error {
		_, err := r.st.ProposeDecision(r.human, core.Decision{Statement: "Racing decision.", Context: "Race.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		return err
	}
}

// requireRecoveries checks the order, its recovery events, and its ledger
// rows: none and the original stop, or one that names successor.
func (r *decisionClockRace) requireRecoveries(t *testing.T, successor string) {
	t.Helper()
	order, err := r.st.GetWorkOrder(r.ctx, r.order)
	if err != nil {
		t.Fatal(err)
	}
	events, err := r.st.ListEvents(r.ctx, r.taskID)
	if err != nil {
		t.Fatal(err)
	}
	var directions []string
	for _, event := range events {
		if event.Kind == "work_order.recovered" {
			var payload struct {
				Direction string `json:"direction"`
			}
			if err = json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			directions = append(directions, payload.Direction)
		}
	}
	var ledger int
	if err = conformanceSchema.pool.QueryRow(r.ctx, `SELECT count(*) FROM work_order_recoveries WHERE workspace_id=$1 AND work_order_id=$2`, workspace(r.ctx), r.order).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if successor == "" {
		if len(directions) != 0 || ledger != 0 || order.Checkpoint == nil || order.LastAttemptOutcome != core.WorkOrderOutcomeReleased {
			t.Fatalf("directions=%q ledger=%d order=%+v, want the original stop", directions, ledger, order)
		}
		return
	}
	want := "Continue under the newly confirmed authority: " + r.cited + " by " + successor + "."
	if len(directions) != 1 || directions[0] != want || ledger != 1 || order.OperatorDirection != want || order.Checkpoint != nil || order.AutomaticRecoveryCount != 0 {
		t.Fatalf("directions=%q ledger=%d order=%+v, want one recovery %q", directions, ledger, order, want)
	}
}

// TestDecisionClockSerialization runs each decision writer against the order
// clock's cited-decision read in both orders. A table lock stops one side
// inside its transaction, the server reports the other side waiting, and only
// then does the first side go on, so no timing decides an outcome
// (component-work-orders rule 9; DEC-199).
func TestDecisionClockSerialization(t *testing.T) {
	integrationDatabaseURL(t)
	const locking = "FROM decisions WHERE workspace_id=$1 AND id=$2 FOR SHARE"

	t.Run("the clock waits for a confirmation and names it", func(t *testing.T) {
		r := newDecisionClockRace(t)
		won := storetest.ProposeCitedDecision(t, r.st, r.ctx, r.cited)
		holder, release := r.hold(t, "events")
		confirmed := r.start(r.confirm(won))
		writer := r.awaitBlockedBy(t, holder, "events", confirmed)
		ticked := r.start(r.tick)
		r.awaitBlockedBy(t, writer, locking, ticked)
		release()
		if err := errors.Join(r.finish(t, confirmed, "confirmation"), r.finish(t, ticked, "clock")); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, won)
	})

	t.Run("the clock waits for a confirmation and still sees its sibling", func(t *testing.T) {
		r := newDecisionClockRace(t)
		won, left := storetest.ProposeCitedDecision(t, r.st, r.ctx, r.cited), storetest.ProposeCitedDecision(t, r.st, r.ctx, r.cited)
		holder, release := r.hold(t, "events")
		confirmed := r.start(r.confirm(won))
		writer := r.awaitBlockedBy(t, holder, "events", confirmed)
		ticked := r.start(r.tick)
		r.awaitBlockedBy(t, writer, locking, ticked)
		release()
		if err := errors.Join(r.finish(t, confirmed, "confirmation"), r.finish(t, ticked, "clock")); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, "")

		// A dismissal locks only its proposal, so the clock does not wait for
		// it: it holds the order, and the dismissal's own committed notice
		// brings the pass that resumes it.
		holder, release = r.hold(t, "events")
		dismissed := r.start(r.dismiss(left))
		r.awaitBlockedBy(t, holder, "events", dismissed)
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, "")
		notices := r.st.Changes().Subscribe(workspace(r.ctx), changes.Deadline)
		defer notices.Close()
		select {
		case n := <-notices.C():
			t.Fatalf("uncommitted dismissal raised %+v", n)
		default:
		}
		release()
		if err := r.finish(t, dismissed, "dismissal"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-notices.C():
		case <-r.ctx.Done():
			t.Fatal("the committed dismissal raised no deadline notice")
		}
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, won)
	})

	// The proposal is inserted while the clock's locking statement already
	// waits, so only a second statement's snapshot can hold it.
	t.Run("the clock reads a proposal committed during its wait", func(t *testing.T) {
		r := newDecisionClockRace(t)
		holder, release := r.hold(t, "events")
		proposed := r.start(r.propose(r.cited))
		writer := r.awaitBlockedBy(t, holder, "events", proposed)
		var authority store.CitedAuthority
		read := r.start(func() error {
			return pgx.BeginFunc(r.ctx, conformanceSchema.pool, func(tx pgx.Tx) (err error) {
				authority, err = citedAuthorityTx(r.ctx, tx, []string{r.cited})
				return err
			})
		})
		r.awaitBlockedBy(t, writer, locking, read)
		release()
		if err := errors.Join(r.finish(t, proposed, "proposal"), r.finish(t, read, "clock read")); err != nil {
			t.Fatal(err)
		}
		pending := 0
		for _, decision := range authority.Decisions {
			if decision.Status == core.DecisionProposed && decision.Supersedes == r.cited {
				pending++
			}
		}
		if pending != 1 || len(authority.Decisions) != 2 {
			t.Fatalf("clock read = %+v, want %s and the proposal committed during the wait", authority.Decisions, r.cited)
		}
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, "")
	})

	// Clock first: a transaction holds the clock's own read, uncommitted. Each
	// writer has its own fixture, so neither result depends on the other.
	const writing = "FROM decisions WHERE workspace_id=$1 AND id=$2 FOR UPDATE"
	readClock := func(t *testing.T, r *decisionClockRace) (pgx.Tx, store.CitedAuthority) {
		t.Helper()
		tx, err := conformanceSchema.pool.Begin(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(r.ctx)) })
		authority, err := citedAuthorityTx(r.ctx, tx, []string{r.cited})
		if err != nil {
			t.Fatal(err)
		}
		return tx, authority
	}
	t.Run("a proposal waits for the clock", func(t *testing.T) {
		r := newDecisionClockRace(t)
		tx, authority := readClock(t, r)
		if len(authority.Decisions) != 1 {
			t.Fatalf("clock read = %+v, want %s alone", authority.Decisions, r.cited)
		}
		written := r.start(r.propose(r.cited))
		r.awaitBlockedBy(t, tx.Conn().PgConn().PID(), writing, written)
		if got := r.proposals(t); len(got) != 0 {
			t.Fatalf("proposals while the clock holds its read = %v, want none", got)
		}
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		if err := r.finish(t, written, "proposal"); err != nil {
			t.Fatal(err)
		}
		if got := r.proposals(t); len(got) != 1 {
			t.Fatalf("proposals after the clock committed = %v, want the new one", got)
		}
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, "")
	})
	t.Run("a confirmation waits for the clock", func(t *testing.T) {
		r := newDecisionClockRace(t)
		rival := storetest.ProposeCitedDecision(t, r.st, r.ctx, r.cited)
		tx, authority := readClock(t, r)
		if authority.Decisions[rival].Status != core.DecisionProposed {
			t.Fatalf("clock read = %+v, want the pending %s", authority.Decisions, rival)
		}
		written := r.start(r.confirm(rival))
		r.awaitBlockedBy(t, tx.Conn().PgConn().PID(), writing, written)
		r.requireDecision(t, r.cited, core.DecisionConfirmed, "")
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		if err := r.finish(t, written, "confirmation"); err != nil {
			t.Fatal(err)
		}
		r.requireDecision(t, r.cited, core.DecisionSuperseded, rival)
		r.requireDecision(t, rival, core.DecisionConfirmed, "")
		r.requireRecoveries(t, "")
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, rival)
	})
	// A dismissal locks only its own proposal, which the clock's read does not
	// lock, so it commits while the clock still holds that read. The clock
	// decides from what it read and keeps the order stopped, and the
	// dismissal's own notice brings the pass that resumes it.
	t.Run("a dismissal does not wait for the clock and wakes the next pass", func(t *testing.T) {
		r := newDecisionClockRace(t)
		won, left := storetest.ProposeCitedDecision(t, r.st, r.ctx, r.cited), storetest.ProposeCitedDecision(t, r.st, r.ctx, r.cited)
		if err := r.confirm(won)(); err != nil {
			t.Fatal(err)
		}
		tx, authority := readClock(t, r)
		if authority.Decisions[left].Status != core.DecisionProposed || authority.Decisions[r.cited].SupersededBy != won {
			t.Fatalf("clock read = %+v, want %s by %s with %s pending", authority.Decisions, r.cited, won, left)
		}
		notices := r.st.Changes().Subscribe(workspace(r.ctx), changes.Deadline)
		defer notices.Close()
		if err := r.finish(t, r.start(r.dismiss(left)), "dismissal while the clock holds its read"); err != nil {
			t.Fatal(err)
		}
		r.requireDecision(t, left, core.DecisionDismissed, "")
		order, err := r.st.GetWorkOrder(r.ctx, r.order)
		if err != nil {
			t.Fatal(err)
		}
		if held := store.DecideAnsweredAuthorityRecovery(core.Task{ID: r.taskID, State: core.TaskRunning}, order, authority); held.Recover {
			t.Fatalf("the clock's read resumed the order past %s: %+v", left, held)
		}
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, "")
		select {
		case <-notices.C():
		case <-r.ctx.Done():
			t.Fatal("the committed dismissal raised no deadline notice")
		}
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		r.requireRecoveries(t, won)
	})

	// The clock stops after its read, before it records the recovery.
	pausedClock := func(t *testing.T, r *decisionClockRace) (<-chan error, uint32, func()) {
		t.Helper()
		holder, release := r.hold(t, "work_order_recoveries")
		ticked := r.start(r.tick)
		return ticked, r.awaitBlockedBy(t, holder, "INSERT INTO work_order_recoveries", ticked), release
	}
	t.Run("a competing proposal waits for the recovery", func(t *testing.T) {
		r := newDecisionClockRace(t)
		won := storetest.ConfirmCitedDecision(t, r.st, r.ctx, r.cited)
		ticked, clock, release := pausedClock(t, r)
		proposed := r.start(r.propose(r.cited))
		r.awaitBlockedBy(t, clock, writing, proposed)
		release()
		if err := r.finish(t, ticked, "clock"); err != nil {
			t.Fatal(err)
		}
		if err := r.finish(t, proposed, "proposal"); !errors.Is(err, store.ErrDecisionSupersessionConflict) {
			t.Fatalf("proposal against the replaced decision = %v, want the supersession conflict", err)
		}
		r.requireRecoveries(t, won)
	})

	// The read's snapshot is the moment that counts: a replacement further
	// along the chain that commits after it does not change this recovery.
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("a later replacement commits before the read=%t", before), func(t *testing.T) {
			r := newDecisionClockRace(t)
			won := storetest.ConfirmCitedDecision(t, r.st, r.ctx, r.cited)
			later := storetest.ProposeCitedDecision(t, r.st, r.ctx, won)
			want := won
			if before {
				if err := r.confirm(later)(); err != nil {
					t.Fatal(err)
				}
				want = later
			}
			ticked, _, release := pausedClock(t, r)
			if !before {
				if err := r.confirm(later)(); err != nil {
					t.Fatal(err)
				}
			}
			release()
			if err := r.finish(t, ticked, "clock"); err != nil {
				t.Fatal(err)
			}
			r.requireRecoveries(t, want)
		})
	}
}

// setMapFinishedTimes stores the last change time of the named finished tasks
// of one workspace and reads every one back.
func setMapFinishedTimes(t *testing.T, st *Store, ctx context.Context, workspace string, times map[string]time.Time) {
	t.Helper()
	ids, at := make([]string, 0, len(times)), make([]time.Time, 0, len(times))
	for id, value := range times {
		ids, at = append(ids, id), append(at, value)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE tasks SET updated_at=ranked.at FROM unnest($2::text[], $3::timestamptz[]) AS ranked(id, at)
WHERE tasks.workspace_id=$1 AND tasks.id=ranked.id AND tasks.state IN ('merged','closed')`, workspace, ids, at); err != nil {
		t.Fatal(err)
	}
	rows, err := st.pool.Query(ctx, `SELECT id, updated_at FROM tasks WHERE workspace_id=$1 AND id=ANY($2::text[]) AND state IN ('merged','closed')`, workspace, ids)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	stored := 0
	for rows.Next() {
		var id string
		var got time.Time
		if err = rows.Scan(&id, &got); err != nil {
			t.Fatal(err)
		}
		if !got.Equal(times[id]) {
			t.Fatalf("task %s stores time %s, want %s", id, got, times[id])
		}
		stored++
	}
	if err = rows.Err(); err != nil || stored != len(times) {
		t.Fatalf("stored finish times=%d want %d: %v", stored, len(times), err)
	}
}

// WorkspaceEventsForTest returns the bound workspace's events without a task
// whose kind starts with kindPrefix, ascending by time and then ID.
func (s *Store) WorkspaceEventsForTest(ctx context.Context, kindPrefix string) ([]core.Event, error) {
	ws, _ := store.WorkspaceFromContext(ctx)
	rows, err := s.pool.Query(ctx, `SELECT id,kind,actor_id,actor_role,payload_json,at FROM events WHERE workspace_id=$1 AND task_id IS NULL AND starts_with(kind,$2) ORDER BY at,id`, ws, kindPrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.Event
	for rows.Next() {
		var e core.Event
		var role string
		if err := rows.Scan(&e.ID, &e.Kind, &e.ActorID, &role, &e.Payload, &e.At); err != nil {
			return nil, err
		}
		e.ActorRole = core.ActorRole(role)
		result = append(result, e)
	}
	return result, rows.Err()
}

// SelectArchiveRepairForTest runs the start-up repair's read and returns its
// write step, so a shared case can restore a document in between.
func (s *Store) SelectArchiveRepairForTest(ctx context.Context) (func(context.Context) error, error) {
	refs, err := s.archivedDocumentsToRepair(ctx)
	return func(ctx context.Context) error { return s.repairArchivedDocuments(ctx, refs) }, err
}

// HoldDocumentRowForTest locks one document's row in a transaction of its own.
// waiting reads from the server that a locking read of the document's table
// waits for this transaction, so no timing decides that the wait happened.
func (s *Store) HoldDocumentRowForTest(t *testing.T, ctx context.Context, tier, documentID string) (waiting func(done <-chan error), release func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	t.Cleanup(cancel)
	ws, _ := store.WorkspaceFromContext(ctx)
	table := map[string]string{core.DecisionSweepTierRequirement: "requirements", core.DecisionSweepTierSystemDesign: "system_designs"}[tier]
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	t.Cleanup(release)
	var held string
	if err = tx.QueryRow(ctx, `SELECT id FROM `+table+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, documentID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	holder := int64(tx.Conn().PgConn().PID())
	waiting = func(done <-chan error) {
		t.Helper()
		for {
			select {
			case err := <-done:
				t.Fatalf("the call returned (%v) without waiting for the held row", err)
			case <-ctx.Done():
				t.Fatalf("no statement waited for the held row: %v", ctx.Err())
			default:
			}
			var blocked bool
			if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)) AND query LIKE $2)`, holder, "%FROM "+table+" WHERE%FOR UPDATE%").Scan(&blocked); err != nil {
				t.Fatalf("read the waiting statements: %v", err)
			}
			if blocked {
				return
			}
		}
	}
	return waiting, release
}
