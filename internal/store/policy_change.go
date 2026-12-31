package store

import (
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// MaxPolicyReviewMinSeats caps review_min_seats overrides to a practical seat
// count for JSON {}-per-seat serialization in SetupContract.Review.Seats.
const MaxPolicyReviewMinSeats = 100

// TaskPolicyChange contains only the explicit, audited frozen-policy exception
// admitted by DEC-47 and DEC-43 (component-task-lifecycle). An absent
// ReviewDistinctModels or LaterRoundReview leaves the stored replay identity
// of earlier changes unchanged.
//
// PlanState is the plan_state change of component-plan-state invariant 4: it
// holds needed or not_required and travels alone (component-task-lifecycle
// invariant 44; DEC-125(7)).
type TaskPolicyChange struct {
	PlanState            *core.PlanState   `json:"plan_state,omitempty"`
	VerifyStage          *bool             `json:"verify_stage,omitempty"`
	StageTimeouts        map[string]string `json:"stage_timeouts,omitempty"`
	ReviewDistinctModels *bool             `json:"review_distinct_models,omitempty"`
	// LaterRoundReview is the frozen later-round review scope, full or delta.
	// It is read only at the task's next implementation submission
	// (feature-delta-review-rounds DR-6; req-review-gates-evidence AC-12.8).
	LaterRoundReview         *string `json:"later_round_review,omitempty"`
	MaxBounces               *int    `json:"max_bounces,omitempty"`
	RefreshReview            *string `json:"refresh_review,omitempty"`
	ReviewMinSeats           *int    `json:"review_min_seats,omitempty"`
	AdvisoryPolishSkipReview *bool   `json:"advisory_polish_skip_review,omitempty"`
	AdvisoryPolishMaxLines   *int    `json:"advisory_polish_max_lines,omitempty"`
}

// OnlyDistinctModels reports a change holding review_distinct_models and no
// field that can move the task's stage (req-review-gates-evidence AC-2.11).
func (p TaskPolicyChange) OnlyDistinctModels() bool {
	return p.ReviewDistinctModels != nil && p.VerifyStage == nil && len(p.StageTimeouts) == 0
}

// OnlyLaterRoundReview reports a change holding only non-stage-moving policy
// fields that do not require claimed-order or in-flight-verdict exclusion
// (later_round_review, max_bounces, refresh_review, review_min_seats). Such a
// change is refused only for a terminal task and for a reused request ID with
// different input; the claimed-order, in-flight-verdict, approved-task, and
// gate refusals of component-task-lifecycle invariant 45 do not apply to it
// (feature-delta-review-rounds DR-6; req-review-gates-evidence AC-12.8).
func (p TaskPolicyChange) OnlyLaterRoundReview() bool {
	return (p.LaterRoundReview != nil || p.MaxBounces != nil || p.RefreshReview != nil || p.ReviewMinSeats != nil || p.AdvisoryPolishSkipReview != nil || p.AdvisoryPolishMaxLines != nil) &&
		p.PlanState == nil && p.VerifyStage == nil && len(p.StageTimeouts) == 0 && p.ReviewDistinctModels == nil
}

// MovesNoStage reports a change whose fields can move no stage, so it has
// nothing to dispatch (req-review-gates-evidence AC-2.11, AC-12.8).
func (p TaskPolicyChange) MovesNoStage() bool {
	return p.OnlyDistinctModels() || p.OnlyLaterRoundReview()
}

func (p TaskPolicyChange) Validate() error {
	if p.PlanState != nil {
		if *p.PlanState != core.PlanNeeded && *p.PlanState != core.PlanNotRequired {
			return fmt.Errorf("plan_state must be %s or %s", core.PlanNeeded, core.PlanNotRequired)
		}
		if p.VerifyStage != nil || p.StageTimeouts != nil || p.ReviewDistinctModels != nil || p.LaterRoundReview != nil || p.MaxBounces != nil || p.RefreshReview != nil || p.ReviewMinSeats != nil || p.AdvisoryPolishSkipReview != nil || p.AdvisoryPolishMaxLines != nil {
			return fmt.Errorf("plan_state must be the only policy field in its change")
		}
		return nil
	}
	if p.VerifyStage == nil && len(p.StageTimeouts) == 0 && p.ReviewDistinctModels == nil && p.LaterRoundReview == nil && p.MaxBounces == nil && p.RefreshReview == nil && p.ReviewMinSeats == nil && p.AdvisoryPolishSkipReview == nil && p.AdvisoryPolishMaxLines == nil {
		return fmt.Errorf("plan_state, verify_stage, stage_timeouts.verify, review_distinct_models, later_round_review, max_bounces, refresh_review, review_min_seats, advisory_polish_skip_review, or advisory_polish_max_lines is required")
	}
	if p.LaterRoundReview != nil && !config.ValidLaterRoundReview(*p.LaterRoundReview) {
		return fmt.Errorf("later_round_review must be full or delta")
	}
	if p.MaxBounces != nil && *p.MaxBounces < 1 {
		return fmt.Errorf("max_bounces must be at least 1")
	}
	if p.RefreshReview != nil && !config.ValidWorkspaceRefreshReview(*p.RefreshReview) {
		return fmt.Errorf("refresh_review must be delta or full")
	}
	if p.ReviewMinSeats != nil && (*p.ReviewMinSeats < 1 || *p.ReviewMinSeats > MaxPolicyReviewMinSeats) {
		return fmt.Errorf("review_min_seats must be an integer from 1 to %d", MaxPolicyReviewMinSeats)
	}
	if p.AdvisoryPolishMaxLines != nil && *p.AdvisoryPolishMaxLines < 1 {
		return fmt.Errorf("advisory_polish_max_lines must be at least 1")
	}
	for stage, value := range p.StageTimeouts {
		if stage != "verify" {
			return fmt.Errorf("only stage_timeouts.verify may change")
		}
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return fmt.Errorf("stage_timeouts.verify must be a positive duration")
		}
	}
	return nil
}

