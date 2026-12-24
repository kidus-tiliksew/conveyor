package workorder

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/lineagecontext"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// errReviewDiffTooLarge marks a comparison over the size that a review reads.
var errReviewDiffTooLarge = errors.New("review diff exceeds the 25 MiB input limit")

// claimDeliveryInputs reads what one claim needs to choose its decisions: the
// task body, the approved plan, the design attachments, the live authority of
// an implement claim, and the changed paths of a review claim. It runs before
// the claim command and holds no lock, so the GitHub call blocks no one. Each
// failed read fails the claim, because a list built without it would be
// wrong. An order that nobody can claim now is left to the store's refusal
// without any read.
func (s *Service) claimDeliveryInputs(ctx context.Context, cfg *config.Config, task core.Task, order core.WorkOrder, taskOrders []core.WorkOrder, timeout time.Duration) (*core.ClaimDeliveryInputs, error) {
	if !s.claimableNow(order, task, taskOrders, timeout, time.Now().UTC()) {
		return &core.ClaimDeliveryInputs{Skipped: true}, nil
	}
	parent, err := lineagecontext.DescribeParentItem(ctx, s.Store, task)
	if err != nil {
		return nil, fmt.Errorf("read the parent plan for the claim: %w", err)
	}
	inputs := &core.ClaimDeliveryInputs{Body: task.Body, Repository: task.Repo, Parent: parent}
	switch order.Stage {
	case core.StageImplement, core.StageVerify, core.StageReview:
	default:
		return inputs, nil
	}
	plan, found, err := dispatch.DeliveredApprovedPlan(ctx, s.Store, task)
	if err != nil {
		return nil, fmt.Errorf("read the approved plan for the claim: %w", err)
	}
	if found {
		inputs.Plan = plan.Content
	}
	events, err := s.Store.ListTaskDesignContextEvents(ctx, task.ID)
	if err != nil {
		return nil, fmt.Errorf("read the design attachments for the claim: %w", err)
	}
	inputs.Provenance = store.TaskDesignProvenance(events)
	switch order.Stage {
	case core.StageImplement:
		live, err := store.ClaimGovernanceForTask(ctx, s.Store, task.ID, task.Repo)
		if err != nil {
			return nil, fmt.Errorf("read the live governance for the claim: %w", err)
		}
		inputs.Live = &live
	case core.StageReview:
		if inputs.ChangedPaths, err = s.claimReviewPaths(ctx, cfg, task, order); err != nil {
			return nil, err
		}
	}
	return inputs, nil
}

// claimableNow reports whether the store can grant a claim of this order to
// anyone, by what the claim has already read: the order, its task, the task's
// orders, and the execution timeout. A refusal that depends on who claims is
// left to the store, because another caller can claim the order. The order
// comes from a store read, which already shows a stale order and a lapsed
// lease as queued.
// The projection repeats that for the clock of this check. A SQL store refuses
// the claim that finds a lapsed lease, and the memory store grants it.
// WorkOrder.Claimable is not used: it is also false for an order whose
// dependencies have merged since, which a claim does get.
func (s *Service) claimableNow(order core.WorkOrder, task core.Task, taskOrders []core.WorkOrder, timeout time.Duration, now time.Time) bool {
	order = store.ProjectWorkOrderAt(order, now)
	if order.ClaimExpiryUnpersisted {
		if refuser, ok := s.Store.(store.LapsedLeaseRefuser); ok && refuser.RefusesLapsedLease() {
			return false
		}
	}
	if !order.ClaimableAt(now) {
		return false
	}
	// An order that started without a stored deadline gets one from its start,
	// and a claim after that deadline is refused.
	if !order.ExecutionStartedAt.IsZero() && order.ExecutionDeadline.IsZero() && timeout > 0 && !order.ExecutionStartedAt.Add(timeout).After(now) {
		return false
	}
	// The task's current blockers count, and an old QueueBlockedAt does not:
	// the claim after the last merge clears it.
	if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && len(task.BlockingTaskIDs) > 0 {
		return false
	}
	for _, other := range taskOrders {
		// Every store compares with the stored state, so a claim whose lease
		// has lapsed still holds the stage until its expiry is saved.
		if other.ClaimExpiryUnpersisted {
			other.State = core.WorkOrderClaimed
		}
		if core.ConflictingExecutorClaims(order, other) {
			return false
		}
	}
	return true
}

