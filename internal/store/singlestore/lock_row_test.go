package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// lockConnector records each statement and answers a conveyor_locks locking
// read with a row only once the row exists. rowExists starts as the test sets
// it, and an INSERT IGNORE creates the row. lockKeys holds the key argument of
// each conveyor_locks read, in order. answer, when set, gives the rows of
// every other statement. queryFailure, when set, fails the first statement it
// matches.
type lockConnector struct {
	mu           sync.Mutex
	rowExists    bool
	statements   []string
	lockKeys     []string
	answer       func(query string) [][]driver.Value
	queryFailure error
	// failWith, when set, fails every statement that holds failOn.
	failOn   string
	failWith error
}

func TestVerificationWorkspaceLocked(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want bool
	}{
		{store.VerificationPrepareOperation, true},
		{store.VerificationObserveOperation, true},
		{store.VerificationReconcileOperation, false},
		{store.VerificationSeal, false},
	} {
		if got := verificationWorkspaceLocked(tc.kind); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.kind, got, tc.want)
		}
	}
}

func (c *lockConnector) record(query string, args []driver.NamedValue) ([][]driver.Value, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statements = append(c.statements, query)
	if c.queryFailure != nil {
		err := c.queryFailure
		c.queryFailure = nil
		return nil, err
	}
	if c.failWith != nil && strings.Contains(query, c.failOn) {
		return nil, c.failWith
	}
	switch {
	case strings.HasPrefix(query, "INSERT IGNORE INTO conveyor_locks"):
		c.rowExists = true
	case strings.Contains(query, "FROM conveyor_locks"):
		c.lockKeys = append(c.lockKeys, args[0].Value.(string))
		if c.rowExists {
			return [][]driver.Value{{"holder"}}, nil
		}
	case c.answer != nil:
		return c.answer(query), nil
	}
	return nil, nil
}

func (c *lockConnector) Connect(context.Context) (driver.Conn, error) { return lockConn{c}, nil }
func (c *lockConnector) Driver() driver.Driver                        { return scriptedDriver{} }

type lockConn struct{ c *lockConnector }

func (lockConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("unused") }
func (lockConn) Close() error                             { return nil }
func (lockConn) Begin() (driver.Tx, error)                { return lockTx{}, nil }
func (lockConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (l lockConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := l.c.record(query, args)
	if err != nil {
		return nil, err
	}
	return &lockRows{rows: rows}, nil
}
func (l lockConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if _, err := l.c.record(query, args); err != nil {
		return nil, err
	}
	return scriptedResult{}, nil
}

type lockTx struct{}

func (lockTx) Commit() error   { return nil }
func (lockTx) Rollback() error { return nil }

// lockRows returns rows of any width.
type lockRows struct{ rows [][]driver.Value }

func (r *lockRows) Columns() []string {
	if len(r.rows) == 0 {
		return []string{"value"}
	}
	return make([]string, len(r.rows[0]))
}
func (*lockRows) Close() error { return nil }
func (r *lockRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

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
	return &Store{db: db, log: memlog.New()}, c, tx
}

// lockNames turns each hashed lock key back into the first of names that
// hashes to it, so a failure prints readable keys.
func lockNames(keys []string, names ...string) []string {
	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = key
		for _, name := range names {
			if lockRowKey(name) == key {
				out[i] = name
				break
			}
		}
	}
	return out
}

// jsonColumns are the JSON columns of taskColumns and workOrderColumns.
var jsonColumns = map[string]bool{"setup_contract": true, "required_harness_config": true, "checkpoint": true, "rate_limit": true, "served_requirement_snapshot": true, "governance_snapshot": true}

// columnRow is one row for a read of the select list columns, such as
// taskColumns. A column named in values takes that value. Otherwise
// created_at and updated_at hold a fixed time, every other timestamp and every
// JSON column is NULL, and the rest hold "0", which scans into a string, a
// number, or a bool.
func columnRow(columns string, values map[string]driver.Value) []driver.Value {
	var row []driver.Value
	depth, start := 0, 0
	for i := 0; i <= len(columns); i++ {
		if i < len(columns) {
			switch columns[i] {
			case '(':
				depth++
			case ')':
				depth--
			}
			if columns[i] != ',' || depth > 0 {
				continue
			}
		}
		fields := strings.Fields(columns[start:i])
		name := fields[len(fields)-1]
		start = i + 1
		value, ok := values[name]
		switch {
		case ok:
		case name == "created_at" || name == "updated_at":
			value = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		case strings.HasSuffix(name, "_at") || strings.HasSuffix(name, "_deadline") || jsonColumns[name]:
			value = nil
		default:
			value = "0"
		}
		row = append(row, value)
	}
	return row
}