// PlanTaskPolicyChange runs inside the backend task transaction, after replay
// resolution and claim exclusion. It never accepts client-supplied order plans.
// Every derived field is reset first, so a caller-supplied execution setup,
// order update, or review plan never reaches persistence (DEC-56). A handoff
// to review resolves its round's seats through ResolveReviewRoundSeats from
// the seat inputs the backend loaded in the same transaction
// (feature-review-seat-minimum RS-2). A change holding only
// review_distinct_models returns before handoff resolution: it sets the frozen
// value for later seat claims and changes no order and opens no round, even on
// a task with verify_stage true waiting at review (req-review-gates-evidence
// AC-2.11). A change holding only later_round_review returns before every
// task-state and order exclusion: it sets the frozen value that the next
// implementation submission reads, and it changes no order, comparison,
// verdict, approval, or round (feature-delta-review-rounds DR-6;
// req-review-gates-evidence AC-12.8).
func PlanTaskPolicyChange(task core.Task, orders []core.WorkOrder, r SetupChangeRequest, seats PolicyHandoffSeatInputs) (SetupChangeRequest, error) {
	if r.Policy == nil {
		return r, Refusef("a frozen-policy change is required")
	}
	if err := r.Policy.Validate(); err != nil {
		return r, err
	}
	if r.Policy.PlanState != nil {
		return planTaskPlanStateChange(task, orders, r)
	}
	if !task.SetupContract.HasFrozenPolicy() && (r.Policy.MaxBounces != nil || r.Policy.RefreshReview != nil || r.Policy.ReviewMinSeats != nil) {
		return r, fmt.Errorf("%w: cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy", ErrSetupChangeConflict)
	}
	if r.Policy.OnlyLaterRoundReview() {
		r.Setup = task.SetupContract
		if r.Policy.LaterRoundReview != nil {
			r.Setup.LaterRoundReview = *r.Policy.LaterRoundReview
		}
		if r.Policy.MaxBounces != nil {
			r.Setup.MaxBounces = *r.Policy.MaxBounces
		}
		if r.Policy.RefreshReview != nil {
			r.Setup.RefreshReview = *r.Policy.RefreshReview
		}
		if r.Policy.ReviewMinSeats != nil {
			r.Setup.Review.Seats = make([]config.ReviewSeat, *r.Policy.ReviewMinSeats)
		}
		if r.Policy.AdvisoryPolishSkipReview != nil {
			r.Setup.AdvisoryPolishSkipReview = *r.Policy.AdvisoryPolishSkipReview
		}
		if r.Policy.AdvisoryPolishMaxLines != nil {
			r.Setup.AdvisoryPolishMaxLines = *r.Policy.AdvisoryPolishMaxLines
		}
		if err := checkAutoFixPolicyChange(task, r.Setup); err != nil {
			return r, err
		}
		r.ReviewTransition = "policy_only"
		r.NextStage = task.NextStage
		r.WorkOrderUpdates, r.NewJobs, r.NewWorkOrders, r.SupersedeWorkOrderIDs = nil, nil, nil, nil
		r.PriorReviewRound, r.ResultingReviewRound = 0, 0
		r.ReviewRoundSeats = nil
		return r, nil
	}
	if task.State == core.TaskApproved || (task.State == core.TaskAwaiting && task.NextStage == "") {
		return r, fmt.Errorf("%w: policy changes require a queued or submitted handoff", ErrSetupChangeConflict)
	}
	r.Setup = task.SetupContract
	if r.Policy.VerifyStage != nil {
		r.Setup.VerifyStage = *r.Policy.VerifyStage
	}
	if value, ok := r.Policy.StageTimeouts["verify"]; ok {
		r.Setup.StageTimeouts.Verify = strings.TrimSpace(value)
	}
	if r.Policy.ReviewDistinctModels != nil {
		r.Setup.Review.DistinctModels = *r.Policy.ReviewDistinctModels
	}
	if r.Policy.LaterRoundReview != nil {
		r.Setup.LaterRoundReview = *r.Policy.LaterRoundReview
	}
	if r.Policy.MaxBounces != nil {
		r.Setup.MaxBounces = *r.Policy.MaxBounces
	}
	if r.Policy.RefreshReview != nil {
		r.Setup.RefreshReview = *r.Policy.RefreshReview
	}
	if r.Policy.ReviewMinSeats != nil {
		r.Setup.Review.Seats = make([]config.ReviewSeat, *r.Policy.ReviewMinSeats)
	}
	if r.Policy.AdvisoryPolishSkipReview != nil {
		r.Setup.AdvisoryPolishSkipReview = *r.Policy.AdvisoryPolishSkipReview
	}
	if r.Policy.AdvisoryPolishMaxLines != nil {
		r.Setup.AdvisoryPolishMaxLines = *r.Policy.AdvisoryPolishMaxLines
	}
	if err := checkAutoFixPolicyChange(task, r.Setup); err != nil {
		return r, err
	}
	onlyDistinctModels := r.Policy.OnlyDistinctModels()
	if r.Setup.StageTimeouts.Verify == "" && !onlyDistinctModels {
		r.Setup.StageTimeouts.Verify = "1h"
	}
	r.ReviewTransition = "policy_only"
	r.NextStage = task.NextStage
	r.WorkOrderUpdates, r.NewJobs, r.NewWorkOrders, r.SupersedeWorkOrderIDs = nil, nil, nil, nil
	r.PriorReviewRound, r.ResultingReviewRound = 0, 0
	r.ReviewRoundSeats = nil
	for _, order := range orders {
		// A claimed risk order stands beside the task's serial stage, so it
		// neither blocks a policy change nor is moved by one
		// (component-task-lifecycle invariant 45).
		if order.Stage == core.StageRisk {
			continue
		}
		if order.State == core.WorkOrderClaimed || (order.Stage == core.StageReview && order.State == core.WorkOrderSubmitted) {
			return r, fmt.Errorf("%w: task has an executing attempt or in-flight review verdict", ErrSetupChangeConflict)
		}
	}
	if onlyDistinctModels {
		return r, nil
	}
	if task.NextStage != core.StageReview && task.NextStage != core.StageVerify {
		return r, nil
	}
	target := core.StageReview
	if r.Setup.VerifyStage {
		target = core.StageVerify
	}
	if target == task.NextStage {
		for _, order := range orders {
			if order.Stage == core.StageVerify && order.State == core.WorkOrderQueued {
				order.ExecutionTimeoutText = r.Setup.StageTimeouts.Verify
				r.WorkOrderUpdates = append(r.WorkOrderUpdates, order)
			}
		}
		return r, nil
	}
	// Only a submitted revision can be redirected. Historical review results
	// never authorize a new review round after enabling verification.
	if core.VerifyStageHead(task) == "" {
		return r, fmt.Errorf("%w: submitted head is required for policy handoff", ErrSetupChangeConflict)
	}
	baseline := task.RefreshBaselineSHA
	scope := task.RefreshReviewScope
	if task.ApprovalStale {
		if baseline == "" || task.RefreshHeadSHA == "" || (task.RefreshReviewScope != config.RefreshReviewDelta && task.RefreshReviewScope != config.RefreshReviewFull) {
			return r, fmt.Errorf("%w: refresh binding is required for policy handoff", ErrSetupChangeConflict)
		}
	} else {
		// Inherit the trusted current-stage binding that sealed review
		// acceptance checks (component-verification-service), never a branch
		// name or an approved head from a different review cycle. A head whose
		// submission fixed a delta scope hands off with that scope and its
		// recorded baseline, the judged head; every other head keeps the
		// binding it has today (feature-delta-review-rounds DR-4;
		// req-review-gates-evidence AC-12.4).
		recordedBaseline := ""
		if comparison, ok := LatestSubmissionComparison(seats.Events); ok && comparison.Delta() && comparison.HeadSHA == task.ReviewedHeadSHA {
			scope, recordedBaseline = ReviewScopeDelta, comparison.ReviewBaselineSHA
		}
		baseline = ""
		for _, order := range orders {
			if order.TaskID != task.ID || order.Stage != task.NextStage || order.HeadSHA != task.ReviewedHeadSHA || order.ReviewScope != scope || order.BaselineSHA == "" || !policyHandoffBaselineState(order, task) {
				continue
			}
			if baseline != "" && baseline != order.BaselineSHA {
				return r, fmt.Errorf("%w: conflicting policy handoff baselines", ErrSetupChangeConflict)
			}
			baseline = order.BaselineSHA
		}
		if baseline == "" {
			return r, fmt.Errorf("%w: current order binding is required for policy handoff", ErrSetupChangeConflict)
		}
		if recordedBaseline != "" && baseline != recordedBaseline {
			return r, fmt.Errorf("%w: current order baseline %s does not match the recorded delta baseline %s", ErrSetupChangeConflict, baseline, recordedBaseline)
		}
	}
	verifyAttempt, reviewRound := 1, 1
	for _, order := range orders {
		if order.Stage == core.StageVerify {
			verifyAttempt++
		}
		if order.ReviewRound >= reviewRound {
			reviewRound = order.ReviewRound + 1
		}
		if policyHandoffSupersedeState(order, task) {
			r.SupersedeWorkOrderIDs = append(r.SupersedeWorkOrderIDs, order.ID)
		}
	}
	// A polished commit that failed its newest completed verification keeps that
	// failure when the verify stage goes off, so approvals of the new seats do
	// not bind either. Without the record of the failure there is nothing that a
	// seat could judge, and the handoff changes nothing.
	atReview := task
	atReview.NextStage = core.StageReview
	failed, failure := core.FailedPolishVerifyOrder(atReview, orders)
	if target == core.StageReview && failure == core.PolishFailureUnrecorded {
		return r, PolishFailureUnrecordedRefusal(ErrSetupChangeConflict)
	}
	r.NextStage, r.ReviewTransition = target, "policy_handoff"
	// While an enforcing task's risk order for the submitted head is open,
	// the handoff keeps that head at review and opens no round: no job, seat
	// order, or round record. Completing or cancelling the risk order
	// enqueues the task, and its dispatch opens the round with the tier as it
	// then stands (component-review invariant 41; req-risk-based-review
	// AC-5.10).
	if target == core.StageReview && RiskRoundHoldApplies(task) {
		if _, held := ReviewRoundRiskHold(task, seats.RiskOrders, core.VerifyStageHead(task)); held {
			return r, nil
		}
	}
	now := time.Now().UTC()
	count := 1
	timeout := r.Setup.StageTimeouts.Verify
	if target == core.StageReview {
		minimum := ReviewSeatMinimum(r.Setup, r.WorkspaceReviewSeats)
		in := ReviewRoundSeatInputsFor(minimum, reviewRound, orders, seats.Events, seats.Records, seats.PlannedSeatCount)
		ApplyRiskSeatInputs(&in, task, seats.RiskRatings)
		resolved := ResolveReviewRoundSeats(in)
		if resolved.SeatCount < resolved.FloorSeatCount {
			return r, fmt.Errorf("%w: review round %d seat count %d is below the seat floor %d", ErrSetupChangeConflict, reviewRound, resolved.SeatCount, resolved.FloorSeatCount)
		}
		count = resolved.SeatCount
		r.ReviewRoundSeats = &resolved
		timeout = r.Setup.StageTimeouts.Review
		r.ResultingReviewRound = reviewRound
	}
	for seat := 1; seat <= count; seat++ {
		id := fmt.Sprintf("%s-verify-%d", task.ID, verifyAttempt)
		if target == core.StageReview {
			id = fmt.Sprintf("%s-review-%d-seat-%d", task.ID, reviewRound, seat)
		}
		job := core.Job{ID: id, TaskID: task.ID, Stage: target, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
		order := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: target, State: core.WorkOrderQueued, Claimable: true, HeadSHA: core.VerifyStageHead(task), ReviewScope: scope, BaselineSHA: baseline, ExecutionTimeoutText: timeout, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(config.DefaultWorkOrderQueueTimeout)}
		if target == core.StageReview {
			order.ReviewRound, order.ReviewSeat = reviewRound, seat
			if task.ApprovalStale {
				order.ReviewKind = "refresh"
			}
			if failure == core.PolishFailureRecorded {
				FailedPolishBinding(failed).Apply(&order)
			}
		} else {
			FreezePolishFailureReview(task, &order)
		}
		r.NewJobs = append(r.NewJobs, job)
		r.NewWorkOrders = append(r.NewWorkOrders, order)
	}
	return r, nil
}