// claimReviewPaths reads the same comparison that get_work_order delivers and
// returns every changed path, also of a diff that is too long to deliver
// inline. A repository without GitHub has no comparison and returns nil.
func (s *Service) claimReviewPaths(ctx context.Context, cfg *config.Config, task core.Task, order core.WorkOrder) ([]string, error) {
	repo, ok := cfg.Repo(task.Repo)
	if !ok || repo.GitHub == "" {
		return nil, nil
	}
	events, err := s.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return nil, fmt.Errorf("read the review comparison for the claim: %w", err)
	}
	comparison, err := comparisonForOrder(order, task, events)
	if err != nil {
		return nil, fmt.Errorf("read the review comparison for the claim: %w", err)
	}
	diff, err := s.boundedReviewDiff(ctx, repo.GitHub, comparison)
	if err != nil {
		return nil, reviewDiffClaimRefusal(order, err, time.Now())
	}
	return core.DiffChangedPaths(diff), nil
}

// boundedReviewDiff reads one comparison and refuses one over the limit.
func (s *Service) boundedReviewDiff(ctx context.Context, repo string, comparison dispatch.ReviewComparison) (string, error) {
	diff, err := s.reviewDiffBetween(ctx, repo, comparison.BaselineSHA, comparison.HeadSHA)
	if err != nil {
		return "", err
	}
	if len(diff) > 25<<20 {
		return "", errReviewDiffTooLarge
	}
	return diff, nil
}

// reviewDiffClaimRefusal refuses a review claim whose diff could not be read.
// GitHub failed and not the store, so the refusal never counts as a failed
// claim of the order. A store error inside the GitHub access, such as an
// unreadable app connection, stays a store error.
func reviewDiffClaimRefusal(order core.WorkOrder, cause error, now time.Time) error {
	if errors.Is(cause, store.ErrBackendOperation) || errors.Is(cause, context.Canceled) {
		return cause
	}
	step := &core.RefusalStep{Actor: core.RefusalThisAgent, Tool: `claim_work_order({"work_order_id":"` + order.ID + `"})`}
	code, message := "review_diff_unavailable", "Conveyor could not read the review diff of work order "+order.ID+" from GitHub."
	retryAt, limited := github.RateLimitRetryAt(cause)
	access, appAccess := core.AppRepositoryAccessSentence(cause)
	switch {
	case errors.Is(cause, errReviewDiffTooLarge):
		code, message = "review_diff_too_large", "The review diff of work order "+order.ID+" is larger than the 25 MiB limit."
		step = &core.RefusalStep{Actor: core.RefusalOperator, Text: "Close the task or ask for a smaller change."}
	case limited && retryAt.IsZero():
		code, message = "review_diff_rate_limited", "The workspace's GitHub App has used up its GitHub request limit, so Conveyor could not read the review diff."
		step.Text = "Wait for the limit to reset. Then claim the order again."
	case limited:
		code, message = "review_diff_rate_limited", "The workspace's GitHub App has used up its GitHub request limit, so Conveyor could not read the review diff."
		step.Text = "Claim the order again after the limit resets."
		// The shown time has whole seconds. Rounding up keeps it from being
		// earlier than the reset.
		after := retryAt.UTC().Truncate(time.Second)
		if after.Before(retryAt) {
			after = after.Add(time.Second)
		}
		step.After = &after
	case appAccess:
		message += " " + access
		step = &core.RefusalStep{Actor: core.RefusalOperator, Text: core.AppRepositoryAccessStep}
	default:
		step.Text = "Claim the order again. If that fails too, ask the operator to check the GitHub connection of the workspace."
	}
	return core.NewRefusal(store.Refuse(cause), code, message, store.OpClaim.Unchanged(), step)
}

// DeliveryMode names the act whose response lists the documents of an order.
// Each caller states it, because the same order row can answer more than one
// act.
type DeliveryMode int

const (
	// DeliverClaim lists the decisions that the claim saved.
	DeliverClaim DeliveryMode = iota
	// DeliverRenewal, DeliverSubmitted, and DeliverCompleted answer a renewal
	// and its two acknowledgements. They list no decision.
	DeliverRenewal
	DeliverSubmitted
	DeliverCompleted
	// deliverRefresh answers a context refresh and lists no decision.
	deliverRefresh
)

