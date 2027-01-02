package workorder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// RiskContract is what a claimed risk order delivers beside the task: the
// subject it rates, the plan version for a plan subject, the changed paths
// and matched path rules stored for a head subject, and the task's frozen
// risk mode and tier table (req-risk-based-review AC-12.5;
// component-work-orders invariant 64). A head subject's change_summary, and
// its diff only when change_summary.diff_inline is true, arrive in the
// context; otherwise the seat pages both text parts with
// read_review_material. The comparison and text are read by the review
// order's reader, never from a later head.
//
// RepositoryGuidance is the repository's risk guidance at the subject's base
// commit, labeled as operator policy, for both subject kinds. HeadFacts holds
// a head's line count, changed requirements and decisions, and matching
// approved kits, and is nil for a plan.
type RiskContract struct {
	Subject            core.RiskOrderSubject  `json:"subject"`
	Plan               *core.SpecVersion      `json:"plan,omitempty"`
	ChangedPaths       []string               `json:"changed_paths"`
	MatchedRules       []riskpolicy.RuleMatch `json:"matched_rules"`
	Mode               riskpolicy.Mode        `json:"mode"`
	Tiers              riskpolicy.Table       `json:"tiers"`
	RepositoryGuidance RepositoryGuidance     `json:"repository_guidance"`
	HeadFacts          *HeadRiskFacts         `json:"head_facts,omitempty"`
	// stored is the order as the store keeps it, which withRiskEvidence
	// reads. It stays out of the delivered contract.
	stored core.RiskOrder
}

// ErrRiskOrderSubjectUnavailable refuses a risk order contract whose subject
// cannot be read in full: the stored subject, the plan version, or the head's
// comparison. The contract never falls back to another subject.
var ErrRiskOrderSubjectUnavailable = errors.New("risk order subject unavailable")

// riskSubject reads the exact subject that the risk order stored. A plan
// subject reads that immutable plan version, never the latest approved plan.
// A head subject returns the stored comparison, which the review order's
// reader and read_review_material page; neither derives it from the task's
// current state (component-work-orders invariant 68).
func (s *Service) riskSubject(ctx context.Context, task core.Task, order core.WorkOrder) (*RiskContract, dispatch.ReviewComparison, error) {
	policy := task.SetupContract.Risk
	if !policy.Enabled() {
		return nil, dispatch.ReviewComparison{}, fmt.Errorf("%w: task %s has no frozen risk policy", ErrRiskOrderSubjectUnavailable, task.ID)
	}
	orders, err := s.Store.ListTaskRiskOrders(ctx, task.ID)
	if err != nil {
		return nil, dispatch.ReviewComparison{}, err
	}
	var risk *core.RiskOrder
	for i := range orders {
		if orders[i].Order.ID == order.ID {
			risk = &orders[i]
			break
		}
	}
	if risk == nil {
		return nil, dispatch.ReviewComparison{}, fmt.Errorf("%w: risk order %s has no stored subject", ErrRiskOrderSubjectUnavailable, order.ID)
	}
	contract := &RiskContract{Subject: risk.Subject, ChangedPaths: risk.ChangedPaths, MatchedRules: risk.MatchedRules, Mode: policy.Mode, Tiers: policy.Tiers, stored: *risk}
	if contract.ChangedPaths == nil {
		contract.ChangedPaths = []string{}
	}
	if contract.MatchedRules == nil {
		contract.MatchedRules = []riskpolicy.RuleMatch{}
	}
	switch risk.Subject.Kind() {
	case riskpolicy.RiskSubjectPlan:
		plan, ok, getErr := s.Store.GetSpecVersion(ctx, task.ID, risk.Subject.PlanVersion)
		if getErr != nil {
			return nil, dispatch.ReviewComparison{}, getErr
		}
		if !ok {
			return nil, dispatch.ReviewComparison{}, fmt.Errorf("%w: plan version %d of task %s is not recorded", ErrRiskOrderSubjectUnavailable, risk.Subject.PlanVersion, task.ID)
		}
		contract.Plan = &plan
		return contract, dispatch.ReviewComparison{}, nil
	case riskpolicy.RiskSubjectHead:
		return contract, dispatch.ReviewComparison{Source: dispatch.ReviewComparisonSourceGitHub, BaselineSHA: risk.Subject.BaseSHA, HeadSHA: risk.Subject.HeadSHA, Scope: config.RefreshReviewFull}, nil
	}
	return nil, dispatch.ReviewComparison{}, fmt.Errorf("%w: risk order %s names no valid subject", ErrRiskOrderSubjectUnavailable, order.ID)
}