func policyHandoffBaselineState(order core.WorkOrder, task core.Task) bool {
	if order.State == core.WorkOrderQueued || order.State == core.WorkOrderCompleted {
		return true
	}
	return task.NextStage == core.StageVerify && order.Stage == core.StageVerify &&
		(order.State == core.WorkOrderStale || order.State == core.WorkOrderTimedOut)
}

func policyHandoffSupersedeState(order core.WorkOrder, task core.Task) bool {
	if order.Stage != task.NextStage {
		return false
	}
	if order.State == core.WorkOrderQueued || (order.Stage == core.StageReview && order.State == core.WorkOrderCompleted) {
		return true
	}
	return task.NextStage == core.StageVerify && order.Stage == core.StageVerify &&
		(order.State == core.WorkOrderStale || order.State == core.WorkOrderTimedOut)
}

// PolicyHandoffRetireCommand returns the lifecycle command and event kind used
// to retire a superseded order during a frozen-policy handoff. Queued orders
// keep the historical cancel path. A stranded stale verify order uses W16
// (work_order.retired); a stranded timed_out verify order uses W15
// (work_order.cancelled).
func PolicyHandoffRetireCommand(order core.WorkOrder) (core.WorkOrderCommand, string, bool) {
	switch order.State {
	case core.WorkOrderQueued:
		return core.WorkOrderCmdCancel, "work_order.cancelled", true
	case core.WorkOrderStale:
		if order.Stage == core.StageVerify {
			return core.WorkOrderCmdPreempt, "work_order.retired", true
		}
	case core.WorkOrderTimedOut:
		if order.Stage == core.StageVerify {
			return core.WorkOrderCmdCancel, "work_order.cancelled", true
		}
	}
	return "", "", false
}