// RenewalDeliveryMode names the act behind a successful renewal call by the
// state it answered with: a live claim was renewed, and a submitted or
// completed order was only acknowledged.
func RenewalDeliveryMode(state core.WorkOrderState) DeliveryMode {
	switch state {
	case core.WorkOrderSubmitted:
		return DeliverSubmitted
	case core.WorkOrderCompleted:
		return DeliverCompleted
	}
	return DeliverRenewal
}

// deliveryView builds the document list of one response, or nil for a stage
// that lists none.
func (s *Service) deliveryView(ctx context.Context, order core.WorkOrder, mode DeliveryMode) (*core.GovernanceView, error) {
	switch order.Stage {
	case core.StageImplement, core.StageReview, core.StageVerify:
	default:
		return nil, nil
	}
	if mode == DeliverClaim {
		prepared := order.PreparedDelivery
		if prepared == nil || prepared.References == nil {
			return nil, fmt.Errorf("the claim of work order %s prepared no document list", order.ID)
		}
		view := core.CitedDecisionView(*prepared.References, prepared.SelectedIDs, core.ClaimDecisionReadNote)
		return &view, nil
	}
	return s.unlistedDeliveryView(ctx, order)
}

// unlistedDeliveryView shows the designs and counts the decisions without
// listing one. It reads the claim's record, the task's repository, its design
// attachments, and the identities of the authority, and no document text.
func (s *Service) unlistedDeliveryView(ctx context.Context, order core.WorkOrder) (*core.GovernanceView, error) {
	record, found, err := s.Store.GetClaimDelivery(ctx, order.ID, order.AttemptID)
	if err != nil {
		return nil, err
	}
	note := core.UnlistedDecisionNote
	if !found {
		note = core.UnsavedDecisionNote
	}
	var pin *core.GovernanceSnapshot
	if order.Stage != core.StageImplement {
		if pin, err = s.Store.GetWorkOrderGovernancePin(ctx, order.ID); err != nil || pin == nil {
			return nil, err
		}
	}
	repository, err := s.Store.GetTaskRepository(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	events, err := s.Store.ListTaskDesignContextEvents(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	provenance := store.TaskDesignProvenance(events)
	if pin == nil {
		_, attached := store.ActiveTaskContextReferences(events)
		live, err := s.Store.GetLiveDeliveryMetadata(ctx, repository, attached)
		if err != nil {
			return nil, err
		}
		references := core.ProjectGovernanceReferences(core.GovernanceSnapshot{Designs: live.Designs}, repository, provenance, nil)
		view := core.UnlistedDecisionView(references, live.ConfirmedDecisions, live.HasDecisions, note)
		return &view, nil
	}
	references := core.ProjectGovernanceReferences(*pin, repository, provenance, nil)
	if order.Stage == core.StageReview {
		references = core.WithRecordedDiffGroup(references, record.DiffDesignIDs)
	}
	view := core.UnlistedDecisionView(references, references.ConfirmedDecisionCount(), len(references.Decisions) > 0, note)
	return &view, nil
}

// contractView is the list in get_work_order's instructions. It shows the
// decisions that the claim saved and never selects again, so a later edit of
// the task, the plan, or a design does not change the list.
func (s *Service) contractView(ctx context.Context, order core.WorkOrder, references core.GovernanceReferences) (core.GovernanceView, error) {
	unlisted := func(note string) core.GovernanceView {
		return core.UnlistedDecisionView(references, references.ConfirmedDecisionCount(), len(references.Decisions) > 0, note)
	}
	if order.AttemptID == "" {
		return unlisted(core.QueuedDecisionNote), nil
	}
	record, found, err := s.Store.GetClaimDelivery(ctx, order.ID, order.AttemptID)
	if err != nil {
		return core.GovernanceView{}, fmt.Errorf("read the saved decision list of work order %s: %w", order.ID, err)
	}
	if !found {
		return unlisted(core.UnsavedDecisionNote), nil
	}
	return core.CitedDecisionView(references, record.SelectedIDs, core.ClaimDecisionReadNote), nil
}