// verificationRows answers the reads of verificationCommandScopeTx for task t1
// and its verify order wo1, claimed by attempt-1 under a lease that has lapsed.
func verificationRows(query string) [][]driver.Value {
	switch {
	case strings.HasPrefix(query, "SELECT id FROM tasks WHERE"):
		return [][]driver.Value{{"t1"}}
	case strings.HasPrefix(query, "SELECT "+taskColumns+" FROM tasks WHERE"):
		return [][]driver.Value{columnRow(taskColumns, map[string]driver.Value{"id": "t1", "workspace_id": "demo", "COALESCE(assignee_companion_id,'')": ""})}
	case strings.HasPrefix(query, "SELECT "+workOrderColumns+" FROM work_orders WHERE"):
		return [][]driver.Value{columnRow(workOrderColumns, map[string]driver.Value{"id": "wo1", "task_id": "t1", "stage": "verify", "state": "claimed", "attempt_id": "attempt-1"})}
	}
	return nil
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

// TestVerificationScopeLocksWorkspaceOnlyForRegistration holds the
// verification lock scope: every command takes its task's command lock, only a
// registration also takes the workspace verification lock, and each lock is
// taken before the task row.
func TestVerificationScopeLocksWorkspaceOnlyForRegistration(t *testing.T) {
	access := store.VerificationAccess{TaskID: "t1", UserID: "u1"}
	for _, tc := range []struct {
		name  string
		scope func(*Store, context.Context, *sql.Tx) error
		locks []string
	}{
		{"command", func(s *Store, ctx context.Context, tx *sql.Tx) error {
			_, err := s.verificationScopeTx(ctx, tx, access, true)
			return err
		}, []string{"task-operation:demo:t1"}},
		{"registration", func(s *Store, ctx context.Context, tx *sql.Tx) error {
			_, err := s.verificationCommandScopeTx(ctx, tx, access, true, true, false)
			return err
		}, []string{"task-operation:demo:t1", "verification:demo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, tx := lockStore(t, true)
			c.answer = verificationRows
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			if err := tc.scope(s, ctx, tx); err != nil {
				t.Fatalf("scope: %v", err)
			}
			if got := lockNames(c.lockKeys, "task-operation:demo:t1", "verification:demo"); !reflect.DeepEqual(got, tc.locks) {
				t.Fatalf("locks = %v, want %v", got, tc.locks)
			}
			if len(c.statements) != len(tc.locks)+1 || !strings.HasPrefix(c.statements[len(tc.locks)], "SELECT id FROM tasks WHERE") {
				t.Fatalf("statements = %v, want the locks and then the task row", c.statements)
			}
		})
	}
}

// TestVerificationScopeReconcileChecksClaimLoss holds that the reconcile flag
// selects the claim-loss check: the verification reconciler passes it for a
// verify order whose lease lapsed, and the ordinary claim check refuses the
// same reconciler.
func TestVerificationScopeReconcileChecksClaimLoss(t *testing.T) {
	access := store.VerificationAccess{TaskID: "t1", WorkOrderID: "wo1", WorkOrderAttemptID: "attempt-1"}
	for _, tc := range []struct {
		name      string
		reconcile bool
		want      error
	}{
		{"claim-loss check", true, nil},
		{"ordinary check", false, store.ErrVerificationAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, tx := lockStore(t, true)
			c.answer = verificationRows
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("verification-reconciler")), "demo")
			order, err := s.verificationScopeTx(ctx, tx, access, true, tc.reconcile)
			if !errors.Is(err, tc.want) {
				t.Fatalf("scope error = %v, want %v", err, tc.want)
			}
			if err == nil && order.ID != "wo1" {
				t.Fatalf("order = %q, want wo1", order.ID)
			}
		})
	}
}

