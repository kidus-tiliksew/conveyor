package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// These tests inject a query, scan, or row-iteration failure into each read
// that the Companion claim and renewal add to this backend, through a fake
// database/sql connector. Each case checks that the injected error reaches
// the caller, that no eligibility result comes back, and that no read or
// write follows the failed read (the approved plan's error-injection done
// criterion; component-companions invariants 2 and 3).

var (
	errCompanionQueryFault = errors.New("injected query failure")
	errCompanionIterFault  = errors.New("injected iteration failure")
)

type companionFaultKind int

const (
	companionNoFault companionFaultKind = iota
	companionQueryFault
	// companionScanFault answers the read with a row one column short, so
	// database/sql's own Scan fails.
	companionScanFault
	companionIterFault
)

func (k companionFaultKind) String() string {
	return [...]string{"none", "query", "scan", "iteration"}[k]
}

// companionFaultConnector answers each statement from a fixed script and
// fails the first statement that contains match with kind.
type companionFaultConnector struct {
	mu         sync.Mutex
	match      string
	kind       companionFaultKind
	statements []string
}

func (c *companionFaultConnector) fault(query string) companionFaultKind {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statements = append(c.statements, query)
	if c.kind != companionNoFault && c.match != "" && strings.Contains(query, c.match) {
		return c.kind
	}
	return companionNoFault
}

func (c *companionFaultConnector) Connect(context.Context) (driver.Conn, error) {
	return companionFaultConn{c}, nil
}
func (c *companionFaultConnector) Driver() driver.Driver { return scriptedDriver{} }

// writes lists the statements that change a row, leaving out the insert
// that creates the Companion workspace lock row before it is locked.
func (c *companionFaultConnector) writes() []string {
	var out []string
	for _, statement := range c.statements {
		head := strings.ToUpper(strings.TrimSpace(statement))
		if strings.HasPrefix(head, "INSERT IGNORE INTO COMPANION_WORKSPACE_STATE") {
			continue
		}
		if strings.HasPrefix(head, "UPDATE") || strings.HasPrefix(head, "INSERT") || strings.HasPrefix(head, "DELETE") {
			out = append(out, statement)
		}
	}
	return out
}

func (c *companionFaultConnector) index(match string) int {
	for i, statement := range c.statements {
		if strings.Contains(statement, match) {
			return i
		}
	}
	return -1
}

type companionFaultConn struct{ c *companionFaultConnector }

