package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestPlanRiskWakeSingleStoreIntegration(t *testing.T) {
	st := integrationStore(t)
	ws := "plan-risk-wake-s2-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	cfg := &config.Config{
		Workspace: ws,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	enforcePolicy := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}

	t.Run("wakeTaskAfterRiskOrderTx enqueues a task at the plan gate", func(t *testing.T) {
		taskID := core.NewTaskID()
		task := core.Task{
			ID:         taskID,
			Workspace:  ws,
			Repo:       "conveyor",
			Title:      taskID,
			BaseBranch: "main",
			Branch:     "conveyor/task-" + taskID,
			State:      core.TaskQueued,
			PlanState:  core.PlanNeeded,
			NextStage:  core.StageSpec,
			SetupContract: config.PolicyContract{
				MaxBounces: 3,
				Risk:       &enforcePolicy,
			},
			CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := taskops.ExecuteSetupChange(ctx, st, taskID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{
				TaskID:    taskID,
				RequestID: core.NewTaskID(),
				Reason:    "attach plan",
				Plan:      "# Plan\n\n## Acceptance Criteria\n\n- AC-1: test wakeup.",
			})
		}); err != nil {
			t.Fatal(err)
		}

		// Drain any prior dispatch job by completing it so we isolate wakeTaskAfterRiskOrderTx.
		stream := logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), taskID)
		if existing, err := logqueue.Load(ctx, st.Log(), ws, stream); err == nil && existing.Active() {
			now := time.Now().UTC()
			if existing.State == logqueue.StateAvailable {
				claimPayload, _ := json.Marshal(map[string]any{"attempt": 1, "worker": "w", "claimed_at": now})
				_, _ = st.Log().Append(ctx, ws, stream, existing.Head, []eventlog.NewEvent{{Kind: logqueue.KindClaimed, ActorID: "w", ActorRole: "system", Payload: claimPayload, At: now}})
				existing, _ = logqueue.Load(ctx, st.Log(), ws, stream)
			}
			if existing.State == logqueue.StateRunning {
				donePayload, _ := json.Marshal(map[string]any{"attempt": existing.Attempt})
				_, _ = st.Log().Append(ctx, ws, stream, existing.Head, []eventlog.NewEvent{{Kind: logqueue.KindCompleted, ActorID: "w", ActorRole: "system", Payload: donePayload, At: now}})
			}
		}

		if drained, err := logqueue.Load(ctx, st.Log(), ws, stream); err != nil || drained.Active() {
			t.Fatalf("expected no active dispatch job before the rating, job=%+v err=%v", drained, err)
		}

		orders, err := st.ListTaskRiskOrders(ctx, taskID)
		if err != nil || len(orders) != 1 {
			t.Fatalf("expected 1 plan risk order, got=%d err=%v", len(orders), err)
		}
		orderID := orders[0].Order.ID
		claim := core.WorkOrderClaimIdentity{ClaimantID: "run:plan-risk", SessionID: "sess-" + orderID}
		if _, err := storetest.ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{
			ClaimantID: claim.ClaimantID, SessionID: claim.SessionID, ClientToken: "tok-" + orderID,
			Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
			return st.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{
				WorkOrderID: orderID,
				Claim:       claim,
				Tier:        riskpolicy.TierLow,
				Reason:      "low risk",
			})
		}); err != nil {
			t.Fatal(err)
		}

		job, err := logqueue.Load(ctx, st.Log(), ws, stream)
		if err != nil || !job.Active() {
			t.Fatalf("expected active dispatch job after risk order completion, job=%+v err=%v", job, err)
		}
	})
	t.Run("a failed read of the approval history repairs and approves nothing", func(t *testing.T) {
		person := store.WithActor(ctx, store.Actor{ID: store.UserActorID("usr-plan-approver"), Role: core.ActorUser})
		taskID := core.NewTaskID()
		if err := st.CreateTask(ctx, core.Task{
			ID: taskID, Workspace: ws, Repo: "conveyor", Title: taskID, BaseBranch: "main", Branch: "conveyor/task-" + taskID,
			State: core.TaskRunning, PlanState: core.PlanNeeded, NextStage: core.StageSpec, PolicyVersion: 1,
			SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &enforcePolicy}, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
			PlanState:   &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
			PlanVersion: &core.SpecVersion{Content: "# Plan\n\n- AC-1: read failure.", Acceptance: []byte(`[]`), Decomposition: []byte(`[]`)}}); err != nil {
			t.Fatal(err)
		}
		orders, err := st.ListTaskRiskOrders(ctx, taskID)
		if err != nil || len(orders) != 1 {
			t.Fatalf("expected 1 plan risk order, got=%d err=%v", len(orders), err)
		}
		if _, err := taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			order, _, err := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: orders[0].Order.ID, Reason: "cancelled"})
			return order, err
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.ApproveSpecVersion(person, taskID, 1); err != nil {
			t.Fatal(err)
		}
		stream := logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), taskID)
		load := func() logqueue.Job {
			t.Helper()
			job, err := logqueue.Load(ctx, st.Log(), ws, stream)
			if err != nil {
				t.Fatal(err)
			}
			return job
		}
		if job := load(); job.Active() {
			if _, err := st.Log().Append(ctx, ws, stream, job.Head, []eventlog.NewEvent{{Kind: logqueue.KindCompleted, Payload: []byte(`{}`), At: time.Now().UTC()}}); err != nil {
				t.Fatal(err)
			}
		}
		drained := load()
		if drained.Active() {
			t.Fatalf("dispatch job is still active: %+v", drained)
		}
		eventsBefore, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}

		failing, fault := planEvidenceFaultStore(t)
		fault.fail("SELECT payload_json FROM events_columnstore")
		if repaired, err := failing.ReconcileQueuedTasks(ctx); err == nil || repaired != 0 || !fault.matched() {
			t.Fatalf("reconcile repaired=%d err=%v matched=%t, want the read failure", repaired, err, fault.matched())
		}
		fault.fail("SELECT payload_json FROM events_columnstore")
		if err := failing.ApproveSpecVersion(person, taskID, 1); err == nil || !fault.matched() {
			t.Fatalf("approval err=%v matched=%t, want the read failure", err, fault.matched())
		}
		eventsAfter, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if job := load(); job.Active() || job.Head != drained.Head || len(eventsAfter) != len(eventsBefore) {
			t.Fatalf("a failed read changed the task: job=%+v events %d -> %d", job, len(eventsBefore), len(eventsAfter))
		}

		// The same acts succeed once the read works.
		fault.fail("")
		if err := failing.ApproveSpecVersion(person, taskID, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := failing.ReconcileQueuedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		if job := load(); !job.Active() {
			t.Fatalf("person-approved task got no dispatch job: %+v", job)
		}
	})
}

