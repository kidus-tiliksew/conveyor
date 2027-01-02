package postgres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestPlanAutoApproveAndWakeupPostgresIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	root := store.WithActor(t.Context(), store.SystemActor())
	st, err := Open(root, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ws := "plan-auto-approve-pg-" + core.NewTaskID()
	ctx := store.WithWorkspace(root, ws)
	cfg := &config.Config{
		Workspace: ws,
		Repos:     []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}},
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	enforcePolicy := riskpolicy.Policy{
		Mode: riskpolicy.ModeEnforce,
		Tiers: riskpolicy.Table{
			Low:    riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 0, AutoApprovePlan: true},
			Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1, AutoApprovePlan: false},
			High:   riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 2, AutoApprovePlan: false},
		},
	}

	t.Run("wakeTaskAfterRiskOrderTx enqueues GateKindPlanApproval and AutoApproveSpecVersionIfUnapproved commits once", func(t *testing.T) {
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
			return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{Pause: true,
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

		committed, err := st.AutoApproveSpecVersionIfUnapproved(ctx, taskID, 1, map[string]any{
			"plan_version": 1,
			"tier":         "low",
			"policy":       "auto_approve_plan",
		})
		if err != nil || !committed {
			t.Fatalf("expected first AutoApproveSpecVersionIfUnapproved to commit, committed=%v err=%v", committed, err)
		}
		committedAgain, err := st.AutoApproveSpecVersionIfUnapproved(ctx, taskID, 1, map[string]any{
			"plan_version": 1,
			"tier":         "low",
			"policy":       "auto_approve_plan",
		})
		if err != nil || committedAgain {
			t.Fatalf("expected second AutoApproveSpecVersionIfUnapproved to be a no-op, committed=%v err=%v", committedAgain, err)
		}

		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		var specApproved, autoApproved int
		for _, ev := range events {
			if ev.Kind == "spec.version_approved" {
				specApproved++
			}
			if ev.Kind == "plan.auto_approved" {
				autoApproved++
				var payload map[string]any
				_ = json.Unmarshal(ev.Payload, &payload)
				if payload["policy"] != "auto_approve_plan" {
					t.Fatalf("unexpected plan.auto_approved payload: %+v", payload)
				}
			}
		}
		if specApproved != 1 || autoApproved != 1 {
			t.Fatalf("expected 1 spec.version_approved and 1 plan.auto_approved, got spec=%d auto=%d", specApproved, autoApproved)
		}
	})
}