func (companionFaultConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("unused") }
func (companionFaultConn) Close() error                             { return nil }
func (companionFaultConn) Begin() (driver.Tx, error)                { return lockTx{}, nil }
func (companionFaultConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (f companionFaultConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if f.c.fault(query) == companionQueryFault {
		return nil, errCompanionQueryFault
	}
	return scriptedResult{}, nil
}

func (f companionFaultConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	kind := f.c.fault(query)
	if kind == companionQueryFault {
		return nil, errCompanionQueryFault
	}
	rows := companionScriptRows(query)
	if kind == companionScanFault {
		for i := range rows {
			rows[i] = rows[i][:len(rows[i])-1]
		}
	}
	return &companionFaultRows{rows: rows, kind: kind}, nil
}

type companionFaultRows struct {
	rows [][]driver.Value
	kind companionFaultKind
}

func (r *companionFaultRows) Columns() []string {
	if len(r.rows) == 0 {
		return []string{"value"}
	}
	return make([]string, len(r.rows[0]))
}
func (*companionFaultRows) Close() error { return nil }
func (r *companionFaultRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		if r.kind == companionIterFault {
			// The iteration fails after the rows already delivered.
			return errCompanionIterFault
		}
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

const (
	companionFaultWorkspace = "alpha"
	companionFaultID        = "cmp-1"
	companionFaultOwner     = "usr-owner"
	companionFaultTask      = "task-1"
)

var companionFaultTime = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

// companionScriptRows answers a read with rows that admit the claim: the
// Companion lock row, an unassigned task, a live connection that holds
// claim_work for the implement stage, its handle, and an active operator.
func companionScriptRows(query string) [][]driver.Value {
	switch {
	case strings.Contains(query, "FROM companion_workspace_state"):
		return [][]driver.Value{{int64(0)}}
	case strings.Contains(query, "SELECT COALESCE(assignee_user_id"):
		// A renewal reads the assignee columns alone; both are empty here.
		return [][]driver.Value{{"", ""}}
	case strings.Contains(query, "FROM tasks"):
		row := make([]driver.Value, companionColumnCount(taskColumns))
		for i := range row {
			row[i] = "0"
		}
		row[0], row[1], row[14], row[30], row[31], row[36] = companionFaultTask, companionFaultWorkspace, []byte{}, companionFaultTime, "", nil
		// Column 40 is the Companion assignee: an explicit empty ID
		// keeps the scripted task unassigned.
		row[40] = ""
		return [][]driver.Value{row}
	case strings.Contains(query, "FROM companion_connections"):
		return [][]driver.Value{{
			companionFaultWorkspace, companionFaultID, "Companion", companionFaultOwner, []byte("salt"), []byte("hash"), []byte{},
			nil, []byte(`["claim_work"]`), []byte(`["implement"]`), []byte(`[]`), nil, nil,
			nil, nil, nil, companionFaultTime, companionFaultTime,
		}}
	case strings.Contains(query, "companion_active_handles"):
		return [][]driver.Value{{companionFaultID, "agent-a"}}
	case strings.Contains(query, "FROM users WHERE"), strings.Contains(query, "FROM workspace_role_bindings WHERE"):
		return [][]driver.Value{{companionFaultOwner}}
	case strings.Contains(query, "FROM users u"):
		return [][]driver.Value{{"active", string(core.WorkspaceRoleOperator)}}
	}
	return nil
}

// companionColumnCount counts the columns of a select list, so a comma
// inside COALESCE(...) does not count.
func companionColumnCount(columns string) int {
	count, depth := 1, 0
	for _, r := range columns {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				count++
			}
		}
	}
	return count
}

func companionFaultTx(t *testing.T, c *companionFaultConnector) (context.Context, *sql.Tx) {
	t.Helper()
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	ctx := store.WithWorkspace(t.Context(), companionFaultWorkspace)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return ctx, tx
}

type companionFaultCase struct {
	read  string
	match string
	kind  companionFaultKind
}

func (c companionFaultCase) name() string { return c.read + "/" + c.kind.String() }

// The reads companionClaimCheckTx makes, in order, with every failure each
// one can meet. The lock row insert goes through Exec, which returns no
// rows, so it has only a query failure.
var companionCheckFaults = []companionFaultCase{
	{read: "workspace lock insert", match: "INSERT IGNORE INTO companion_workspace_state", kind: companionQueryFault},
	{read: "workspace lock", match: "FROM companion_workspace_state", kind: companionQueryFault},
	{read: "workspace lock", match: "FROM companion_workspace_state", kind: companionScanFault},
	{read: "connection", match: "FROM companion_connections", kind: companionQueryFault},
	{read: "connection", match: "FROM companion_connections", kind: companionScanFault},
	{read: "handles", match: "companion_active_handles", kind: companionQueryFault},
	{read: "handles", match: "companion_active_handles", kind: companionScanFault},
	{read: "handles", match: "companion_active_handles", kind: companionIterFault},
	{read: "owner user lock", match: "FROM users WHERE", kind: companionQueryFault},
	{read: "owner user lock", match: "FROM users WHERE", kind: companionScanFault},
	{read: "owner binding lock", match: "FROM workspace_role_bindings WHERE", kind: companionQueryFault},
	{read: "owner binding lock", match: "FROM workspace_role_bindings WHERE", kind: companionScanFault},
	{read: "owner", match: "FROM users u", kind: companionQueryFault},
	{read: "owner", match: "FROM users u", kind: companionScanFault},
}

