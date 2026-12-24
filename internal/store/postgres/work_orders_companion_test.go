package postgres

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// These tests inject a query, scan, or row-iteration failure into each read
// that the Companion claim and renewal add to this backend, through a fake
// transaction. Each case checks that the injected error reaches the caller,
// that no order or eligibility result comes back, and that no read or write
// follows the failed read (the approved plan's error-injection done
// criterion; component-companions invariants 2 and 3).

var (
	errCompanionQueryFault = errors.New("injected query failure")
	errCompanionScanFault  = errors.New("injected scan failure")
	errCompanionIterFault  = errors.New("injected iteration failure")
)

type companionFaultKind int

const (
	companionNoFault companionFaultKind = iota
	companionQueryFault
	companionScanFault
	companionIterFault
)

func (k companionFaultKind) String() string {
	return [...]string{"none", "query", "scan", "iteration"}[k]
}

// companionFaultTx is a pgx.Tx whose Exec, QueryRow, and Query answer from a
// fixed script and fail the first statement that contains match with kind.
// The embedded pgx.Tx is nil, so a method the reads do not use panics.
type companionFaultTx struct {
	pgx.Tx
	match      string
	kind       companionFaultKind
	statements []string
}

func (tx *companionFaultTx) fault(sql string) companionFaultKind {
	tx.statements = append(tx.statements, sql)
	if tx.kind != companionNoFault && tx.match != "" && strings.Contains(sql, tx.match) {
		return tx.kind
	}
	return companionNoFault
}

