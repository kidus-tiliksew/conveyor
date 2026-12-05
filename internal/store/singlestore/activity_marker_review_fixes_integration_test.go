package singlestore

import (
	"context"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestAuditAndMembershipRefreshActivityMarkerIntegration(t *testing.T) {
	st := integrationStore(t)
	ws := "marker-writers-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Markers", Email: "owner@example.test", DisplayName: "Owner"}, "marker-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "marker-token")
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if _, err = st.GrantWorkspaceRole(ownerCtx, owner.Email, ws, core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	member, err := st.ProvisionIdentityUser(ownerCtx, "member@example.test", "Member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.GrantWorkspaceRole(ownerCtx, member.Email, ws, core.WorkspaceRoleExecutor); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	audited := core.Task{ID: "audit-" + core.NewTaskID(), Workspace: ws, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/audit-marker", Title: "audit", State: core.TaskQueued, CreatedAt: now}
	assigned := core.Task{ID: "assign-" + core.NewTaskID(), Workspace: ws, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/assign-marker", Title: "assign", State: core.TaskQueued, CreatedAt: now}
	if err = st.CreateTask(ctx, audited); err != nil {
		t.Fatal(err)
	}
	if err = st.CreateTask(ctx, assigned); err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.New(st).SetAssignee(ownerCtx, assigned.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.AuditTask(ctx, audited.ID, "monitor.audited", map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	if err = st.RevokeWorkspaceRole(ownerCtx, member.ID, ws); err != nil {
		t.Fatal(err)
	}
	assertMarkerMatchesLedger(t, st, ctx, audited.ID)
	assertMarkerMatchesLedger(t, st, ctx, assigned.ID)
}

func TestMixedStageCompletionAndJobUpdateRefreshMarkersIntegration(t *testing.T) {
	st := integrationStore(t)
	ws := "marker-stages-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	record := riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	task := core.Task{ID: taskID, Workspace: ws, Repo: "conveyor", Title: taskID, BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskQueued, NextStage: core.StageImplement, RecoveryStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &record, StageTimeouts: config.PolicyStageTimeouts{Spec: "30m", Implement: "4h", Verify: "1h", Review: "45m"}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	implementID := taskID + "-implement"
	if err := st.CreateJob(ctx, core.Job{ID: implementID, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := storetest.CreateWorkOrder(ctx, st, core.WorkOrder{ID: implementID, TaskID: taskID, JobID: implementID, Stage: core.StageImplement, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(ctx, st, implementID, core.WorkOrderClaim{ClaimantID: "run:implementer", SessionID: "implement-session", ClientToken: "implement-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	risk, err := taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		order, made, err := st.CreateRiskOrderCommand(ctx, lease, store.RiskOrderCreateRequest{TaskID: taskID, Subject: core.RiskOrderSubject{HeadSHA: "head-1", BaseSHA: "base-1"}})
		if err == nil && !made {
			err = errRiskNotCreated
		}
		return order, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.ClaimWorkOrder(ctx, st, risk.ID, core.WorkOrderClaim{ClaimantID: "run:risk-agent", SessionID: "risk-session", ClientToken: "risk-token", Agent: "omp", Model: "model", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
		return st.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: risk.ID, Claim: core.WorkOrderClaimIdentity{ClaimantID: "run:risk-agent", SessionID: "risk-session"}, Tier: riskpolicy.TierLow, Reason: "low"})
	}); err != nil {
		t.Fatal(err)
	}
	var claimStage string
	if err = st.db.QueryRowContext(ctx, `SELECT latest_claim_stage FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&claimStage); err != nil {
		t.Fatal(err)
	}
	if claimStage != string(core.StageImplement) {
		t.Fatalf("latest_claim_stage=%q, want implement", claimStage)
	}
	later := time.Now().UTC().Add(time.Minute)
	if err = st.UpdateJob(ctx, core.Job{ID: implementID, TaskID: taskID, Stage: core.StageImplement, State: core.JobRunning, StartedAt: later}); err != nil {
		t.Fatal(err)
	}
	var jobStage string
	if err = st.db.QueryRowContext(ctx, `SELECT latest_job_stage FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&jobStage); err != nil {
		t.Fatal(err)
	}
	if jobStage != string(core.StageImplement) {
		t.Fatalf("latest_job_stage=%q, want implement", jobStage)
	}
}

func assertMarkerMatchesLedger(t *testing.T, st *Store, ctx context.Context, taskID string) {
	t.Helper()
	ws := documentWorkspace(ctx)
	var eventAt time.Time
	var eventID int64
	if err := st.db.QueryRowContext(ctx, `SELECT at, id FROM events_columnstore WHERE workspace_id=? AND task_id=? ORDER BY at DESC, id DESC LIMIT 1`, ws, taskID).Scan(&eventAt, &eventID); err != nil {
		t.Fatal(err)
	}
	var markAt time.Time
	var markID int64
	if err := st.db.QueryRowContext(ctx, `SELECT last_event_at, last_event_id FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&markAt, &markID); err != nil {
		t.Fatal(err)
	}
	if !markAt.Equal(eventAt) || markID != eventID {
		t.Fatalf("task %s marker (%s, %d) != ledger (%s, %d)", taskID, markAt, markID, eventAt, eventID)
	}
}

var errRiskNotCreated = errString("risk order was not created")

type errString string

func (e errString) Error() string { return string(e) }