// requireCompanionFault checks the three outcomes of one injected failure:
// the error is the injected one (not a refusal), the failed read is the last
// statement, and no write was issued.
func requireCompanionFault(t *testing.T, tc companionFaultCase, c *companionFaultConnector, err error) {
	t.Helper()
	switch tc.kind {
	case companionQueryFault:
		if !errors.Is(err, errCompanionQueryFault) {
			t.Fatalf("error = %v, want the injected query failure", err)
		}
	case companionIterFault:
		if !errors.Is(err, errCompanionIterFault) {
			t.Fatalf("error = %v, want the injected iteration failure", err)
		}
	case companionScanFault:
		if err == nil || !strings.Contains(err.Error(), "destination arguments in Scan") {
			t.Fatalf("error = %v, want database/sql's scan failure", err)
		}
	}
	if errors.Is(err, store.ErrCompanionClaimRefused) {
		t.Fatalf("an injected failure became a claim refusal: %v", err)
	}
	failed := c.index(tc.match)
	if failed < 0 || failed != len(c.statements)-1 {
		t.Fatalf("statements after the failed %s read: %q", tc.read, c.statements)
	}
	if writes := c.writes(); len(writes) > 0 {
		t.Fatalf("writes after a failed read: %q", writes)
	}
}

func TestCompanionClaimCheckTxFaults(t *testing.T) {
	subject := store.CompanionClaimSubject{WorkspaceID: companionFaultWorkspace, CompanionID: companionFaultID, OwnerUserID: companionFaultOwner, AgentHandle: "agent-a", Stage: core.StageImplement}
	for _, tc := range companionCheckFaults {
		t.Run(tc.name(), func(t *testing.T) {
			c := &companionFaultConnector{match: tc.match, kind: tc.kind}
			ctx, tx := companionFaultTx(t, c)
			requireCompanionFault(t, tc, c, companionClaimCheckTx(ctx, tx, subject))
		})
	}
	c := &companionFaultConnector{}
	ctx, tx := companionFaultTx(t, c)
	if err := companionClaimCheckTx(ctx, tx, subject); err != nil {
		t.Fatalf("check without a fault = %v after %q", err, c.statements)
	}
	// The claim path reaches the same check through claimOwnerTx.
	claim := core.WorkOrderClaim{CompanionID: companionFaultID, OwnerUserID: companionFaultOwner, AgentHandle: "agent-a"}
	for _, tc := range companionCheckFaults {
		t.Run("claim/"+tc.name(), func(t *testing.T) {
			c := &companionFaultConnector{match: tc.match, kind: tc.kind}
			ctx, tx := companionFaultTx(t, c)
			err := (&Store{}).claimOwnerTx(ctx, tx, &claim, core.Task{ID: companionFaultTask}, core.WorkOrder{TaskID: companionFaultTask, Stage: core.StageImplement})
			requireCompanionFault(t, tc, c, err)
		})
	}
}

func TestCompanionRenewalCheckTxFaults(t *testing.T) {
	order := core.WorkOrder{ID: "order-1", TaskID: companionFaultTask, Stage: core.StageImplement, State: core.WorkOrderClaimed, CompanionID: companionFaultID, OwnerUserID: companionFaultOwner, AgentHandle: "agent-a"}
	cases := append([]companionFaultCase{
		{read: "task", match: "FROM tasks", kind: companionQueryFault},
		{read: "task", match: "FROM tasks", kind: companionScanFault},
	}, companionCheckFaults...)
	for _, tc := range cases {
		t.Run(tc.name(), func(t *testing.T) {
			c := &companionFaultConnector{match: tc.match, kind: tc.kind}
			ctx, tx := companionFaultTx(t, c)
			requireCompanionFault(t, tc, c, companionRenewalCheckTx(ctx, tx, order))
		})
	}
	c := &companionFaultConnector{}
	ctx, tx := companionFaultTx(t, c)
	if err := companionRenewalCheckTx(ctx, tx, order); err != nil {
		t.Fatalf("renewal check without a fault = %v after %q", err, c.statements)
	}
	if writes := c.writes(); len(writes) > 0 {
		t.Fatalf("the renewal check wrote %q; only the renewal's lease update after it may write", writes)
	}
}