func (tx *companionFaultTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if tx.fault(sql) == companionQueryFault {
		return pgconn.CommandTag{}, errCompanionQueryFault
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (tx *companionFaultTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch tx.fault(sql) {
	case companionQueryFault:
		// pgx reports a failed single-row query through Scan.
		return companionFaultRow{err: errCompanionQueryFault}
	case companionScanFault:
		return companionFaultRow{err: errCompanionScanFault}
	}
	return companionFaultRow{values: companionScriptRow(sql)}
}

func (tx *companionFaultTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	kind := tx.fault(sql)
	if kind == companionQueryFault {
		return nil, errCompanionQueryFault
	}
	return &companionFaultRows{rows: companionScriptRows(sql), kind: kind}, nil
}

// writes lists the statements that change a row.
func (tx *companionFaultTx) writes() []string {
	var out []string
	for _, statement := range tx.statements {
		head := strings.ToUpper(strings.TrimSpace(statement))
		if strings.HasPrefix(head, "UPDATE") || strings.HasPrefix(head, "INSERT") || strings.HasPrefix(head, "DELETE") {
			out = append(out, statement)
		}
	}
	return out
}

// index is the position of the first statement that contains match, or -1.
func (tx *companionFaultTx) index(match string) int {
	for i, statement := range tx.statements {
		if strings.Contains(statement, match) {
			return i
		}
	}
	return -1
}

type companionFaultRow struct {
	values map[int]any
	err    error
}

func (r companionFaultRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return companionAssign(dest, r.values)
}

type companionFaultRows struct {
	rows []map[int]any
	kind companionFaultKind
	next int
	err  error
}

func (r *companionFaultRows) Close()                                       {}
func (r *companionFaultRows) Err() error                                   { return r.err }
func (r *companionFaultRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *companionFaultRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *companionFaultRows) Values() ([]any, error)                       { return nil, errors.New("unused") }
func (r *companionFaultRows) RawValues() [][]byte                          { return nil }
func (r *companionFaultRows) Conn() *pgx.Conn                              { return nil }

func (r *companionFaultRows) Next() bool {
	if r.next < len(r.rows) {
		r.next++
		return true
	}
	if r.kind == companionIterFault {
		// The iteration fails after the rows already delivered.
		r.err = errCompanionIterFault
	}
	return false
}

func (r *companionFaultRows) Scan(dest ...any) error {
	if r.kind == companionScanFault {
		return errCompanionScanFault
	}
	return companionAssign(dest, r.rows[r.next-1])
}

// companionAssign writes values into dest by column position; a negative
// position counts from the end. A pgtype destination takes the value through
// its Scan method.
func companionAssign(dest []any, values map[int]any) error {
	for position, value := range values {
		if position < 0 {
			position += len(dest)
		}
		if position < 0 || position >= len(dest) {
			return fmt.Errorf("script column %d is outside %d columns", position, len(dest))
		}
		if scanner, ok := dest[position].(interface{ Scan(any) error }); ok {
			if err := scanner.Scan(value); err != nil {
				return err
			}
			continue
		}
		target := reflect.ValueOf(dest[position]).Elem()
		target.Set(reflect.ValueOf(value).Convert(target.Type()))
	}
	return nil
}

const (
	companionFaultWorkspace = "alpha"
	companionFaultID        = "cmp-1"
	companionFaultOwner     = "usr-owner"
	companionFaultSession   = "session-1"
	companionFaultOrder     = "order-1"
	companionFaultTask      = "task-1"
)

var companionFaultTime = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

// companionScriptRow answers a single-row statement with a row that admits
// the claim: an unassigned task, a live connection that holds claim_work for
// the implement stage, an active operator owner, and the claimed order.
func companionScriptRow(sql string) map[int]any {
	switch {
	case strings.Contains(sql, "assignee_user_id, assignee_companion_id FROM tasks"):
		return map[int]any{0: nil, 1: nil}
	case strings.Contains(sql, "FROM companion_connections"):
		return map[int]any{
			0: companionFaultWorkspace, 1: companionFaultID, 2: "Companion", 3: companionFaultOwner,
			4: []byte("salt"), 5: []byte("hash"), 6: []byte{},
			8: []byte(`["claim_work"]`), 9: []byte(`["implement"]`), 10: []byte(`[]`),
			16: companionFaultTime, 17: companionFaultTime,
		}
	case strings.Contains(sql, "FROM users u"):
		return map[int]any{0: "active", 1: string(core.WorkspaceRoleOperator)}
	case strings.Contains(sql, "FROM work_orders"), strings.HasPrefix(sql, "UPDATE work_orders"):
		return map[int]any{
			0: companionFaultOrder, 1: companionFaultTask, 2: "job-1", 3: string(core.StageImplement), 4: string(core.WorkOrderClaimed),
			5: "claimant", 6: companionFaultSession, 11: "worker", 12: companionFaultTime.Add(time.Hour),
			-3: companionFaultID, -2: companionFaultOwner, -1: "agent-a",
		}
	}
	return map[int]any{}
}

func companionScriptRows(sql string) []map[int]any {
	if strings.Contains(sql, "companion_active_handles") {
		return []map[int]any{{0: companionFaultID, 1: "agent-a"}}
	}
	return nil
}

func companionFaultContext() context.Context {
	return store.WithWorkspace(context.Background(), companionFaultWorkspace)
}

// companionFaultCase names one read, the statement text that identifies it,
// and the failure injected into it.
type companionFaultCase struct {
	read  string
	match string
	kind  companionFaultKind
}

func (c companionFaultCase) name() string { return c.read + "/" + c.kind.String() }

func (c companionFaultCase) want() error {
	return map[companionFaultKind]error{
		companionQueryFault: errCompanionQueryFault,
		companionScanFault:  errCompanionScanFault,
		companionIterFault:  errCompanionIterFault,
	}[c.kind]
}

// The reads companionClaimCheckTx makes, in order, with every failure each
// one can meet: a single-row read can fail its query or its scan, and the
// handle read can also fail during iteration.
var companionCheckFaults = []companionFaultCase{
	{read: "connection", match: "FROM companion_connections", kind: companionQueryFault},
	{read: "connection", match: "FROM companion_connections", kind: companionScanFault},
	{read: "handles", match: "companion_active_handles", kind: companionQueryFault},
	{read: "handles", match: "companion_active_handles", kind: companionScanFault},
	{read: "handles", match: "companion_active_handles", kind: companionIterFault},
	{read: "owner", match: "FROM users u", kind: companionQueryFault},
	{read: "owner", match: "FROM users u", kind: companionScanFault},
}

// requireCompanionFault checks the three outcomes of one injected failure:
// the error is the injected one (not a refusal), the failed read is the last
// statement, and no write was issued.
func requireCompanionFault(t *testing.T, tc companionFaultCase, tx *companionFaultTx, err error) {
	t.Helper()
	if !errors.Is(err, tc.want()) {
		t.Fatalf("error = %v, want the injected %s failure", err, tc.kind)
	}
	if errors.Is(err, store.ErrCompanionClaimRefused) {
		t.Fatalf("an injected failure became a claim refusal: %v", err)
	}
	failed := tx.index(tc.match)
	if failed < 0 || failed != len(tx.statements)-1 {
		t.Fatalf("statements after the failed %s read: %q", tc.read, tx.statements)
	}
	if writes := tx.writes(); len(writes) > 0 {
		t.Fatalf("writes after a failed read: %q", writes)
	}
}

func TestLockCompanionOwnerRowsTxFaults(t *testing.T) {
	cases := []companionFaultCase{
		{read: "workspace", match: "FROM workspaces", kind: companionQueryFault},
		{read: "user", match: "FROM users WHERE", kind: companionQueryFault},
		{read: "binding", match: "FROM workspace_role_bindings", kind: companionQueryFault},
	}
	// The three locking reads go through Exec, which returns no rows, so
	// each has a query failure and no scan or iteration step.
	for _, tc := range cases {
		t.Run(tc.name(), func(t *testing.T) {
			tx := &companionFaultTx{match: tc.match, kind: tc.kind}
			err := lockCompanionOwnerRowsTx(companionFaultContext(), tx, companionFaultWorkspace, companionFaultOwner)
			requireCompanionFault(t, tc, tx, err)
		})
	}
	tx := &companionFaultTx{}
	if err := lockCompanionOwnerRowsTx(companionFaultContext(), tx, companionFaultWorkspace, companionFaultOwner); err != nil || len(tx.statements) != 3 {
		t.Fatalf("owner locks without a fault = %v after %q", err, tx.statements)
	}
}

func TestCompanionClaimCheckTxFaults(t *testing.T) {
	subject := store.CompanionClaimSubject{WorkspaceID: companionFaultWorkspace, CompanionID: companionFaultID, OwnerUserID: companionFaultOwner, AgentHandle: "agent-a", Stage: core.StageImplement}
	for _, tc := range companionCheckFaults {
		t.Run(tc.name(), func(t *testing.T) {
			tx := &companionFaultTx{match: tc.match, kind: tc.kind}
			err := companionClaimCheckTx(companionFaultContext(), tx, subject)
			requireCompanionFault(t, tc, tx, err)
		})
	}
	tx := &companionFaultTx{}
	if err := companionClaimCheckTx(companionFaultContext(), tx, subject); err != nil {
		t.Fatalf("check without a fault = %v after %q", err, tx.statements)
	}
}

func TestCompanionClaimAdmissionTxFaults(t *testing.T) {
	claim := core.WorkOrderClaim{CompanionID: companionFaultID, OwnerUserID: companionFaultOwner, AgentHandle: "agent-a", SessionID: companionFaultSession}
	order := core.WorkOrder{ID: companionFaultOrder, TaskID: companionFaultTask, Stage: core.StageImplement}
	cases := append([]companionFaultCase{
		{read: "assignee", match: "assignee_user_id, assignee_companion_id FROM tasks", kind: companionQueryFault},
		{read: "assignee", match: "assignee_user_id, assignee_companion_id FROM tasks", kind: companionScanFault},
	}, companionCheckFaults...)
	for _, tc := range cases {
		t.Run(tc.name(), func(t *testing.T) {
			tx := &companionFaultTx{match: tc.match, kind: tc.kind}
			err := companionClaimAdmissionTx(companionFaultContext(), tx, companionFaultWorkspace, claim, order)
			requireCompanionFault(t, tc, tx, err)
		})
	}
	tx := &companionFaultTx{}
	if err := companionClaimAdmissionTx(companionFaultContext(), tx, companionFaultWorkspace, claim, order); err != nil {
		t.Fatalf("admission without a fault = %v after %q", err, tx.statements)
	}
	// The Companion claim locks the task row before it reads both assignee
	// columns.
	if want := `SELECT assignee_user_id, assignee_companion_id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`; tx.statements[0] != want {
		t.Fatalf("assignee read = %q, want %q", tx.statements[0], want)
	}
}

func TestRenewCompanionClaimInTxFaults(t *testing.T) {
	current := core.WorkOrder{ID: companionFaultOrder, TaskID: companionFaultTask, Stage: core.StageImplement, State: core.WorkOrderClaimed, SessionID: companionFaultSession, CompanionID: companionFaultID, OwnerUserID: companionFaultOwner, AgentHandle: "agent-a"}
	identity := core.WorkOrderClaimIdentity{WorkerID: "worker", ClaimantID: "claimant", SessionID: companionFaultSession}
	cases := append([]companionFaultCase{
		{read: "workspace lock", match: "FROM workspaces", kind: companionQueryFault},
		{read: "user lock", match: "FROM users WHERE", kind: companionQueryFault},
		{read: "binding lock", match: "FROM workspace_role_bindings", kind: companionQueryFault},
		{read: "task-operation lock", match: "pg_advisory_xact_lock", kind: companionQueryFault},
		{read: "locked order", match: "FROM work_orders", kind: companionQueryFault},
		{read: "locked order", match: "FROM work_orders", kind: companionScanFault},
		{read: "assignee", match: "assignee_user_id, assignee_companion_id FROM tasks", kind: companionQueryFault},
		{read: "assignee", match: "assignee_user_id, assignee_companion_id FROM tasks", kind: companionScanFault},
		{read: "locked assignee", match: "FROM tasks WHERE workspace_id=$1 AND id=$2 FOR SHARE", kind: companionQueryFault},
		{read: "locked assignee", match: "FROM tasks WHERE workspace_id=$1 AND id=$2 FOR SHARE", kind: companionScanFault},
	}, companionCheckFaults...)
	for _, tc := range cases {
		t.Run(tc.name(), func(t *testing.T) {
			tx := &companionFaultTx{match: tc.match, kind: tc.kind}
			order, err := renewCompanionClaimInTx(companionFaultContext(), tx, current, identity, time.Minute)
			requireCompanionFault(t, tc, tx, err)
			if !reflect.DeepEqual(order, core.WorkOrder{}) {
				t.Fatalf("a failed renewal returned an order: %+v", order)
			}
		})
	}
	tx := &companionFaultTx{}
	order, err := renewCompanionClaimInTx(companionFaultContext(), tx, current, identity, time.Minute)
	if err != nil || order.ID != companionFaultOrder {
		t.Fatalf("renewal without a fault = %+v, %v after %q", order, err, tx.statements)
	}
	if writes := tx.writes(); len(writes) != 1 || !strings.HasPrefix(writes[0], "UPDATE work_orders SET lease_expires_at") {
		t.Fatalf("renewal without a fault wrote %q, want the one lease update", writes)
	}
	if lock := tx.index("pg_advisory_xact_lock"); lock < 0 || lock > tx.index("FROM work_orders") {
		t.Fatalf("the task-operation lock must come before the order row lock: %q", tx.statements)
	}
	// The assignee is checked once without a lock and once under the row lock.
	const assigneeRead = "SELECT assignee_user_id, assignee_companion_id FROM tasks WHERE workspace_id=$1 AND id=$2 "
	var locks []string
	for _, statement := range tx.statements {
		if lock, ok := strings.CutPrefix(statement, assigneeRead); ok {
			locks = append(locks, lock)
		}
	}
	if !reflect.DeepEqual(locks, []string{"", "FOR SHARE"}) {
		t.Fatalf("assignee reads take the locks %q, want none and then FOR SHARE: %q", locks, tx.statements)
	}
}