// riskMaterialForOrder reads the exact subject that the risk order stored. A
// plan subject reads that immutable plan version, never the latest approved
// plan. A head subject reads the stored base and head through the review
// order's comparison and diff reader, never a comparison derived from the
// task's current events.
func (s *Service) riskMaterialForOrder(ctx context.Context, order core.WorkOrder, task core.Task) (*RiskContract, reviewMaterial, error) {
	contract, comparison, err := s.riskSubject(ctx, task, order)
	if err != nil {
		return nil, reviewMaterial{}, err
	}
	if contract.Subject.Kind() != riskpolicy.RiskSubjectHead {
		return contract, reviewMaterial{}, nil
	}
	cfg, cfgErr := s.config(ctx)
	if cfgErr != nil {
		return nil, reviewMaterial{}, cfgErr
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || repo.GitHub == "" {
		return nil, reviewMaterial{}, fmt.Errorf("%w: repository %s has no GitHub repository to compare head %s with base %s", ErrRiskOrderSubjectUnavailable, task.Repo, contract.Subject.HeadSHA, contract.Subject.BaseSHA)
	}
	material, materialErr := s.reviewMaterialFor(ctx, repo.GitHub, task.Branch, comparison)
	if materialErr != nil {
		return nil, reviewMaterial{}, materialErr
	}
	return contract, material, nil
}

// withRiskEvidence adds the repository guidance and, for a head, the head
// facts to a contract. Only contract delivery calls it: a page of review
// material needs the subject alone, so paging never reads the declaration,
// the comparison, or the kit manifests again.
func (s *Service) withRiskEvidence(ctx context.Context, task core.Task, contract *RiskContract) {
	contract.RepositoryGuidance, contract.HeadFacts = s.riskEvidence(ctx, task, contract.stored, contract.Plan)
}

// SubmitRiskRating completes a risk order with a tier and a one-line reason
// (req-risk-based-review AC-12.2; component-work-orders invariant 65). claim is
// the authenticated claimant's identity for the presented session, never a
// value the caller supplies. The store command reads the subject, the paths,
// the rules, and the model from the stored order and its claim, refuses a
// missing tier or reason and a lost or expired claim with the order still
// claimed, and returns the recorded rating to a replay by the completing
// session.
func (s *Service) SubmitRiskRating(ctx context.Context, claim core.WorkOrderClaimIdentity, id, tier, reason string) (map[string]any, error) {
	// Admission reads only stage, state, claim identity and the lease, so it
	// selects the snapshot-free order (component-work-orders invariant 23).
	// It is the shared claim read; the store judges the caller again on the
	// row it completes or replays (component-mcp-protocol v48 invariant 8).
	order, _, err := s.claimBoundOrder(ctx, id, claim.SessionID, claimRiskRating(claim))
	if err != nil {
		return nil, err
	}
	rating, err := taskops.ExecuteWorkOrder(ctx, s.Store, order.TaskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
		return s.Store.CompleteRiskOrderCommand(ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: id, Claim: claim, Tier: riskpolicy.Tier(tier), Reason: reason})
	})
	if err != nil {
		return nil, err
	}
	// A completed risk order can end an enforcing review round's wait. The
	// durable backends enqueue the task in the completing transaction; the
	// in-memory dispatcher queue is fed here (component-work-orders invariant
	// 66; component-review invariant 41; req-risk-based-review AC-5.10).
	if s.Dispatcher != nil {
		s.Dispatcher.Enqueue(ctx, order.TaskID)
	}
	return map[string]any{"work_order_id": id, "task_id": order.TaskID, "state": core.WorkOrderCompleted, "rating": rating}, nil
}

// projectRiskSubjects names each risk order's subject on the work-order list
// from the task's stored risk orders, one read per task that has one
// (req-risk-based-review AC-11.2).
func (s *Service) projectRiskSubjects(ctx context.Context, orders []core.WorkOrder) error {
	subjects := map[string]core.RiskOrderSubject{}
	read := map[string]bool{}
	for _, order := range orders {
		if order.Stage != core.StageRisk || read[order.TaskID] {
			continue
		}
		read[order.TaskID] = true
		risks, err := s.Store.ListTaskRiskOrders(ctx, order.TaskID)
		if err != nil {
			return err
		}
		for _, risk := range risks {
			subjects[risk.Order.ID] = risk.Subject
		}
	}
	for i := range orders {
		if subject, ok := subjects[orders[i].ID]; ok && orders[i].Stage == core.StageRisk {
			orders[i].RiskSubject = &subject
		}
	}
	return nil
}

// claimRiskRating is the risk rating's shared read. The refusals keep the
// wording every claim-bound submission uses (component-work-orders). A
// completed order goes on to the store, which returns the recorded rating
// only to the session that completed it.
func claimRiskRating(claim core.WorkOrderClaimIdentity) claimMode {
	return claimMode{snapshotFree: true, claimant: claim.ClaimantID, check: func(_ context.Context, order core.WorkOrder, id, session string) error {
		if order.Stage != core.StageRisk {
			return fmt.Errorf("%w: %s", store.ErrNotRiskOrder, id)
		}
		switch order.State {
		case core.WorkOrderTimedOut:
			return store.ErrWorkOrderTimedOut
		case core.WorkOrderStale:
			return store.ErrWorkOrderStale
		case core.WorkOrderCancelled:
			return store.ErrWorkOrderCancelled
		case core.WorkOrderClaimed, core.WorkOrderCompleted:
		default:
			return store.Refusef("work order %s is not claimed", id)
		}
		if strings.TrimSpace(session) == "" || order.SessionID != session {
			return store.Refusef("work order %s is claimed by another session", id)
		}
		if order.State == core.WorkOrderClaimed && !order.LeaseExpiresAt.After(time.Now()) {
			return store.Refusef("work order lease expired")
		}
		return nil
	}}
}