// TestApplyVerificationScopesEachKind holds the scope ApplyVerification gives
// each command kind: only operation.prepare takes the workspace verification
// lock, and only attempt.reconcile_claim_loss passes the verification
// reconciler through the claim-loss check on an order whose lease lapsed. A
// command that passes its claim check goes on to read its task's verification
// attempts; a refused command stops before them.
func TestApplyVerificationScopesEachKind(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		locks  []string
		passes bool
	}{
		{store.VerificationWriteEvidence, []string{"task-operation:demo:t1"}, false},
		{store.VerificationPrepareOperation, []string{"task-operation:demo:t1", "verification:demo"}, false},
		{store.VerificationReconcileClaimLoss, []string{"task-operation:demo:t1"}, true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s, c, _ := lockStore(t, true)
			c.answer = verificationRows
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("verification-reconciler")), "demo")
			_, err := s.ApplyVerification(ctx, store.VerificationCommand{Kind: tc.kind, Access: store.VerificationAccess{TaskID: "t1", WorkOrderID: "wo1", WorkOrderAttemptID: "attempt-1"}})
			if err == nil {
				t.Fatal("ApplyVerification succeeded without verification records")
			}
			if got := lockNames(c.lockKeys, "task-operation:demo:t1", "verification:demo"); !reflect.DeepEqual(got, tc.locks) {
				t.Fatalf("locks = %v, want %v", got, tc.locks)
			}
			passed := false
			for _, q := range c.statements {
				passed = passed || strings.Contains(q, "FROM verification_attempts")
			}
			if passed != tc.passes {
				t.Fatalf("passed the claim check = %v, want %v (error %v)", passed, tc.passes, err)
			}
		})
	}
}

// TestReconcileQueuedTasksRechecksUnderLock holds that a drifted task is
// checked again under the workspace reconcile lock before it is enqueued: a
// task still queued without a job gets one job, and a task that stopped being
// a candidate or got a job after the unlocked pass is left alone.
func TestReconcileQueuedTasksRechecksUnderLock(t *testing.T) {
	kind := queue.DispatchTaskArgs{}.Kind()
	candidate := [][]driver.Value{{"a", "implement"}}
	for _, tc := range []struct {
		name     string
		locked   [][]driver.Value // rows of the locked re-read
		jobFirst bool             // another writer enqueues a's job before the locked job read
		want     int              // tasks the pass enqueued
		jobs     int              // events on a's job stream afterwards
	}{
		{"still drifted", candidate, false, 1, 1},
		{"no longer a candidate", nil, false, 0, 0},
		{"job enqueued meanwhile", candidate, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, _ := lockStore(t, true)
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			c.answer = func(query string) [][]driver.Value {
				if !strings.HasPrefix(query, "SELECT t.id,t.next_stage FROM tasks t") {
					return nil
				}
				if !strings.Contains(query, "t.id IN") {
					return candidate
				}
				if tc.jobFirst {
					if _, err := logqueue.Enqueue(ctx, s.log, "demo", kind, "a", queue.DispatchTaskArgs{WorkspaceID: "demo", TaskID: "a"}, queue.DispatchTaskMaxAttempts, time.Now()); err != nil {
						t.Errorf("enqueue a: %v", err)
					}
				}
				return tc.locked
			}
			n, err := s.ReconcileQueuedTasks(ctx)
			if err != nil {
				t.Fatalf("ReconcileQueuedTasks: %v", err)
			}
			if n != tc.want {
				t.Fatalf("enqueued %d, want %d", n, tc.want)
			}
			events, err := s.log.Read(ctx, "demo", logqueue.StreamFor(kind, "a"), 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != tc.jobs {
				t.Fatalf("job stream holds %d events, want %d", len(events), tc.jobs)
			}
			if got := lockNames(c.lockKeys, "queue-reconcile:demo"); !reflect.DeepEqual(got, []string{"queue-reconcile:demo"}) {
				t.Fatalf("locks = %v, want the workspace reconcile lock", got)
			}
			lock, reread := -1, -1
			for i, q := range c.statements {
				if strings.Contains(q, "FROM conveyor_locks") {
					lock = i
				}
				if strings.Contains(q, "t.id IN") {
					reread = i
				}
			}
			if reread < lock {
				t.Fatalf("statements = %v, want the reconcile lock before the re-read", c.statements)
			}
		})
	}
}
