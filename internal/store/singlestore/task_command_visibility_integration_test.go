package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// staleTaskQuery is the plain task projection read that getTaskRow issues.
// The stale view answers only this statement, so a locking read, a lock row,
// an event, or a write always reaches SingleStore.
const staleTaskQuery = `SELECT ` + taskColumns + ` FROM tasks WHERE workspace_id=? AND id=?`

var errInjectedFault = errors.New("injected statement fault")

// staleTaskView forces the visibility gap that a commit spanning partitions
// can open: after a predecessor released the task-operation lock, the next
// holder can still read the task row as it was before that commit. While
// armed, the view answers the plain projection read of one task with the
// row it captured earlier. It fakes no lock, transition, or result. It can
// also fail the first insert that carries one event kind, so a test can
// roll back a transaction after its terminal claim was written.
type staleTaskView struct {
	mu        sync.Mutex
	taskID    string
	capturing bool
	armed     bool
	columns   []string
	row       []driver.Value
	served    int
	failKind  string
	failed    bool
	// holders lists the holders written on claimKey before the fault.
	claimKey string
	holders  []string
}

func namedArgsHold(args []driver.NamedValue, want string) bool {
	for _, arg := range args {
		switch value := arg.Value.(type) {
		case string:
			if value == want {
				return true
			}
		case []byte:
			if string(value) == want {
				return true
			}
		}
	}
	return false
}

func copyDriverValues(values []driver.Value) []driver.Value {
	out := make([]driver.Value, len(values))
	for i, value := range values {
		if raw, ok := value.([]byte); ok {
			value = slices.Clone(raw)
		}
		out[i] = value
	}
	return out
}

func (v *staleTaskView) matches(query string, args []driver.NamedValue) bool {
	return query == staleTaskQuery && v.taskID != "" && namedArgsHold(args, v.taskID)
}

// replay answers the target read from the captured row while armed.
func (v *staleTaskView) replay(query string, args []driver.NamedValue) (driver.Rows, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.armed || v.row == nil || !v.matches(query, args) {
		return nil, false
	}
	v.served++
	return &replayRows{columns: slices.Clone(v.columns), row: copyDriverValues(v.row)}, true
}

// observe wraps the database rows of the target read while capturing.
func (v *staleTaskView) observe(query string, args []driver.NamedValue, rows driver.Rows) driver.Rows {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.capturing || !v.matches(query, args) {
		return rows
	}
	return &capturingRows{Rows: rows, view: v}
}

func (v *staleTaskView) exec(query string, args []driver.NamedValue) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if strings.HasPrefix(query, "UPDATE conveyor_locks SET holder=") && len(args) == 2 && !v.failed && v.claimKey != "" {
		holder, _ := args[0].Value.(string)
		if key, _ := args[1].Value.(string); key == v.claimKey && holder != "" {
			v.holders = append(v.holders, holder)
		}
	}
	if v.failKind != "" && !v.failed && strings.HasPrefix(strings.TrimSpace(query), "INSERT") && namedArgsHold(args, v.failKind) {
		v.failed = true
		return errInjectedFault
	}
	return nil
}

// capture records the current projection row of taskID through the wrapped
// store, the row the view later replays.
func (v *staleTaskView) capture(t *testing.T, ctx context.Context, stale *Store, taskID string) core.Task {
	t.Helper()
	v.mu.Lock()
	v.taskID, v.capturing, v.armed, v.row, v.columns, v.served = taskID, true, false, nil, nil, 0
	v.mu.Unlock()
	task, err := getTaskRow(ctx, stale.db, taskID)
	v.mu.Lock()
	v.capturing = false
	captured := v.row != nil
	v.mu.Unlock()
	if err != nil || !captured {
		t.Fatalf("capture task %s: captured=%v err=%v", taskID, captured, err)
	}
	return task
}

func (v *staleTaskView) arm(armed bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.armed = armed
}

func (v *staleTaskView) servedCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.served
}

// failNextInsert fails the first insert that carries kind and records the
// holders written on the lock row of claimKey before it; it returns a
// function that reports what the fault saw.
func (v *staleTaskView) failNextInsert(kind, claimKey string) func() (failed bool, holders []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.failKind, v.failed, v.claimKey, v.holders = kind, false, lockRowKey(claimKey), nil
	return func() (bool, []string) {
		v.mu.Lock()
		defer v.mu.Unlock()
		failed, holders := v.failed, slices.Clone(v.holders)
		v.failKind, v.claimKey = "", ""
		return failed, holders
	}
}

type staleTaskConnector struct {
	driver.Connector
	view *staleTaskView
}

func (c staleTaskConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &staleTaskConn{Conn: conn, view: c.view}, nil
}

type staleTaskConn struct {
	driver.Conn
	view *staleTaskView
}

func (c *staleTaskConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if rows, ok := c.view.replay(query, args); ok {
		return rows, nil
	}
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := queryer.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return c.view.observe(query, args, rows), nil
}

func (c *staleTaskConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if err := c.view.exec(query, args); err != nil {
		return nil, err
	}
	return execer.ExecContext(ctx, query, args)
}

func (c *staleTaskConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &staleTaskStmt{Stmt: stmt, view: c.view, query: query}, nil
}

