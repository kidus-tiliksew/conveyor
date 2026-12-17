package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
)

// AtMergeGate reports whether the task's chronologically newest
// task.state_changed event, the maximum (at, id) tuple, is the merge gate. The
// task detail projection and every backend's RequestChangesCommand share this
// selection, so slice order and numeric ID order never decide recency
// (component-persistence; DEC-39).
func AtMergeGate(task core.Task, events []core.Event) bool {
	if task.State != core.TaskAwaiting || task.RecoveryStage != core.StageImplement {
		return false
	}
	latest, ok := LatestTaskEvent(events, "task.state_changed")
	if !ok {
		return false
	}
	command, ok := TaskStateChangedCommand(latest)
	return ok && command == core.TaskGateMerge
}

func UserRequestChangesPending(events []core.Event) bool {
	pending := false
	for _, event := range events {
		switch event.Kind {
		case "pipeline.bounced":
			if userRequestChangesBounce(event) {
				pending = true
			}
		case "work_order.claimed":
			var order core.WorkOrder
			if json.Unmarshal(event.Payload, &order) == nil && order.Stage == core.StageImplement {
				pending = false
			}
		}
	}
	return pending
}

// userRequestChangesBounce reports whether a pipeline.bounced event decodes
// with the user-request-changes source.
func userRequestChangesBounce(event core.Event) bool {
	var payload struct {
		Source string `json:"source"`
	}
	return json.Unmarshal(event.Payload, &payload) == nil && payload.Source == UserRequestChangesSource
}

const (
	UserRequestChangesReason = "user-request-changes"
	UserRequestChangesSource = "user-request-changes"
)

// ChangesRequestedInput is the backend-neutral bounce contract shared by
// review-panel verdict aggregation and the merge-gate user command. Backends
// persist this plan inside their own serialized transaction.
type ChangesRequestedInput struct {
	TaskID       string
	JobID        string
	ActorID      string
	ActorRole    core.ActorRole
	ReasonCode   string
	Feedback     string
	Source       string
	Count        int
	Window       int
	MaxBounces   int
	ReviewRound  int
	Reviews      any
	ReviewPolicy *nextaction.FrozenReviewPolicySummary
	Requeue      core.TaskCommand
	EnforceLimit bool
	At           time.Time
}

// FrozenReviewPolicySummaryFor returns a summary of contract's effective frozen
// review policy, or nil when the contract carries no frozen policy.
func FrozenReviewPolicySummaryFor(contract config.PolicyContract) *nextaction.FrozenReviewPolicySummary {
	if !contract.HasFrozenPolicy() {
		return nil
	}
	return &nextaction.FrozenReviewPolicySummary{
		LaterRoundReview: contract.LaterRoundReviewScope(),
		RefreshReview:    contract.RefreshReview,
		FailFast:         contract.Review.FailFast,
		MaxBounces:       contract.MaxBounces,
		DistinctModels:   contract.Review.DistinctModels,
		ReviewSeatMin:    ReviewSeatMinimum(contract, 0),
	}
}

func boundedEscalationFeedback(feedback string) string {
	trimmed := strings.TrimSpace(feedback)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	const limit = 512
	if len(runes) <= limit {
		return trimmed
	}
	return string(runes[:limit-3]) + "..."
}

