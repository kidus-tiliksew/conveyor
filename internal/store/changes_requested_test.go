package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestUserRequestChangesPendingClearsOnNextImplementClaim(t *testing.T) {
	bounce := core.Event{Kind: "pipeline.bounced", Payload: core.JSONPayload(map[string]string{"source": UserRequestChangesSource})}
	reviewClaim := core.Event{Kind: "work_order.claimed", Payload: core.JSONPayload(core.WorkOrder{Stage: core.StageReview, ClaimantID: "reviewer"})}
	workerClaim := core.Event{Kind: "work_order.claimed", Payload: core.JSONPayload(core.WorkOrder{Stage: core.StageImplement, ClaimantID: "worker-1"})}
	runClaim := core.Event{Kind: "work_order.claimed", Payload: core.JSONPayload(core.WorkOrder{Stage: core.StageImplement, ClaimantID: core.TaskRunClaimantID("user-1")})}

	if !UserRequestChangesPending([]core.Event{bounce, reviewClaim}) {
		t.Fatal("review claims must not clear the bounced implement marker")
	}
	// Whoever claims the re-queued implement order clears the marker: a user
	// bounce re-queues an ordinary eligible order (DEC-125(3)).
	if UserRequestChangesPending([]core.Event{bounce, reviewClaim, workerClaim}) {
		t.Fatal("the next worker implement claim must clear the marker")
	}
	if UserRequestChangesPending([]core.Event{runClaim, bounce, runClaim}) {
		t.Fatal("the next run implement claim must clear the marker")
	}
}

func TestFrozenReviewPolicySummaryForEmptySeatList(t *testing.T) {
	summary := FrozenReviewPolicySummaryFor(config.PolicyContract{
		MaxBounces: 2,
		Review: config.ReviewPanel{
			FailFast: true,
			Seats:    []config.ReviewSeat{},
		},
	})
	if summary == nil || summary.ReviewSeatMin != 1 {
		t.Fatalf("expected effective minimum 1 for empty frozen seat list, got %+v", summary)
	}
}

func TestPlanChangesRequestedPrioritizesRejectingSeatFeedback(t *testing.T) {
	approveFeedback := strings.Repeat("A", 600)
	rejectFeedback := "critical nil dereference in handler"
	plan := PlanChangesRequested(ChangesRequestedInput{
		TaskID: "t1", JobID: "j1", ActorID: "review:round:1", ActorRole: core.ActorAgent,
		ReasonCode: "panel_changes_requested",
		Feedback:   "Seat 1 (m1, exact): " + approveFeedback + "\nSeat 2 (m2, exact): " + rejectFeedback,
		Source:     "mcp-review-panel",
		Count:      2, Window: 2, MaxBounces: 2, ReviewRound: 1,
		Reviews: []completedReview{
			{ReviewSeat: 1, RequiredModel: "m1", ModelEnforcement: "exact", Verdict: "approve", Feedback: approveFeedback},
			{ReviewSeat: 2, RequiredModel: "m2", ModelEnforcement: "exact", Verdict: "changes_requested", Feedback: rejectFeedback},
		},
		EnforceLimit: true,
	})
	limitEvent := plan.Events[len(plan.Events)-1]
	var payload struct {
		Feedback string `json:"feedback"`
	}
	if err := json.Unmarshal(limitEvent.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Feedback, rejectFeedback) {
		t.Fatalf("expected rejecting-seat feedback to be preserved before truncation, got %q", payload.Feedback)
	}
	if len([]rune(payload.Feedback)) > 512 {
		t.Fatalf("expected truncated feedback <= 512 runes, got %d", len([]rune(payload.Feedback)))
	}
}
