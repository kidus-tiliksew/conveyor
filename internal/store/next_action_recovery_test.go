package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// Only the AR-3 exhaustion reason is automatic-recovery exhaustion. An
// identical-failure suppression has an entry for its recovery count alone and
// is its own stall, and an order with neither is absent from the map
// (req-bounded-automatic-recovery REQ-2, REQ-5).
func TestAutomaticRecoveryForProjectsOnlyTheLedger(t *testing.T) {
	now := time.Now().UTC()
	next := now.Add(time.Minute)
	orders := []core.WorkOrder{
		{ID: "scheduled", State: core.WorkOrderTimedOut, AutomaticRecoveryCount: 1, NextAutomaticRecoveryAt: next},
		{ID: "exhausted", State: core.WorkOrderTimedOut, RetrySuppressed: true, RetrySuppressionReason: core.AutomaticRecoveryExhaustedReason, AutomaticRecoveryCount: 2},
		{ID: "identical", State: core.WorkOrderQueued, RetrySuppressed: true, RetrySuppressionReason: core.IdenticalFailureSuppressionReason, AutomaticRecoveryCount: 1},
		{ID: "plain", State: core.WorkOrderQueued},
	}
	got := store.AutomaticRecoveryFor(orders)
	if len(got) != 3 {
		t.Fatalf("entries = %+v, want scheduled, exhausted and identical only", got)
	}
	if rec := got["scheduled"]; rec.NextAt == nil || !rec.NextAt.Equal(next) || rec.Exhausted || rec.Attempt != 2 || rec.Count != 1 {
		t.Fatalf("scheduled = %+v", rec)
	}
	if rec := got["exhausted"]; !rec.Exhausted || rec.NextAt != nil || rec.Count != 2 || rec.Attempt != 0 {
		t.Fatalf("exhausted = %+v", rec)
	}
	if rec := got["identical"]; rec.Exhausted || rec.NextAt != nil || rec.Count != 1 || rec.Attempt != 0 {
		t.Fatalf("identical = %+v", rec)
	}
	task := core.Task{State: core.TaskRunning}
	for id, want := range map[string]string{"identical": nextaction.StallIdenticalFailure, "exhausted": nextaction.StallAutomaticRecoveryExhausted} {
		var order []core.WorkOrder
		for _, candidate := range orders {
			if candidate.ID == id {
				order = append(order, candidate)
			}
		}
		hit := nextaction.Stall(task, order, got, nil, now)
		if hit == nil || hit.Reason != want {
			t.Fatalf("%s stall = %+v, want %s", id, hit, want)
		}
	}
}

// ReadNextAction states the count that the order's own ledger holds, through
// the store path and not a fabricated projection
// (req-bounded-automatic-recovery REQ-5).
func TestReadRecoveryStop(t *testing.T) {
	for _, tc := range []struct {
		name, reason, stall, summary string
		count                        int
	}{
		{"exhausted", core.AutomaticRecoveryExhaustedReason, nextaction.StallAutomaticRecoveryExhausted, "Automatic recovery stopped after 2 recoveries. Last failure: the build failed.", 2},
		{"identical", core.IdenticalFailureSuppressionReason, nextaction.StallIdenticalFailure, "The same failure happened again: the build failed.", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithActor(store.WithWorkspace(context.Background(), "demo"), store.Actor{ID: "user:owner", Role: core.ActorUser})
			st := store.NewMemory()
			now := time.Now().UTC()
			task := core.Task{ID: "stopped", Workspace: "demo", Repo: "app", Branch: "conveyor/task-stopped", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			order := core.WorkOrder{ID: "stopped-implement-1", JobID: "stopped-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
				CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), RetrySuppressed: true, RetrySuppressionReason: tc.reason,
				AutomaticRecoveryCount: tc.count, AutomaticRetryCount: 7, LastFailureMessage: "the build failed"}
			if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: order.Stage, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			if err := storetest.CreateWorkOrder(ctx, st, order); err != nil {
				t.Fatal(err)
			}
			got, err := store.ReadNextAction(ctx, st, task.ID, store.NextActionOptions{Now: now, Capabilities: map[core.Capability]bool{core.CapabilityRecoverWork: true}})
			if err != nil {
				t.Fatal(err)
			}
			if got.Details.StallReason != tc.stall || got.Summary != tc.summary {
				t.Fatalf("next action %q %q, want %q %q", got.Details.StallReason, got.Summary, tc.stall, tc.summary)
			}
			if got.Details.RecoveryCount == nil || *got.Details.RecoveryCount != tc.count || got.Details.LastFailure == nil || *got.Details.LastFailure != "the build failed" {
				t.Fatalf("details = %v / %v, want %d and the failure", got.Details.RecoveryCount, got.Details.LastFailure, tc.count)
			}
		})
	}
}