func prioritizedEscalationFeedback(input ChangesRequestedInput) string {
	if input.Reviews == nil {
		return boundedEscalationFeedback(input.Feedback)
	}
	raw, err := json.Marshal(input.Reviews)
	if err != nil {
		return boundedEscalationFeedback(input.Feedback)
	}
	var reviews []struct {
		Verdict          string `json:"verdict"`
		Feedback         string `json:"feedback"`
		ReviewSeat       int    `json:"review_seat"`
		RequiredModel    string `json:"required_model"`
		ModelEnforcement string `json:"model_enforcement"`
	}
	if json.Unmarshal(raw, &reviews) != nil || len(reviews) == 0 {
		return boundedEscalationFeedback(input.Feedback)
	}
	formatSeat := func(r struct {
		Verdict          string `json:"verdict"`
		Feedback         string `json:"feedback"`
		ReviewSeat       int    `json:"review_seat"`
		RequiredModel    string `json:"required_model"`
		ModelEnforcement string `json:"model_enforcement"`
	}) string {
		fb := strings.TrimSpace(r.Feedback)
		if fb == "" {
			return ""
		}
		if r.ReviewSeat > 0 {
			return fmt.Sprintf("Seat %d (%s, %s): %s", r.ReviewSeat, r.RequiredModel, r.ModelEnforcement, fb)
		}
		return fb
	}
	var rejecting, other []string
	for _, r := range reviews {
		line := formatSeat(r)
		if line == "" {
			continue
		}
		if strings.TrimSpace(r.Verdict) == "changes_requested" {
			rejecting = append(rejecting, line)
		} else {
			other = append(other, line)
		}
	}
	if len(rejecting) == 0 {
		return boundedEscalationFeedback(input.Feedback)
	}
	combined := append(rejecting, other...)
	return boundedEscalationFeedback(strings.Join(combined, "\n"))
}

type ChangesRequestedPlan struct {
	Intervention core.Intervention
	Events       []core.Event
	Command      core.TaskCommand
	NextStage    core.Stage
	Recovery     core.Stage
}

func PlanChangesRequested(input ChangesRequestedInput) ChangesRequestedPlan {
	if input.At.IsZero() {
		input.At = time.Now().UTC()
	}
	payload := map[string]any{
		"from": "review", "to": "implement", "reason_code": input.ReasonCode,
		"feedback": input.Feedback, "count": input.Count, "source": input.Source,
	}
	redirectPayload := map[string]any{"reason_code": input.ReasonCode, "comment": input.Feedback}
	if input.ReviewRound > 0 {
		payload["review_round"] = input.ReviewRound
		redirectPayload["review_round"] = input.ReviewRound
	}
	if input.Reviews != nil {
		payload["reviews"] = input.Reviews
		redirectPayload["reviews"] = input.Reviews
	}
	plan := ChangesRequestedPlan{
		Intervention: core.Intervention{
			TaskID: input.TaskID, JobID: input.JobID, ActorID: input.ActorID,
			ActorRole: input.ActorRole, Action: core.InterventionRedirect,
			ReasonCode: input.ReasonCode, Comment: input.Feedback, At: input.At,
		},
		Events: []core.Event{
			{TaskID: input.TaskID, JobID: input.JobID, Kind: "intervention.redirect", ActorID: input.ActorID, ActorRole: input.ActorRole, Payload: core.JSONPayload(redirectPayload), At: input.At},
			{TaskID: input.TaskID, JobID: input.JobID, Kind: "pipeline.bounced", ActorID: input.ActorID, ActorRole: input.ActorRole, Payload: core.JSONPayload(payload), At: input.At},
		},
		Command: input.Requeue, NextStage: core.StageImplement,
	}
	if input.EnforceLimit && input.Window >= input.MaxBounces {
		plan.Command, plan.NextStage, plan.Recovery = core.TaskStageBounceLimit, "", core.StageImplement
		limitPayload := map[string]any{"count": input.Count, "window": input.Window, "max_bounces": input.MaxBounces}
		if input.ReviewRound > 0 {
			limitPayload["review_round"] = input.ReviewRound
		}
		if fb := prioritizedEscalationFeedback(input); fb != "" {
			limitPayload["feedback"] = fb
		}
		if input.ReviewPolicy != nil {
			limitPayload["review_policy"] = input.ReviewPolicy
		}
		plan.Events = append(plan.Events, core.Event{TaskID: input.TaskID, JobID: input.JobID, Kind: "pipeline.bounce_limit", ActorID: input.ActorID, ActorRole: input.ActorRole, Payload: core.JSONPayload(limitPayload), At: input.At})
	}
	return plan
}