func (c *staleTaskConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *staleTaskConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := c.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

func (c *staleTaskConn) Ping(ctx context.Context) error {
	if pinger, ok := c.Conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (c *staleTaskConn) ResetSession(ctx context.Context) error {
	if resetter, ok := c.Conn.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (c *staleTaskConn) IsValid() bool {
	if validator, ok := c.Conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

type staleTaskStmt struct {
	driver.Stmt
	view  *staleTaskView
	query string
}

func (s *staleTaskStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if rows, ok := s.view.replay(s.query, args); ok {
		return rows, nil
	}
	rows, err := s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return s.view.observe(s.query, args, rows), nil
}

func (s *staleTaskStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.view.exec(s.query, args); err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s *staleTaskStmt) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

type capturingRows struct {
	driver.Rows
	view *staleTaskView
}

func (r *capturingRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil {
		r.view.mu.Lock()
		r.view.columns, r.view.row = slices.Clone(r.Rows.Columns()), copyDriverValues(dest)
		r.view.mu.Unlock()
	}
	return err
}

type replayRows struct {
	columns []string
	row     []driver.Value
	done    bool
}

func (r *replayRows) Columns() []string { return r.columns }
func (r *replayRows) Close() error      { return nil }
func (r *replayRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, copyDriverValues(r.row))
	return nil
}

type terminalClaimFixture struct {
	st, stale *Store
	view      *staleTaskView
	ws        string
	ctx       context.Context
}

func newTerminalClaimFixture(t *testing.T) *terminalClaimFixture {
	t.Helper()
	st := integrationStore(t)
	ws := "terminal-claim-" + core.NewTaskID()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	ctx = store.WithActor(store.WithWorkspace(ctx, ws), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	view := &staleTaskView{}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(staleTaskConnector{Connector: connector, view: view})
	t.Cleanup(func() { _ = db.Close() })
	return &terminalClaimFixture{st: st, stale: &Store{db: db, log: s2log.New(db)}, view: view, ws: ws, ctx: ctx}
}

// gatedTask files an enforcing task and moves it to the merge gate, the
// shape ReviewPolicyStatuses/ConcurrentCompletionsRecordOneBypass uses.
func (f *terminalClaimFixture) gatedTask(t *testing.T) core.Task {
	t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: f.ws, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
		State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "policy-head", PolicyVersion: 1, MergeApproval: true, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	out, err := taskops.New(f.st).Perform(f.ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil || out.Task.State != core.TaskAwaiting {
		t.Fatalf("gate task=%+v err=%v", out.Task, err)
	}
	return out.Task
}

func (f *terminalClaimFixture) holder(t *testing.T, taskID string) string {
	t.Helper()
	var holder string
	err := f.st.db.QueryRowContext(f.ctx, "SELECT holder FROM conveyor_locks WHERE `key`=?", lockRowKey(taskTerminalKey(f.ws, taskID))).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return holder
}

func (f *terminalClaimFixture) setHolder(t *testing.T, taskID, holder string) {
	t.Helper()
	if _, err := f.st.db.ExecContext(f.ctx, "INSERT INTO conveyor_locks (`key`,holder) VALUES (?,?) ON DUPLICATE KEY UPDATE holder=VALUES(holder)", lockRowKey(taskTerminalKey(f.ws, taskID)), holder); err != nil {
		t.Fatal(err)
	}
}

type taskHistory struct {
	state       core.TaskState
	transitions map[string]int
	events      map[string]int
	bypasses    []core.MergeBypass
	approvals   []core.TaskApproval
}

// history reads the task outside the stale view.
func (f *terminalClaimFixture) history(t *testing.T, taskID string) taskHistory {
	t.Helper()
	task, err := f.st.GetTask(f.ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.st.ListEvents(f.ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	h := taskHistory{state: task.State, transitions: map[string]int{}, events: map[string]int{}}
	for _, event := range events {
		h.events[event.Kind]++
		switch event.Kind {
		case "task.state_changed":
			var payload struct{ To string }
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			h.transitions[payload.To]++
		case core.MergeBypassRecordedEvent:
			var bypass core.MergeBypass
			if err := json.Unmarshal(event.Payload, &bypass); err != nil {
				t.Fatal(err)
			}
			h.bypasses = append(h.bypasses, bypass)
		}
	}
	if h.approvals, err = f.st.ListTaskApprovals(f.ctx, taskID); err != nil {
		t.Fatal(err)
	}
	return h
}

type terminalRace struct {
	first, second error
	secondLocked  bool
	precondition  error
}

// race runs first on the real store. Its commit observer starts second on
// the wrapped store after the first commit, with a different actor and the
// stale view armed, so second takes the real task-operation lock and reads
// the projection as it was before the first commit.
func (f *terminalClaimFixture) race(t *testing.T, taskID string, first, second func(context.Context) error) terminalRace {
	t.Helper()
	before := f.view.capture(t, f.ctx, f.stale, taskID)
	var r terminalRace
	hookCtx, observer := observeTaskTxCommit(f.ctx, func() {
		current, err := f.st.GetTask(f.ctx, taskID)
		if err != nil || !core.TaskTerminal(current.State) {
			r.precondition = fmt.Errorf("the first commit is not visible to the real store: state=%s err=%v", current.State, err)
			return
		}
		// Control read through the wrapper: the old projection.
		old, err := getTaskRow(f.ctx, f.stale.db, taskID)
		if err != nil || old.State != before.State || f.view.servedCount() != 1 {
			r.precondition = fmt.Errorf("the stale view served state=%s served=%d err=%v, want %s", old.State, f.view.servedCount(), err, before.State)
			return
		}
		secondCtx, lock := observeLockReturn(store.WithActor(f.ctx, store.SystemActor("second-observer")))
		r.second = second(secondCtx)
		r.secondLocked = !lock.at.IsZero()
	})
	f.view.arm(true)
	r.first = first(hookCtx)
	f.view.arm(false)
	if calls := observer.calls.Load(); calls != 1 {
		t.Fatalf("first command commit hook ran %d times, want 1 (first err=%v)", calls, r.first)
	}
	if r.precondition != nil {
		t.Fatal(r.precondition)
	}
	if r.first != nil {
		t.Fatalf("first command: %v", r.first)
	}
	if !r.secondLocked {
		t.Fatalf("second command took no task-operation lock: %v", r.second)
	}
	return r
}

// requireTerminalRefusal requires the lifecycle refusal from the terminal
// state, not a timeout, a retryable conflict, or a malformed-claim error.
func requireTerminalRefusal(t *testing.T, err error, from core.TaskState) {
	t.Helper()
	if errors.Is(err, store.ErrRetryable) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("refusal from %s was a wait failure: %v", from, err)
	}
	var invalid *core.ErrInvalidTransition
	if !errors.As(err, &invalid) || invalid.From != string(from) || len(invalid.Allowed) != 0 {
		t.Fatalf("refusal=%v, want the lifecycle refusal from %s with no legal successor", err, from)
	}
}

func mergeRecover(plane func() *taskops.Plane, taskID string, bypass *core.MergeBypass, final *core.TaskApproval) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := plane().Perform(ctx, taskID, taskops.Command{Kind: core.TaskMergeRecover, ProjectStages: true, Bypass: bypass, FinalApproval: final})
		return err
	}
}

type visibilityCase struct {
	name          string
	source        core.TaskState
	stage         core.Stage
	gate          core.GateKind
	first, second taskops.Command
	winner        core.TaskState
	repeat        core.TaskCommand
}

func visibilityCases() []visibilityCase {
	cmd := func(kind core.TaskCommand, next, recovery core.Stage) taskops.Command {
		return taskops.Command{Kind: kind, ProjectStages: true, NextStage: next, RecoveryStage: recovery}
	}
	once := func(from core.TaskState, stage core.Stage, gate core.GateKind, c taskops.Command, to core.TaskState) visibilityCase {
		return visibilityCase{string(c.Kind), from, stage, gate, c, c, to, ""}
	}
	review := cmd(core.TaskReviewAccept, "", "")
	park := cmd(core.TaskTriagePark, "", core.StageTriage)
	limit := cmd(core.TaskStageBounceLimit, "", core.StageImplement)
	refresh := cmd(core.TaskRecoverRefresh, core.StageReview, "")
	reroute := cmd(core.TaskPlanReroute, core.StageImplement, "")
	conflict := cmd(core.TaskConflictDispatch, core.StageImplement, "")
	gate := cmd(core.TaskGateSpec, "", core.StageImplement)
	proceed := taskops.Command{Kind: core.TaskStageAdvance, TriageProceed: true}
	move := gate
	move.PlanState = &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}
	version := func(text string) taskops.Command {
		c := move
		c.PlanVersion = &core.SpecVersion{Content: text, Acceptance: []byte(`[]`), Decomposition: []byte(`[]`), Agent: "codex", Model: "planner"}
		return c
	}
	retry := func(n int) taskops.Command {
		c := cmd(core.TaskDispatchFailRetry, core.StageImplement, "")
		c.Attempt = n
		c.MaxAttempts = 3
		c.FailureMessage = fmt.Sprintf("failure %d", n)
		return c
	}
	return []visibilityCase{
		once(core.TaskRunning, core.StageReview, "", review, core.TaskApproved),
		once(core.TaskClaiming, core.StageTriage, "", cmd(core.TaskIntakeFinalize, core.StageTriage, ""), core.TaskQueued),
		once(core.TaskQueued, core.StageImplement, "", cmd(core.TaskDispatchStart, core.StageImplement, ""), core.TaskRunning),
		once(core.TaskQueued, core.StageImplement, "", cmd(core.TaskOrderClaim, core.StageImplement, ""), core.TaskRunning),
		once(core.TaskRunning, core.StageImplement, "", cmd(core.TaskStageAdvance, core.StageReview, ""), core.TaskQueued),
		once(core.TaskRunning, core.StageReview, "", cmd(core.TaskStageBounce, core.StageImplement, ""), core.TaskQueued),
		once(core.TaskRunning, core.StageImplement, "", cmd(core.TaskJobFail, "", core.StageImplement), core.TaskAwaiting),
		once(core.TaskRunning, core.StageImplement, "", cmd(core.TaskGatePlanRevision, "", core.StageSpec), core.TaskAwaiting),
		once(core.TaskRunning, core.StageReview, "", cmd(core.TaskGateMerge, "", core.StageImplement), core.TaskAwaiting),
		once(core.TaskRunning, core.StageSpec, "", gate, core.TaskAwaiting),
		once(core.TaskRunning, core.StageTriage, "", park, core.TaskParked),
		once(core.TaskRunning, core.StageImplement, "", cmd(core.TaskDispatchFailFinal, "", core.StageImplement), core.TaskParked),
		once(core.TaskAwaiting, "", core.GateKindPlanApproval, cmd(core.TaskInterventionApproveSpec, core.StageImplement, ""), core.TaskQueued),
		once(core.TaskAwaiting, "", core.GateKindPlanRevision, cmd(core.TaskInterventionRedirect, core.StageSpec, ""), core.TaskQueued),
		once(core.TaskAwaiting, "", core.GateKindMergeApproval, cmd(core.TaskInterventionApproveReview, "", ""), core.TaskApproved),
		once(core.TaskApproved, "", "", cmd(core.TaskRefreshReview, core.StageReview, ""), core.TaskQueued),
		once(core.TaskApproved, "", "", conflict, core.TaskQueued),
		{"park before limit", core.TaskRunning, core.StageTriage, "", park, limit, core.TaskParked, ""},
		{"park before refresh", core.TaskRunning, core.StageTriage, "", park, refresh, core.TaskParked, ""},
		{"park before reroute", core.TaskRunning, core.StageTriage, "", park, reroute, core.TaskParked, ""},
		{"repeat limit", core.TaskRunning, core.StageReview, "", limit, limit, core.TaskAwaiting, limit.Kind},
		{"repeat refresh", core.TaskRunning, core.StageReview, "", refresh, refresh, core.TaskQueued, refresh.Kind},
		{"repeat reroute", core.TaskRunning, core.StageSpec, "", reroute, reroute, core.TaskQueued, reroute.Kind},
		{"repeat retry", core.TaskQueued, core.StageImplement, "", retry(1), retry(2), core.TaskQueued, core.TaskDispatchFailRetry},
		{"gate changed", core.TaskAwaiting, "", core.GateKindPlanApproval, limit, reroute, core.TaskAwaiting, ""},
		{"merged", core.TaskApproved, "", "", cmd(core.TaskMergeConfirm, "", ""), conflict, core.TaskMerged, ""},
		{"closed", core.TaskRunning, core.StageReview, "", cmd(core.TaskCancel, "", ""), review, core.TaskClosed, ""},
		{"proceed", core.TaskRunning, core.StageTriage, "", proceed, proceed, core.TaskQueued, ""},
		{"plan move", core.TaskRunning, core.StageSpec, "", move, move, core.TaskAwaiting, ""},
		{"plan version", core.TaskRunning, core.StageSpec, "", version(visibilityPlan), version(visibilityPlan + " Another version."), core.TaskAwaiting, ""},
		{"attach before proceed", core.TaskRunning, core.StageTriage, "", taskops.Command{}, proceed, core.TaskRunning, core.TaskGateSpec},
		{"submit before attach", core.TaskRunning, core.StageSpec, "", version(visibilityPlan), taskops.Command{}, core.TaskAwaiting, ""},
		{"policy", core.TaskRunning, core.StageTriage, "", taskops.Command{}, taskops.Command{}, core.TaskRunning, ""},
	}
}

const visibilityPlan = "## Approach\nLock the task.\n\n## Files touched\n- tasks.go\n\n## Ordering\n1. Lock before deciding.\n\n## Risks\n- Contention.\n\n## Done criteria\n- One decision."

func (c visibilityCase) issue(ctx context.Context, st *Store, id string, cmd taskops.Command) error {
	if cmd.Kind != "" {
		_, err := taskops.New(st).Perform(ctx, id, cmd)
		return err
	}
	if c.name == "policy" {
		to := core.PlanNotRequired
		_, err := taskops.ExecuteSetupChange(ctx, st, id, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
			return st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: id, RequestID: core.NewTaskID(), Reason: "remove plan requirement", Policy: &store.TaskPolicyChange{PlanState: &to}})
		})
		return err
	}
	_, err := taskops.ExecuteSetupChange(ctx, st, id, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
		return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{Pause: true, TaskID: id, RequestID: core.NewTaskID(), Reason: "attach operator plan", Plan: visibilityPlan})
	})
	return err
}

