package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// lockConnector records each statement and answers a conveyor_locks locking
// read with a row only once the row exists. rowExists starts as the test sets
// it, and an INSERT IGNORE creates the row. queryFailure, when set, fails the
// first statement it matches.
type lockConnector struct {
	mu           sync.Mutex
	rowExists    bool
	statements   []string
	queryFailure error
}

func (c *lockConnector) record(query string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statements = append(c.statements, query)
	if c.queryFailure != nil {
		err := c.queryFailure
		c.queryFailure = nil
		return false, err
	}
	if strings.HasPrefix(query, "INSERT IGNORE INTO conveyor_locks") {
		c.rowExists = true
	}
	return c.rowExists && strings.Contains(query, "FROM conveyor_locks"), nil
}

func (c *lockConnector) Connect(context.Context) (driver.Conn, error) { return lockConn{c}, nil }
func (c *lockConnector) Driver() driver.Driver                        { return scriptedDriver{} }

type lockConn struct{ c *lockConnector }

func (lockConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("unused") }
func (lockConn) Close() error                             { return nil }
func (lockConn) Begin() (driver.Tx, error)                { return lockTx{}, nil }
func (lockConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (l lockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	row, err := l.c.record(query)
	if err != nil {
		return nil, err
	}
	rows := &scriptedRows{value: "holder"}
	if row {
		rows.pending = 1
	}
	return rows, nil
}
func (l lockConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if _, err := l.c.record(query); err != nil {
		return nil, err
	}
	return scriptedResult{}, nil
}

type lockTx struct{}

func (lockTx) Commit() error   { return nil }
func (lockTx) Rollback() error { return nil }

func lockStore(t *testing.T, rowExists bool) (*Store, *lockConnector, *sql.Tx) {
	t.Helper()
	c := &lockConnector{rowExists: rowExists}
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return &Store{db: db}, c, tx
}

// statementKinds reduces each recorded statement to the lock step it is.
func statementKinds(statements []string) []string {
	kinds := make([]string, 0, len(statements))
	for _, s := range statements {
		switch {
		case strings.Contains(s, "FROM conveyor_locks") && strings.HasSuffix(s, "FOR UPDATE"):
			kinds = append(kinds, "select-for-update")
		case strings.HasPrefix(s, "INSERT IGNORE INTO conveyor_locks"):
			kinds = append(kinds, "insert-ignore")
		default:
			kinds = append(kinds, "other:"+s)
		}
	}
	return kinds
}

// TestLockRowWritesOnlyForMissingRow holds the lock order of lockKey and
// claimKey: an existing row is locked by the locking read alone; a missing row
// is created with INSERT IGNORE and then locked by a second locking read.
func TestLockRowWritesOnlyForMissingRow(t *testing.T) {
	existing := []string{"select-for-update"}
	missing := []string{"select-for-update", "insert-ignore", "select-for-update"}
	for _, tc := range []struct {
		name      string
		rowExists bool
		want      []string
		take      func(context.Context, *sql.Tx) error
	}{
		{"lockKey existing", true, existing, func(ctx context.Context, tx *sql.Tx) error { return lockKey(ctx, tx, "k") }},
		{"lockKey missing", false, missing, func(ctx context.Context, tx *sql.Tx) error { return lockKey(ctx, tx, "k") }},
		{"claimKey existing", true, existing, func(ctx context.Context, tx *sql.Tx) error { _, err := claimKey(ctx, tx, "k"); return err }},
		{"claimKey missing", false, missing, func(ctx context.Context, tx *sql.Tx) error { _, err := claimKey(ctx, tx, "k"); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c, tx := lockStore(t, tc.rowExists)
			if err := tc.take(t.Context(), tx); err != nil {
				t.Fatalf("take lock: %v", err)
			}
			if got := statementKinds(c.statements); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("statements = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLockRowStopsOnReadFailure holds that a failed locking read is returned,
// not treated as a missing row that INSERT IGNORE would paper over.
func TestLockRowStopsOnReadFailure(t *testing.T) {
	_, c, tx := lockStore(t, false)
	failure := errors.New("read failed")
	c.queryFailure = failure
	if err := lockKey(t.Context(), tx, "k"); !errors.Is(err, failure) {
		t.Fatalf("lockKey error = %v, want %v", err, failure)
	}
	if got := statementKinds(c.statements); !reflect.DeepEqual(got, []string{"select-for-update"}) {
		t.Fatalf("statements = %v, want one locking read", got)
	}
}

// TestReconcileQueuedTasksSkipsLockWithoutCandidates holds that a pass with no
// drifted candidate never takes the workspace reconcile lock.
func TestReconcileQueuedTasksSkipsLockWithoutCandidates(t *testing.T) {
	s, c, _ := lockStore(t, true)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	n, err := s.ReconcileQueuedTasks(ctx)
	if err != nil {
		t.Fatalf("ReconcileQueuedTasks: %v", err)
	}
	if n != 0 {
		t.Fatalf("enqueued %d, want 0", n)
	}
	for _, statement := range c.statements {
		if strings.Contains(statement, "conveyor_locks") {
			t.Fatalf("pass without candidates touched the lock table: %s", statement)
		}
	}
}

// TestReconcileQueuedCandidatesLimitsToIDs holds that the locked re-read only
// reads the drifted tasks the unlocked pass found.
func TestReconcileQueuedCandidatesLimitsToIDs(t *testing.T) {
	for _, tc := range []struct {
		ids  []string
		want string
	}{
		{nil, ""},
		{[]string{"a", "b"}, " AND t.id IN (?,?)"},
	} {
		_, c, tx := lockStore(t, true)
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
		if _, err := reconcileQueuedCandidatesTx(ctx, tx, "demo", tc.ids); err != nil {
			t.Fatalf("candidates: %v", err)
		}
		if len(c.statements) != 1 {
			t.Fatalf("statements = %v, want one candidate read", c.statements)
		}
		q := c.statements[0]
		if tc.want == "" && strings.Contains(q, "t.id IN") || tc.want != "" && !strings.Contains(q, tc.want+" ORDER BY") {
			t.Fatalf("ids %v: query %q, want filter %q", tc.ids, q, tc.want)
		}
	}
}
