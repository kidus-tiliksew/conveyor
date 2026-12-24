package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// errPlanActAtomic is the injected fault. It is no driver error, so the store
// neither translates nor retries it.
var errPlanActAtomic = errors.New("injected plan act fault")

// planActAtomicConnector opens connections that fail one matching statement:
// the first insert, while the fault is armed, of an event of kind on taskID.
// SingleStore has no triggers, so the fault sits in the driver. After the
// insert it reads the act's rows on the same connection, and so inside the
// act's transaction. The tests of this package run serially, so the counters
// need no lock.
type planActAtomicConnector struct {
	driver.Connector
	workspace, taskID, kind string
	cancelled               []string
	planState               string
	moved                   bool
	armed                   bool
	runs                    int
	problem                 string
}

func (c *planActAtomicConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	metered, ok := conn.(*meteredConn)
	if !ok {
		conn.Close()
		return nil, fmt.Errorf("connection is %T, want *meteredConn", conn)
	}
	return &planActAtomicConn{meteredConn: metered, fault: c}, nil
}

// check runs after a statement that succeeded and returns the injected fault
// when the statement is the one to fail.
func (c *planActAtomicConnector) check(ctx context.Context, conn *meteredConn, query string, args []driver.NamedValue) error {
	holds := func(want string) bool {
		return slices.ContainsFunc(args, func(arg driver.NamedValue) bool { return arg.Value == want })
	}
	if !c.armed || !strings.HasPrefix(query, "INSERT") || !strings.Contains(query, "events_columnstore") || !holds(c.workspace) || !holds(c.taskID) || !holds(c.kind) {
		return nil
	}
	c.armed = false
	c.runs++
	// The IDs come from the test and hold no quote.
	cancelled, err := planActAtomicStrings(ctx, conn, `SELECT id FROM work_orders WHERE workspace_id='`+c.workspace+`' AND task_id='`+c.taskID+`' AND stage<>'risk' AND state='cancelled' ORDER BY id`)
	if err != nil {
		return err
	}
	plan, err := planActAtomicStrings(ctx, conn, `SELECT plan_state FROM tasks WHERE workspace_id='`+c.workspace+`' AND id='`+c.taskID+`'`)
	if err != nil {
		return err
	}
	if !slices.Equal(cancelled, c.cancelled) || len(plan) != 1 || (plan[0] == c.planState) != c.moved {
		c.problem = fmt.Sprintf("the fault read the cancelled orders %v and the plan state %v", cancelled, plan)
	}
	return errPlanActAtomic
}

// planActAtomicStrings reads the one column of a query that takes no argument.
func planActAtomicStrings(ctx context.Context, conn *meteredConn, query string) (out []string, err error) {
	rows, err := conn.QueryContext(ctx, query, nil)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	value := make([]driver.Value, 1)
	for {
		if err := rows.Next(value); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		if text, ok := value[0].([]byte); ok {
			out = append(out, string(text))
		} else {
			out = append(out, fmt.Sprint(value[0]))
		}
	}
}

type planActAtomicConn struct {
	*meteredConn
	fault *planActAtomicConnector
}

// ExecContext passes driver.ErrSkip on, after which database/sql prepares the
// statement and runs it through planActAtomicStmt.
func (c *planActAtomicConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.meteredConn.ExecContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if err := c.fault.check(ctx, c.meteredConn, query, args); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *planActAtomicConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.meteredConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	metered, ok := stmt.(*meteredStmt)
	if !ok {
		stmt.Close()
		return nil, fmt.Errorf("statement is %T, want *meteredStmt", stmt)
	}
	return &planActAtomicStmt{meteredStmt: metered, conn: c, query: query}, nil
}

type planActAtomicStmt struct {
	*meteredStmt
	conn  *planActAtomicConn
	query string
}

func (s *planActAtomicStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	result, err := s.meteredStmt.ExecContext(ctx, args)
	if err != nil {
		return nil, err
	}
	if err := s.conn.fault.check(ctx, s.conn.meteredConn, s.query, args); err != nil {
		return nil, err
	}
	return result, nil
}