func PolicyHandoffSupersessionAllowed(order core.WorkOrder, fromStage core.Stage) bool {
	if order.State == core.WorkOrderQueued {
		return true
	}
	if order.Stage == core.StageReview && order.State == core.WorkOrderCompleted {
		return true
	}
	return fromStage == core.StageVerify && order.Stage == core.StageVerify &&
		(order.State == core.WorkOrderStale || order.State == core.WorkOrderTimedOut)
}

// planTaskPlanStateChange derives a plan_state change: the frozen setup is
// unchanged, and the effects row of component-plan-state invariant 4 or its
// refusal comes from PlanPlanStateChange.
func planTaskPlanStateChange(task core.Task, orders []core.WorkOrder, r SetupChangeRequest) (SetupChangeRequest, error) {
	r.Setup = task.SetupContract
	r.WorkOrderUpdates, r.NewJobs, r.NewWorkOrders, r.SupersedeWorkOrderIDs = nil, nil, nil, nil
	r.PriorReviewRound, r.ResultingReviewRound, r.ReviewRoundSeats = 0, 0, nil
	effects, err := PlanPlanStateChange(task, orders, *r.Policy.PlanState)
	if err != nil {
		return r, err
	}
	r.ReviewTransition = "plan_state"
	r.NextStage = task.NextStage
	if effects.Command != "" {
		r.NextStage = effects.NextStage
	}
	r.PlanStateEffects = &effects
	return r, nil
}