type visibilityEdge struct {
	From, To core.TaskState
	Command  core.TaskCommand
}
type visibilitySnapshot struct {
	task              core.Task
	events            []core.Event
	orders            []core.WorkOrder
	risks             []core.RiskOrder
	approvals         []core.TaskApproval
	edges             []visibilityEdge
	holder            string
	versions, replays int
}

func (f *terminalClaimFixture) snapshot(t *testing.T, id string, actors []store.Actor) visibilitySnapshot {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var s visibilitySnapshot
	var err error
	s.task, err = f.st.GetTask(f.ctx, id)
	check(err)
	s.events, err = f.st.ListEvents(f.ctx, id)
	check(err)
	s.orders, err = f.st.ListTaskWorkOrders(f.ctx, id)
	check(err)
	s.risks, err = f.st.ListTaskRiskOrders(f.ctx, id)
	check(err)
	s.approvals, err = f.st.ListTaskApprovals(f.ctx, id)
	check(err)
	s.holder = f.holder(t, id)
	check(f.st.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM task_setup_changes WHERE workspace_id=? AND task_id=?`, f.ws, id).Scan(&s.replays))
	check(f.st.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM task_specs WHERE workspace_id=? AND task_id=?`, f.ws, id).Scan(&s.versions))
	if s.versions > 0 {
		var content string
		check(f.st.db.QueryRowContext(f.ctx, `SELECT content FROM task_specs WHERE workspace_id=? AND task_id=? AND version=1`, f.ws, id).Scan(&content))
		if content != visibilityPlan {
			t.Fatalf("wrong version one: %q", content)
		}
	}
	attempts := 0
	for _, e := range s.events {
		switch e.Kind {
		case "task.state_changed":
			var edge visibilityEdge
			check(json.Unmarshal(e.Payload, &edge))
			i := len(s.edges)
			if i >= len(actors) || e.ActorID != actors[i].ID || e.ActorRole != actors[i].Role {
				t.Fatalf("edge %d actor=%s/%s, want %v", i, e.ActorID, e.ActorRole, actors)
			}
			s.edges = append(s.edges, edge)
		case "dispatch.failed":
			attempts++
			var p struct {
				Attempt int
				Max     int `json:"max_attempts"`
				Error   string
			}
			check(json.Unmarshal(e.Payload, &p))
			if p.Attempt != attempts || p.Max != 3 || p.Error != fmt.Sprintf("failure %d", attempts) {
				t.Fatalf("attempt %d: %+v", attempts, p)
			}
		}
	}
	if len(s.edges) > 0 && s.edges[0].Command == core.TaskDispatchFailRetry && attempts != len(s.edges) {
		t.Fatalf("attempts=%d edges=%v", attempts, s.edges)
	}
	return s
}

