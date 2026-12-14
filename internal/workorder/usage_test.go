package workorder

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

func TestReportUsageOnCompletedWorkOrderSameSession(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "usage-completed", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}
	job := core.Job{ID: task.ID + "-plan-1", TaskID: task.ID, Stage: core.StageSpec, State: core.JobRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageSpec, Model: "auto"}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
		SessionID: "sess-1", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed.State = core.WorkOrderCompleted
	if err := storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitSpec); err != nil {
		t.Fatal(err)
	}

	svc := &Service{Store: st}
	ownerCtx := WithCallerClaimant(ctx, core.TaskRunClaimantID("owner"))
	cost := 0.42
	updated, err := svc.ReportUsage(ownerCtx, job.ID, "sess-1", UsageReport{
		TokensIn:         12000,
		TokensOut:        3400,
		CacheReadTokens:  80000,
		CacheWriteTokens: 5000,
		CostUSD:          &cost,
		Model:            "claude-opus-4-6",
	})
	if err != nil {
		t.Fatalf("ReportUsage on completed order failed: %v", err)
	}
	if updated.TokensIn != 12000 || updated.TokensOut != 3400 || updated.CacheReadTokens != 80000 || updated.CacheWriteTokens != 5000 || updated.CostUSD != 0.42 || updated.Model != "claude-opus-4-6" || !updated.UsageReported {
		t.Fatalf("unexpected updated order: %+v", updated)
	}
	storedJob, ok, err := st.GetLatestJob(ctx, task.ID)
	if err != nil || !ok {
		t.Fatalf("GetLatestJob ok=%v err=%v", ok, err)
	}
	if storedJob.TokensIn != 12000 || storedJob.TokensOut != 3400 || storedJob.CacheReadTokens != 80000 || storedJob.CacheWriteTokens != 5000 || storedJob.CostUSD == nil || *storedJob.CostUSD != 0.42 {
		t.Fatalf("unexpected stored job: %+v", storedJob)
	}

	// Wrong session must still be refused on a completed order.
	if _, err := svc.ReportUsage(ownerCtx, job.ID, "other-sess", UsageReport{TokensIn: 1, TokensOut: 1}); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("expected another session error, got %v", err)
	}

	// Wrong claimant with matching session must still be refused.
	otherOwnerCtx := WithCallerClaimant(ctx, core.TaskRunClaimantID("other-owner"))
	if _, err := svc.ReportUsage(otherOwnerCtx, job.ID, "sess-1", UsageReport{TokensIn: 1, TokensOut: 1}); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("expected ErrWorkOrderClaimUnauthorized, got %v", err)
	}
}

func TestReportUsageRejectsCancelledAndNegative(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "usage-cancelled", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}
	job := core.Job{ID: task.ID + "-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
		SessionID: "sess-1", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st}
	ownerCtx := WithCallerClaimant(ctx, core.TaskRunClaimantID("owner"))
	negCost := -0.01
	if _, err := svc.ReportUsage(ownerCtx, job.ID, "sess-1", UsageReport{TokensIn: 10, TokensOut: 5, CostUSD: &negCost}); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("expected negative cost error, got %v", err)
	}
	if _, err := svc.ReportUsage(ownerCtx, job.ID, "sess-1", UsageReport{TokensIn: 10, TokensOut: 5, CacheReadTokens: -1}); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("expected negative cache_read error, got %v", err)
	}

	claimed.State = core.WorkOrderCancelled
	if err := storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdCancel); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReportUsage(ownerCtx, job.ID, "sess-1", UsageReport{TokensIn: 10, TokensOut: 5}); !errors.Is(err, store.ErrWorkOrderCancelled) {
		t.Fatalf("expected ErrWorkOrderCancelled, got %v", err)
	}
}
