package storetest

import (
	"encoding/json"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runCommandRefusals(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	before, err := st.ListEvents(ctx, order.TaskID)
	requireOK(t, err)
	refused := func(_ any, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("command accepted an unowned task lease")
		}
	}
	lease := taskops.TaskLease{}
	refused(st.ApplyTaskCommand(ctx, lease, order.TaskID, taskops.Command{Kind: core.TaskCancel}))
	enabled := true
	refused(st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: order.TaskID, RequestID: "policy", Reason: "fixture", Policy: &store.TaskPolicyChange{VerifyStage: &enabled}}))
	refused(st.CreateConflictFixCommand(ctx, lease, store.ConflictFixRequest{TaskID: order.TaskID}))
	refused(st.RequestChangesCommand(ctx, lease, taskops.RequestChanges{TaskID: order.TaskID, Feedback: "fixture"}))
	refused(st.CancelPlanRevisionWorkOrderCommand(ctx, lease, order.ID, "absent-attempt"))
	if err := st.CreateIntervention(ctx, core.Intervention{TaskID: order.TaskID, Action: "invalid"}); err == nil {
		t.Fatal("invalid intervention accepted")
	}
	if _, err := st.RemoveTaskDependency(ctx, store.DependencyRemovalRequest{TaskID: order.TaskID, DependsOnTaskID: "absent", RequestID: "remove", Reason: "fixture"}); err == nil {
		t.Fatal("missing dependency removal accepted")
	}
	after, err := st.ListEvents(ctx, order.TaskID)
	requireOK(t, err)
	if len(after) != len(before) {
		t.Fatal("refused command appended a partial event")
	}
	current, err := st.GetTask(ctx, order.TaskID)
	requireOK(t, err)
	if current.State != core.TaskRunning {
		t.Fatal("refused command changed task state")
	}
}

func runApprovalRefresh(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := newAggregateTask(t, x)
	requireOK(t, st.BindTaskApproval(ctx, task.ID, "approved-head"))
	changed, err := st.MarkTaskApprovalStale(ctx, task.ID, "approved-head", "new-head", "delta", "head advanced")
	requireOK(t, err)
	if !changed {
		t.Fatal("head advance did not invalidate approval")
	}
	requireOK(t, st.AdvanceTaskRefreshHead(ctx, task.ID, "newest-head"))
	requireOK(t, st.SkipTaskRefresh(ctx, task.ID, "newest-head", "fixture explicit skip"))
	current, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if current.ApprovalStale {
		t.Fatal("explicit refresh skip retained stale approval")
	}
	runRefreshExemptionCleared(t, x)
}

// runRefreshExemptionCleared proves that the write which moves a refresh to an
// implementation head also ends the clean-rebase exemption of the recorded
// head, that a head submitted again ends it too, and that every other scope
// stays (req-review-gates-evidence AC-4.4).
func runRefreshExemptionCleared(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	for _, tc := range []struct {
		name, scope, head, want string
		events                  int
	}{
		{"replacement head", config.RefreshReviewNone, "h3", config.RefreshReviewFull, 1},
		{"same head submitted again", config.RefreshReviewNone, "h2", config.RefreshReviewFull, 1},
		{"delta replacement head", config.RefreshReviewDelta, "h3", config.RefreshReviewDelta, 1},
		{"delta same head", config.RefreshReviewDelta, "h2", config.RefreshReviewDelta, 0},
	} {
		task := newAggregateTask(t, x)
		requireOK(t, st.BindTaskApproval(ctx, task.ID, "h1"))
		_, err := st.MarkTaskApprovalStale(ctx, task.ID, "h1", "h2", tc.scope, "head-changed")
		requireOK(t, err)
		requireOK(t, st.AdvanceTaskRefreshHead(ctx, task.ID, tc.head))
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if !current.ApprovalStale || current.RefreshBaselineSHA != "h1" || current.RefreshHeadSHA != tc.head || current.ReviewedHeadSHA != tc.head || current.RefreshReviewScope != tc.want {
			t.Fatalf("%s: task=%+v, want head %s at scope %s", tc.name, current, tc.head, tc.want)
		}
		events, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		advanced := 0
		for _, event := range events {
			if event.Kind != "review.refresh_head_advanced" {
				continue
			}
			advanced++
			var payload struct {
				Scope string `json:"review_scope"`
			}
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			if payload.Scope != tc.want {
				t.Fatalf("%s: event scope=%q, want %q", tc.name, payload.Scope, tc.want)
			}
		}
		if advanced != tc.events {
			t.Fatalf("%s: advance events=%d, want %d", tc.name, advanced, tc.events)
		}
	}
}