// planActAtomicFault returns a store with a private pool whose driver fails
// one plan act. It publishes on the fixture store's hub, so a subscriber of
// the fixture would see a notice of the failed act.
func planActAtomicFault(t *testing.T, ctx context.Context, st *Store, workspace string, request storetest.PlanActAtomicFaultRequest) storetest.PlanActAtomicFault {
	t.Helper()
	base, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	fault := &planActAtomicConnector{Connector: newMeteredConnector(base, time.Now), workspace: workspace, taskID: request.TaskID,
		kind: "work_order.cancelled", cancelled: request.Selected[:1], planState: string(request.To), armed: true}
	if request.Step == storetest.PlanActAtomicLifecycle {
		fault.kind, fault.cancelled, fault.moved = "task.plan_state_changed", request.Selected, true
	}
	pool := sql.OpenDB(fault)
	t.Cleanup(func() { _ = pool.Close() })
	faulted := &Store{db: pool, log: logqueue.Notify(s2log.New(pool), st.changes), changes: st.changes, hotReadLayout: st.hotReadLayout}
	return storetest.PlanActAtomicFault{Backend: faulted, Context: ctx, Err: errPlanActAtomic, RequireRan: func(t *testing.T) {
		t.Helper()
		if fault.runs != 1 || fault.problem != "" {
			t.Fatalf("the injected fault ran %d times, want 1; %s", fault.runs, fault.problem)
		}
	}, Remove: func(t *testing.T) {
		t.Helper()
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
	}}
}

// planActAtomicRows reads whole rows, every column included, with a NULL
// shown as such and each time in UTC.
func planActAtomicRows(t *testing.T, ctx context.Context, st *Store, workspace, taskID string) []storetest.PlanActAtomicRow {
	t.Helper()
	type read struct{ table, key, where string }
	args := []any{workspace, taskID}
	reads := []read{
		{"tasks", "id", "id=?"}, {"task_specs", "version", "task_id=?"}, {"work_orders", "id", "task_id=?"}, {"events_columnstore", "id", "task_id=?"},
		{"jobs", "id", "task_id=?"}, {"risk_orders", "work_order_id", "task_id=?"}, {"task_risk_ratings", "seq", "task_id=?"}, {"task_setup_changes", "request_id", "task_id=?"},
	}
	if taskID == "" {
		args = args[:1]
		reads = []read{{"links", "src_type,src_id,dst_type,dst_id,kind", ""}, {"events_columnstore", "id", "task_id IS NULL"}}
	}
	var out []storetest.PlanActAtomicRow
	for _, read := range reads {
		where := "workspace_id=?"
		if read.where != "" {
			where += " AND " + read.where
		}
		out = append(out, planActAtomicTable(t, ctx, st, read.table, "SELECT * FROM "+read.table+" WHERE "+where+" ORDER BY "+read.key, args)...)
	}
	return out
}

func planActAtomicTable(t *testing.T, ctx context.Context, st *Store, table, query string, args []any) []storetest.PlanActAtomicRow {
	t.Helper()
	rows, err := st.db.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	// The suite reads the event table under one name on every backend.
	row := storetest.PlanActAtomicRow{Table: strings.TrimSuffix(table, "_columnstore")}
	var out []storetest.PlanActAtomicRow
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		var record strings.Builder
		for i, value := range values {
			switch value := value.(type) {
			case nil:
				fmt.Fprintf(&record, "%s=NULL ", columns[i])
			case []byte:
				fmt.Fprintf(&record, "%s=%s ", columns[i], value)
			case time.Time:
				fmt.Fprintf(&record, "%s=%s ", columns[i], value.UTC().Format(time.RFC3339Nano))
			default:
				fmt.Fprintf(&record, "%s=%v ", columns[i], value)
			}
		}
		row.Key, row.Record = fmt.Sprint(len(out)+1), record.String()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// seedPlanActAtomicReplay stores one replay record as the act itself would.
func seedPlanActAtomicReplay(t *testing.T, ctx context.Context, st *Store, workspace string, replay storetest.PlanActAtomicReplay) {
	t.Helper()
	var taskID, requestID string
	var identity, result json.RawMessage
	if replay.Attach != nil {
		taskID, requestID = replay.Attach.TaskID, replay.Attach.RequestID
		identity, result = core.JSONPayload(store.AttachPlanIdentity(*replay.Attach)), core.JSONPayload(replay.AttachResult)
	} else {
		taskID, requestID = replay.Policy.TaskID, replay.Policy.RequestID
		identity, result = core.JSONPayload(store.SetupChangeIdentity(*replay.Policy)), core.JSONPayload(replay.PolicyResult)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO task_setup_changes(workspace_id,request_id,task_id,request_json,result_json,actor_id,created_at) VALUES(?,?,?,?,?,?,?)`,
		workspace, requestID, taskID, identity, result, store.ActorFromContext(ctx).ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}