func (f *terminalClaimFixture) runVisibilityCase(t *testing.T, c visibilityCase) {
	t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: f.ws, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: c.source, NextStage: c.stage, GateKind: c.gate, PlanState: core.PlanNeeded, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	before := f.view.capture(t, f.ctx, f.stale, id)
	initial, err := f.st.ListEvents(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	actors := []store.Actor{store.SystemActor("winner-" + id), store.SystemActor("challenger-" + id)}
	if err := c.issue(store.WithActor(f.ctx, actors[0]), f.st, id, c.first); err != nil {
		t.Fatalf("%s first: %v", c.name, err)
	}
	edgeActors := actors
	if c.first.Kind == "" {
		edgeActors = actors[1:]
	}
	won := f.snapshot(t, id, edgeActors)
	next, recovery := c.first.NextStage, c.first.RecoveryStage
	if c.first.TriageProceed {
		next = core.StageSpec
	}
	if c.first.Kind == "" {
		next = core.StageTriage
	}
	plan := core.PlanNeeded
	versions, moves, setups, replays := 0, 0, 0, 0
	if c.first.PlanState != nil || c.first.Kind == "" {
		plan = core.PlanAwaitingApproval
		moves = 1
	}
	if c.first.PlanVersion != nil || c.name == "attach before proceed" {
		versions = 1
	}
	if c.first.Kind == "" {
		replays = 1
	}
	if c.name == "policy" {
		plan = core.PlanNotRequired
		setups = 1
	}
	holder := ""
	if core.TaskTerminal(c.winner) {
		holder = string(c.winner)
	}
	if won.task.State != c.winner || won.task.GateKind != core.GateKindFor(c.winner, c.first.Kind) || won.task.NextStage != next || won.task.RecoveryStage != recovery || won.task.PlanState != plan || won.holder != holder {
		t.Fatalf("%s winner=%s/%s stages=%s/%s plan=%s holder=%q", c.name, won.task.State, won.task.GateKind, won.task.NextStage, won.task.RecoveryStage, won.task.PlanState, won.holder)
	}
	counts := map[string]int{}
	for _, e := range initial {
		counts[e.Kind]--
	}
	for _, e := range won.events {
		counts[e.Kind]++
	}
	if counts[core.EventTaskPlanStateChanged] != moves || counts["spec.version_created"] != versions || counts["task.setup.changed"] != setups || won.replays != replays || won.versions != versions || len(won.risks) != versions || versions == 1 && (won.risks[0].Subject.PlanVersion != 1 || !won.risks[0].Open()) {
		t.Fatalf("%s events=%v versions=%d replays=%d risks=%v", c.name, counts, won.versions, won.replays, won.risks)
	}
	var edges []visibilityEdge
	if c.first.Kind != "" {
		edges = append(edges, visibilityEdge{c.source, c.winner, c.first.Kind})
	}
	if !slices.Equal(won.edges, edges) {
		t.Fatalf("%s winner edges=%v want %v", c.name, won.edges, edges)
	}
	second := func() error {
		f.view.arm(true)
		defer f.view.arm(false)
		served := f.view.servedCount()
		old, err := getTaskRow(f.ctx, f.stale.db, id)
		if err != nil || !reflect.DeepEqual(old, before) || f.view.servedCount() != served+1 {
			t.Fatalf("%s stale control: %s/%s served=%d err=%v", c.name, old.State, old.GateKind, f.view.servedCount(), err)
		}
		ctx, lock := observeLockReturn(store.WithActor(f.ctx, actors[1]))
		err = c.issue(ctx, f.stale, id, c.second)
		if lock.at.IsZero() {
			t.Fatalf("%s no second lock: %v", c.name, err)
		}
		return err
	}()
	final := f.snapshot(t, id, edgeActors)
	if c.repeat == "" {
		if second == nil {
			t.Fatalf("%s: two successes, state=%s edges=%+v; want only %v", c.name, final.task.State, final.edges, edges)
		}
		if c.second.Kind == "" {
			if !errors.Is(second, store.ErrSetupChangeConflict) {
				t.Fatalf("%s: want setup conflict, got %v", c.name, second)
			}
		} else {
			_, wantErr := core.TransitionTask(c.winner, c.second.Kind)
			if c.second.Kind == core.TaskPlanReroute {
				_, wantErr = core.TransitionPlanReroute(c.winner, won.task.GateKind)
			}
			var got, want *core.ErrInvalidTransition
			if !errors.As(second, &got) || !errors.As(wantErr, &want) || got.Space != core.TaskLifecycle || got.From != want.From || got.Command != string(c.second.Kind) || !slices.Equal(got.Allowed, want.Allowed) {
				t.Fatalf("%s refusal=%v want %v", c.name, second, wantErr)
			}
		}
		if !reflect.DeepEqual(final, won) {
			t.Fatalf("%s refusal changed winner: state=%s edges=%v events=%d orders=%d versions=%d replays=%d", c.name, final.task.State, final.edges, len(final.events), len(final.orders), final.versions, final.replays)
		}
	} else {
		to := c.winner
		if c.second.TriageProceed {
			to = core.TaskAwaiting
			next = ""
			recovery = core.StageImplement
		}
		edges = append(edges, visibilityEdge{c.winner, to, c.repeat})
		if second != nil || !slices.Equal(final.edges, edges) || final.task.State != to || final.task.GateKind != core.GateKindFor(to, c.repeat) || final.task.NextStage != next || final.task.RecoveryStage != recovery || final.task.PlanState != plan || final.versions != versions || final.replays != replays || !reflect.DeepEqual(final.risks, won.risks) {
			t.Fatalf("%s second=%v state=%s/%s edges=%v want %v", c.name, second, final.task.State, final.task.GateKind, final.edges, edges)
		}
	}
	t.Logf("%s: edges=%v second=%v", c.name, final.edges, second)
}

// TestTaskCommandVisibilitySingleStoreIntegration proves that a terminal
// task command that takes the task-operation lock after another terminal
// command of the same task committed is refused, even when the task row it
// reads still shows the state before that commit, and that the task holds
// one terminal transition, one merge bypass per head, and one final
// approval (req-task-lifecycle-and-queue AC-1.1 to AC-1.3;
// req-risk-based-review AC-8.7, AC-10.3; component-submission-merge
// invariant 66; component-persistence).
func TestTaskCommandVisibilitySingleStoreIntegration(t *testing.T) {
	f := newTerminalClaimFixture(t)
	realPlane := func() *taskops.Plane { return taskops.New(f.st) }
	stalePlane := func() *taskops.Plane { return taskops.New(f.stale) }
	bypassBy := func(actor string) *core.MergeBypass {
		return &core.MergeBypass{ForgeActor: actor, HeadSHA: "policy-head", MergeCommitSHA: "landed", RequiredHumanApprovals: 1, MissingHumanApprovals: 1, RequiredAgentReviews: 1, RecordedAgentReviews: 1}
	}
	finalBy := func(taskID, user string) *core.TaskApproval {
		return &core.TaskApproval{TaskID: taskID, Kind: core.TaskApprovalPerson, HeadSHA: "policy-head", ReviewRound: 1, UserID: user, Source: "merge"}
	}
	legacyMember := func(t *testing.T) (core.Task, string) {
		t.Helper()
		crate, err := f.st.CreateCrate(f.ctx, store.CrateInput{Name: "legacy-" + core.NewTaskID()})
		if err != nil {
			t.Fatal(err)
		}
		id := core.NewTaskID()
		task := core.Task{ID: id, Workspace: f.ws, Source: "api", Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
			SetupContract: config.PolicyContract{MaxBounces: 3}, Crate: &core.TaskCrate{ID: crate.ID}}
		if err := f.st.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		_, err = taskops.New(f.st).Perform(f.ctx, id, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
			PlanState: &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
			PlanVersion: &core.SpecVersion{Content: "## Intent\n\nLegacy.", Acceptance: []byte(`[]`), Decomposition: core.JSONPayload([]core.BlueprintDecompositionItem{
				{ID: "SUB-1", Repo: "conveyor", Summary: "First child"}, {ID: "SUB-2", Repo: "conveyor", Summary: "Second child", DependsOn: []string{"SUB-1"}},
			})}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.db.ExecContext(f.ctx, `INSERT INTO legacy_spec_gate_versions (workspace_id,task_id,spec_version) VALUES (?,?,?)`, f.ws, id, 1); err != nil {
			t.Fatal(err)
		}
		return task, crate.ID
	}
	approveLegacy := func(st *Store, taskID, crateID string) (store.CratePlanApprovalResult, error) {
		return taskops.ExecutePlanApproval(f.ctx, st, taskID, func(ctx context.Context, lease taskops.TaskLease) (store.CratePlanApprovalResult, error) {
			return st.ApproveCratePlanCommand(ctx, lease, store.CratePlanApprovalRequest{TaskID: taskID, CrateID: crateID,
				Intervention: core.Intervention{Action: core.InterventionApprove, ReasonCode: core.CratePlanApprovalReasonCode, Comment: "Batch approval."}})
		})
	}

	t.Run("CrateApprovalRejectsStaleMembership", func(t *testing.T) {
		task, crateID := legacyMember(t)
		f.view.capture(t, f.ctx, f.stale, task.ID)
		if _, err := f.st.ClearTaskCrate(f.ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		events, err := f.st.ListEvents(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		cleared := false
		for _, event := range events {
			if event.Kind == "task.crate_cleared" {
				cleared = true
			}
		}
		if !cleared {
			t.Fatal("missing crate-cleared event")
		}
		before := f.view.servedCount()
		f.view.arm(true)
		result, approvalErr := approveLegacy(f.stale, task.ID, crateID)
		f.view.arm(false)
		current, err := f.st.GetTask(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		latest, found, err := f.st.GetLatestSpecVersion(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		tasks, err := f.st.ListTasks(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		children := 0
		for _, child := range tasks {
			if child.ParentTaskID == task.ID {
				children++
			}
		}
		events, err = f.st.ListEvents(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		cleared = false
		approvedAfterClear := false
		for _, event := range events {
			if event.Kind == "task.crate_cleared" {
				cleared = true
			}
			if cleared && event.Kind == "spec.version_approved" {
				approvedAfterClear = true
			}
		}
		if approvalErr != nil || result.Approved || !found || latest.Approved || children != 0 || approvedAfterClear || current.TaskCrateID() != "" || f.view.servedCount() != before {
			t.Fatalf("result=%+v err=%v found=%t approved=%t children=%d approved_after_clear=%t crate=%q stale_replays=%d", result, approvalErr, found, latest.Approved, children, approvedAfterClear, current.TaskCrateID(), f.view.servedCount()-before)
		}
	})

	t.Run("CrateApprovalDependencyLockOrder", func(t *testing.T) {
		for range 8 {
			task, crateID := legacyMember(t)
			id := core.NewTaskID()
			other := core.Task{ID: id, Workspace: f.ws, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
			if err := f.st.CreateTask(f.ctx, other); err != nil {
				t.Fatal(err)
			}
			var approval store.CratePlanApprovalResult
			var dependency store.DependencyAdditionResult
			var approvalErr, dependencyErr error
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); <-start; approval, approvalErr = approveLegacy(f.st, task.ID, crateID) }()
			go func() {
				defer wg.Done()
				<-start
				dependency, dependencyErr = f.st.AddTaskDependency(f.ctx, store.DependencyAdditionRequest{TaskID: id, DependsOnTaskID: task.ID, Reason: "Requires parent", RequestID: "dependency-" + id})
			}()
			close(start)
			wg.Wait()
			if approvalErr != nil || dependencyErr != nil || !approval.Approved || !dependency.Added {
				t.Fatalf("approval=%+v err=%v dependency=%+v err=%v", approval, approvalErr, dependency, dependencyErr)
			}
		}
	})

	t.Run("FreshTaskDecisions", func(t *testing.T) {
		const expected = 33
		cases := visibilityCases()
		completed := 0
		defer func() { t.Logf("visibility rows completed=%d expected=%d", completed, expected) }()
		if len(cases) != expected {
			t.Fatalf("rows=%d want %d", len(cases), expected)
		}
		for _, c := range cases {
			t.Logf("checking %s", c.name)
			f.runVisibilityCase(t, c)
			completed++
		}
	})

	t.Run("StaleCompletionRecordsOneBypass", func(t *testing.T) {
		task := f.gatedTask(t)
		r := f.race(t, task.ID, mergeRecover(realPlane, task.ID, bypassBy("observer-first"), nil), mergeRecover(stalePlane, task.ID, bypassBy("observer-second"), nil))
		h := f.history(t, task.ID)
		succeeded := 1
		if r.second == nil {
			succeeded++
		}
		if succeeded != 1 || h.state != core.TaskMerged || len(h.bypasses) != 1 || h.transitions[string(core.TaskMerged)] != 1 {
			t.Fatalf("succeeded=%d state=%s bypasses=%d merged_transitions=%d second_err=%v", succeeded, h.state, len(h.bypasses), h.transitions[string(core.TaskMerged)], r.second)
		}
		requireTerminalRefusal(t, r.second, core.TaskMerged)
		if got := h.bypasses[0]; got.ForgeActor != "observer-first" || got.HeadSHA != "policy-head" || got.MissingHumanApprovals != 1 {
			t.Fatalf("bypass=%+v, want the winner's actor, head and shortfall", got)
		}
		if len(h.approvals) != 0 || h.events["work_order.cancelled"] != 0 {
			t.Fatalf("approvals=%+v cancelled_orders=%d", h.approvals, h.events["work_order.cancelled"])
		}
		if holder := f.holder(t, task.ID); holder != string(core.TaskMerged) {
			t.Fatalf("terminal claim holder=%q, want merged", holder)
		}
	})

	t.Run("StaleCompletionCreditsOneFinalApproval", func(t *testing.T) {
		task := f.gatedTask(t)
		r := f.race(t, task.ID, mergeRecover(realPlane, task.ID, nil, finalBy(task.ID, "usr-first")), mergeRecover(stalePlane, task.ID, nil, finalBy(task.ID, "usr-second")))
		h := f.history(t, task.ID)
		if r.second == nil || h.state != core.TaskMerged || h.transitions[string(core.TaskMerged)] != 1 || len(h.approvals) != 1 {
			t.Fatalf("second_err=%v state=%s merged_transitions=%d approvals=%+v", r.second, h.state, h.transitions[string(core.TaskMerged)], h.approvals)
		}
		requireTerminalRefusal(t, r.second, core.TaskMerged)
		if h.approvals[0].UserID != "usr-first" || len(h.bypasses) != 0 {
			t.Fatalf("approvals=%+v bypasses=%d, want only the winner's credit", h.approvals, len(h.bypasses))
		}
	})

	t.Run("StaleCloseReplays", func(t *testing.T) {
		cancel := func(plane func() *taskops.Plane, taskID, reason string) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := plane().Cancel(ctx, core.Intervention{TaskID: taskID, Action: core.InterventionCancel, ReasonCode: reason})
				return err
			}
		}
		reject := func(plane func() *taskops.Plane, taskID string) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := plane().Perform(ctx, taskID, taskops.Command{Kind: core.TaskInterventionReject, ProjectStages: true})
				return err
			}
		}
		for _, tc := range []struct {
			name          string
			first, second func(taskID string) func(context.Context) error
			terminalError bool
		}{
			{"CancelThenCancel", func(id string) func(context.Context) error { return cancel(realPlane, id, "first") }, func(id string) func(context.Context) error { return cancel(stalePlane, id, "second") }, true},
			{"RejectThenReject", func(id string) func(context.Context) error { return reject(realPlane, id) }, func(id string) func(context.Context) error { return reject(stalePlane, id) }, false},
			{"CancelThenMerge", func(id string) func(context.Context) error { return cancel(realPlane, id, "first") }, func(id string) func(context.Context) error {
				return mergeRecover(stalePlane, id, bypassBy("observer-late"), nil)
			}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				task := f.gatedTask(t)
				r := f.race(t, task.ID, tc.first(task.ID), tc.second(task.ID))
				h := f.history(t, task.ID)
				if r.second == nil || h.state != core.TaskClosed || h.transitions[string(core.TaskClosed)] != 1 || h.transitions[string(core.TaskMerged)] != 0 || len(h.bypasses) != 0 {
					t.Fatalf("second_err=%v state=%s closed_transitions=%d merged_transitions=%d bypasses=%d", r.second, h.state, h.transitions[string(core.TaskClosed)], h.transitions[string(core.TaskMerged)], len(h.bypasses))
				}
				if h.events["task.cancelled"] > 1 || h.events["intervention.cancel"] > 1 {
					t.Fatalf("cancel audit duplicated: %v", h.events)
				}
				if tc.terminalError {
					if !errors.Is(r.second, store.ErrTaskTerminal) {
						t.Fatalf("direct cancel refusal=%v, want ErrTaskTerminal", r.second)
					}
				} else {
					requireTerminalRefusal(t, r.second, core.TaskClosed)
				}
				if holder := f.holder(t, task.ID); holder != string(core.TaskClosed) {
					t.Fatalf("terminal claim holder=%q, want closed", holder)
				}
			})
		}
	})

	t.Run("FailedTerminalAttemptsLeaveNoClaim", func(t *testing.T) {
		task := f.gatedTask(t)
		// A refused payload fails before any write.
		refused := bypassBy(" ")
		if err := mergeRecover(stalePlane, task.ID, refused, nil)(f.ctx); err == nil {
			t.Fatal("a completion with an invalid bypass was accepted")
		}
		if holder := f.holder(t, task.ID); holder != "" {
			t.Fatalf("a refused completion left holder=%q", holder)
		}
		// A completion that fails after its claim was written rolls back
		// with the claim.
		report := f.view.failNextInsert("task.state_changed", taskTerminalKey(f.ws, task.ID))
		err := mergeRecover(stalePlane, task.ID, bypassBy("observer-rolled-back"), nil)(f.ctx)
		failed, holders := report()
		if !errors.Is(err, errInjectedFault) || !failed {
			t.Fatalf("faulted completion err=%v failed=%v", err, failed)
		}
		if !slices.Equal(holders, []string{string(core.TaskMerged)}) {
			t.Fatalf("holders written before the fault=%v, want the merged claim", holders)
		}
		if holder := f.holder(t, task.ID); holder != "" {
			t.Fatalf("a rolled-back completion left holder=%q", holder)
		}
		h := f.history(t, task.ID)
		if h.state != core.TaskAwaiting || len(h.bypasses) != 0 || h.transitions[string(core.TaskMerged)] != 0 {
			t.Fatalf("rolled-back completion left state=%s bypasses=%d", h.state, len(h.bypasses))
		}
		// The next legal completion succeeds and publishes the claim.
		if err := mergeRecover(realPlane, task.ID, bypassBy("observer-legal"), nil)(f.ctx); err != nil {
			t.Fatalf("legal completion after rollback: %v", err)
		}
		h = f.history(t, task.ID)
		if h.state != core.TaskMerged || len(h.bypasses) != 1 || h.bypasses[0].ForgeActor != "observer-legal" {
			t.Fatalf("legal completion state=%s bypasses=%+v", h.state, h.bypasses)
		}
		if holder := f.holder(t, task.ID); holder != string(core.TaskMerged) {
			t.Fatalf("legal completion holder=%q, want merged", holder)
		}
	})

	t.Run("NestedSideEffectLockOwnership", func(t *testing.T) {
		task := f.gatedTask(t)
		f.view.capture(t, f.ctx, f.stale, task.ID)
		// The completion runs inside a side-effect lock whose own
		// transaction rolls back; its claim commits with the command.
		err := f.st.WithTaskSideEffectLock(f.ctx, task.ID, func(inner context.Context) error {
			return mergeRecover(realPlane, task.ID, bypassBy("observer-nested"), nil)(inner)
		})
		if err != nil {
			t.Fatalf("nested completion: %v", err)
		}
		if holder := f.holder(t, task.ID); holder != string(core.TaskMerged) {
			t.Fatalf("nested completion holder=%q, want merged", holder)
		}
		f.view.arm(true)
		err = f.stale.WithTaskSideEffectLock(f.ctx, task.ID, func(inner context.Context) error {
			return mergeRecover(stalePlane, task.ID, bypassBy("observer-nested-stale"), nil)(inner)
		})
		f.view.arm(false)
		if f.view.servedCount() == 0 && err == nil {
			t.Fatal("the stale view served no read")
		}
		h := f.history(t, task.ID)
		if err == nil || len(h.bypasses) != 1 || h.transitions[string(core.TaskMerged)] != 1 {
			t.Fatalf("nested stale completion err=%v bypasses=%d merged_transitions=%d", err, len(h.bypasses), h.transitions[string(core.TaskMerged)])
		}
		requireTerminalRefusal(t, err, core.TaskMerged)
	})

	t.Run("TerminalBeforeClaimWithStaleView", func(t *testing.T) {
		// A task that ended before terminal claims existed has a terminal
		// row and an empty holder. A stale plain read must not reopen it.
		for _, terminal := range []core.TaskState{core.TaskMerged, core.TaskClosed} {
			t.Run(string(terminal), func(t *testing.T) {
				task := f.gatedTask(t)
				f.view.capture(t, f.ctx, f.stale, task.ID)
				if _, err := f.st.db.ExecContext(f.ctx, "UPDATE tasks SET state=?, gate_kind='' WHERE workspace_id=? AND id=?", string(terminal), f.ws, task.ID); err != nil {
					t.Fatal(err)
				}
				f.view.arm(true)
				mergeErr := mergeRecover(stalePlane, task.ID, bypassBy("observer-upgrade"), nil)(f.ctx)
				_, cancelErr := stalePlane().Cancel(f.ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionCancel, ReasonCode: "upgrade"})
				f.view.arm(false)
				h := f.history(t, task.ID)
				if mergeErr == nil || cancelErr == nil || h.state != terminal || len(h.bypasses) != 0 || h.transitions[string(core.TaskMerged)] != 0 || h.transitions[string(core.TaskClosed)] != 0 {
					t.Fatalf("pre-claim terminal task reopened: merge_err=%v cancel_err=%v state=%s bypasses=%d transitions=%v", mergeErr, cancelErr, h.state, len(h.bypasses), h.transitions)
				}
				requireTerminalRefusal(t, mergeErr, terminal)
				if !errors.Is(cancelErr, store.ErrTaskTerminal) {
					t.Fatalf("direct cancel refusal=%v, want ErrTaskTerminal", cancelErr)
				}
				if holder := f.holder(t, task.ID); holder != "" {
					t.Fatalf("a refusal wrote holder=%q", holder)
				}
			})
		}
	})

	t.Run("MalformedClaimIsRefused", func(t *testing.T) {
		task := f.gatedTask(t)
		f.setHolder(t, task.ID, "awaiting")
		mergeErr := mergeRecover(realPlane, task.ID, bypassBy("observer-malformed"), nil)(f.ctx)
		_, cancelErr := realPlane().Cancel(f.ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionCancel, ReasonCode: "malformed"})
		h := f.history(t, task.ID)
		if mergeErr == nil || cancelErr == nil || h.state != core.TaskAwaiting || len(h.bypasses) != 0 || h.transitions[string(core.TaskMerged)] != 0 || h.transitions[string(core.TaskClosed)] != 0 {
			t.Fatalf("malformed claim accepted: merge_err=%v cancel_err=%v state=%s bypasses=%d", mergeErr, cancelErr, h.state, len(h.bypasses))
		}
		var invalid *core.ErrInvalidTransition
		if errors.As(mergeErr, &invalid) || errors.Is(cancelErr, store.ErrTaskTerminal) || errors.As(cancelErr, &invalid) {
			t.Fatalf("malformed claim was treated as a terminal result: merge_err=%v cancel_err=%v", mergeErr, cancelErr)
		}
		if holder := f.holder(t, task.ID); holder != "awaiting" {
			t.Fatalf("a refusal rewrote holder=%q", holder)
		}
	})

	t.Run("MaterializeApprovedSpecVersionAtGateRejectsStaleGate", func(t *testing.T) {
		task, _ := legacyMember(t)
		if err := f.st.ApproveSpecVersion(f.ctx, task.ID, 1); err != nil {
			t.Fatal(err)
		}
		f.view.capture(t, f.ctx, f.stale, task.ID)
		if _, err := realPlane().Cancel(f.ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionCancel, ReasonCode: "closed-before-materialize"}); err != nil {
			t.Fatal(err)
		}
		before := f.view.servedCount()
		f.view.arm(true)
		children, materialized, err := f.stale.MaterializeApprovedSpecVersionAtGate(f.ctx, task.ID, 1)
		f.view.arm(false)
		current, getErr := f.st.GetTask(f.ctx, task.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		tasks, listErr := f.st.ListTasks(f.ctx)
		if listErr != nil {
			t.Fatal(listErr)
		}
		childCount := 0
		for _, candidate := range tasks {
			if candidate.ParentTaskID == task.ID {
				childCount++
			}
		}
		if err != nil || materialized || len(children) != 0 || childCount != 0 || current.State != core.TaskClosed || f.view.servedCount() != before {
			t.Fatalf("materialized=%t children=%d child_count=%d state=%s err=%v stale_replays=%d", materialized, len(children), childCount, current.State, err, f.view.servedCount()-before)
		}
	})

	t.Run("MaterializeApprovedSpecVersionAtGateDependencyLockOrder", func(t *testing.T) {
		for range 8 {
			task, _ := legacyMember(t)
			if err := f.st.ApproveSpecVersion(f.ctx, task.ID, 1); err != nil {
				t.Fatal(err)
			}
			id := core.NewTaskID()
			other := core.Task{ID: id, Workspace: f.ws, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
			if err := f.st.CreateTask(f.ctx, other); err != nil {
				t.Fatal(err)
			}
			var children []core.Task
			var materialized bool
			var dependency store.DependencyAdditionResult
			var materializeErr, dependencyErr error
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				children, materialized, materializeErr = f.st.MaterializeApprovedSpecVersionAtGate(f.ctx, task.ID, 1)
			}()
			go func() {
				defer wg.Done()
				<-start
				dependency, dependencyErr = f.st.AddTaskDependency(f.ctx, store.DependencyAdditionRequest{TaskID: id, DependsOnTaskID: task.ID, Reason: "Requires parent", RequestID: "dependency-" + id})
			}()
			close(start)
			wg.Wait()
			if materializeErr != nil || dependencyErr != nil || !materialized || len(children) == 0 || !dependency.Added {
				t.Fatalf("materialized=%t children=%d err=%v dependency=%+v err=%v", materialized, len(children), materializeErr, dependency, dependencyErr)
			}
		}
	})

	t.Run("AutoApproveSpecVersionIfUnapprovedRejectsStaleGate", func(t *testing.T) {
		id := core.NewTaskID()
		task := core.Task{
			ID:            id,
			Workspace:     f.ws,
			Source:        "api",
			Repo:          "conveyor",
			Title:         id,
			BaseBranch:    "main",
			Branch:        "conveyor/task-" + id,
			State:         core.TaskRunning,
			NextStage:     core.StageSpec,
			PlanState:     core.PlanNeeded,
			PolicyVersion: 1,
			CreatedAt:     time.Now().UTC().Truncate(time.Microsecond),
			SetupContract: config.PolicyContract{
				MaxBounces: 3,
				Risk:       &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()},
			},
		}
		if err := f.st.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := realPlane().Perform(f.ctx, id, taskops.Command{
			Kind:          core.TaskGateSpec,
			RecoveryStage: core.StageImplement,
			ProjectStages: true,
			PlanState:     &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
			PlanVersion:   &core.SpecVersion{Content: visibilityPlan, Acceptance: []byte(`[]`), Decomposition: []byte(`[]`)},
		}); err != nil {
			t.Fatal(err)
		}
		rating := core.RiskRating{
			TaskID:      id,
			Key:         "risk-1",
			Seq:         1,
			Source:      core.RiskSourceRiskAgent,
			Tier:        riskpolicy.TierLow,
			PlanVersion: 1,
			CreatedAt:   time.Now().UTC().Truncate(time.Microsecond),
		}
		rawRating, err := json.Marshal(rating)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.db.ExecContext(f.ctx, `INSERT INTO task_risk_ratings(workspace_id,task_id,rating_key,seq,source,tier,payload_json,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			f.ws, id, rating.Key, rating.Seq, string(rating.Source), string(rating.Tier), rawRating, rating.CreatedAt); err != nil {
			t.Fatal(err)
		}
		f.view.capture(t, f.ctx, f.stale, id)
		if _, err := realPlane().Cancel(f.ctx, core.Intervention{TaskID: id, Action: core.InterventionCancel, ReasonCode: "closed-before-auto-approve"}); err != nil {
			t.Fatal(err)
		}
		before := f.view.servedCount()
		f.view.arm(true)
		committed, approveErr := f.stale.AutoApproveSpecVersionIfUnapproved(f.ctx, id, 1, map[string]any{"source": "stale-test"})
		f.view.arm(false)
		current, getErr := f.st.GetTask(f.ctx, id)
		if getErr != nil {
			t.Fatal(getErr)
		}
		latest, found, specErr := f.st.GetLatestSpecVersion(f.ctx, id)
		if specErr != nil {
			t.Fatal(specErr)
		}
		events, listErr := f.st.ListEvents(f.ctx, id)
		if listErr != nil {
			t.Fatal(listErr)
		}
		autoApprovedEvent := false
		for _, event := range events {
			if event.Kind == "spec.version_approved" || event.Kind == "plan.auto_approved" {
				autoApprovedEvent = true
			}
		}
		if approveErr != nil || committed || !found || latest.Approved || autoApprovedEvent || current.State != core.TaskClosed || f.view.servedCount() != before {
			t.Fatalf("committed=%t found=%t approved=%t auto_approved_event=%t state=%s err=%v stale_replays=%d", committed, found, latest.Approved, autoApprovedEvent, current.State, approveErr, f.view.servedCount()-before)
		}
	})
}