// planEvidenceFault fails each query whose SQL holds the fragment, as a lost
// connection would.
type planEvidenceFault struct {
	mu       sync.Mutex
	fragment string
	hits     int
}

func (f *planEvidenceFault) fail(fragment string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fragment, f.hits = fragment, 0
}

func (f *planEvidenceFault) matched() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits > 0
}

func (f *planEvidenceFault) check(query string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fragment == "" || !strings.Contains(query, f.fragment) {
		return nil
	}
	f.hits++
	return errors.New("injected plan approval read failure")
}

type planEvidenceFaultConnector struct {
	driver.Connector
	fault *planEvidenceFault
}

func (c planEvidenceFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &planEvidenceFaultConn{recordingConn: &recordingConn{Conn: conn, recorder: &selectedBytesRecorder{}}, fault: c.fault}, nil
}

type planEvidenceFaultConn struct {
	*recordingConn
	fault *planEvidenceFault
}

func (c *planEvidenceFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.fault.check(query); err != nil {
		return nil, err
	}
	return c.recordingConn.QueryContext(ctx, query, args)
}

func (c *planEvidenceFaultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.fault.check(query); err != nil {
		return nil, err
	}
	return c.recordingConn.PrepareContext(ctx, query)
}

// planEvidenceFaultStore opens a second store on the shared database whose
// connections can fail one read.
func planEvidenceFaultStore(t *testing.T) (*Store, *planEvidenceFault) {
	t.Helper()
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	fault := &planEvidenceFault{}
	db := sql.OpenDB(planEvidenceFaultConnector{Connector: connector, fault: fault})
	t.Cleanup(func() { _ = db.Close() })
	return &Store{db: db, log: s2log.New(db)}, fault
}
