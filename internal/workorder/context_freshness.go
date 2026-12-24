package workorder

import (
	"context"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/lineagecontext"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Service) freshnessSnapshot(ctx context.Context, order core.WorkOrder, snapshot core.ContextSnapshot) (core.ContextSnapshot, error) {
	if order.Stage == core.StageReview || order.Stage == core.StageVerify {
		if order.ServedRequirementSnapshot == nil || order.GovernanceSnapshot == nil {
			return snapshot, fmt.Errorf("pinned context unavailable")
		}
		return core.WithContextAuthority(snapshot, "pinned", order.ServedRequirementSnapshot, order.GovernanceSnapshot), nil
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return snapshot, err
	}
	var cfg *config.Config
	if s.ConfigProvider != nil {
		cfg, err = s.config(ctx)
		if err != nil {
			return snapshot, err
		}
	}
	req, err := store.ServedRequirementsForTask(ctx, s.Store, task.ID, config.ServedRequirementAuthorityNodes(cfg))
	if err != nil {
		return snapshot, err
	}
	var gov *core.GovernanceSnapshot
	if order.Stage == core.StageImplement {
		g, e := store.GovernanceForTask(ctx, s.Store, task.ID, task.Repo)
		if e != nil {
			return snapshot, e
		}
		gov = &g
	}
	return core.WithContextAuthority(snapshot, "live", req.Requirements, gov), nil
}
func (s *Service) recordContext(ctx context.Context, order core.WorkOrder, o core.ContextObservation) (core.ContextObservation, error) {
	backend, ok := s.Store.(store.ContextObservationStore)
	if !ok {
		return core.ContextObservation{}, fmt.Errorf("observation unavailable")
	}
	ws, _ := store.WorkspaceFromContext(ctx)
	o.DeliveryBoundary = "service"
	o.Schema = 1
	o.Workspace = ws
	o.TaskID = order.TaskID
	o.WorkOrderID = order.ID
	o.AttemptID = order.AttemptID
	o.SessionID = order.SessionID
	return taskops.ExecuteWorkOrder(ctx, s.Store, order.TaskID, store.ContextObservationCommand, func(lease taskops.TaskLease) (core.ContextObservation, error) {
		return backend.RecordContextObservation(ctx, lease, o)
	})
}
func (s *Service) observeContext(ctx context.Context, order core.WorkOrder, snapshot core.ContextSnapshot, prior, kind string, divergence []core.ContextAuthorityDivergence) core.ContextFreshness {
	events, err := s.Store.ListCompactEvents(ctx, order.TaskID)
	history := store.ContextHistory(events, order)
	f := core.WithAuthorityDivergence(store.ProjectContext(snapshot, history, prior), divergence)
	f.ObservedAt = time.Now().UTC()
	if err != nil {
		f.Diagnostic = "observation_unavailable"
		return core.BoundContextFreshness(f)
	}
	if order.State != core.WorkOrderClaimed {
		f.Diagnostic = "observation_not_recorded"
		return f
	}
	bounded := core.BoundContextFreshness(core.ContextFreshness{Snapshot: snapshot}).Snapshot
	receipt, e := s.recordContext(ctx, order, core.ContextObservation{Kind: kind, PriorRevision: prior, SelectionRevision: snapshot.Revision, Snapshot: &bounded, Outcome: "available", ComparisonStatus: f.ComparisonStatus, UnfetchedAdditions: f.UnfetchedAdditions, Truncated: f.Truncated || snapshot.IncompleteCoverage})
	if e != nil {
		f.Diagnostic = "observation_unavailable"
	} else {
		f.ObservationRecorded = true
		f.ObservationID = receipt.ID
		f.ObservedAt = receipt.ObservedAt
	}
	return core.BoundContextFreshness(f)
}
func (s *Service) refreshContext(ctx context.Context, order core.WorkOrder, prior, kind string) core.ContextFreshness {
	lineage, err := s.lineageForOrder(ctx, order)
	if err != nil {
		return core.ContextFreshness{SelectionSchema: 1, ComparisonStatus: "unavailable", Diagnostic: "refresh_unavailable"}
	}
	snapshot, err := s.freshnessSnapshot(ctx, order, lineage.Snapshot)
	if err != nil {
		return core.ContextFreshness{SelectionSchema: 1, ComparisonStatus: "unavailable", Diagnostic: "refresh_unavailable"}
	}
	var divergence []core.ContextAuthorityDivergence
	var comparisonErr error
	if order.Stage == core.StageVerify {
		divergence, comparisonErr = s.authorityDivergence(ctx, order)
	}
	f := s.observeContext(ctx, order, snapshot, prior, kind, divergence)
	if comparisonErr != nil && f.Diagnostic == "" {
		f.Diagnostic = "authority_comparison_unavailable"
	}
	return f
}

// authorityDivergence compares a claimed verify order's pinned snapshots with
// the task's live served requirements and governance. It only reads: the pins
// stay fixed for the claim, and only a later claim re-pins them
// (component-context-freshness, Pinned verify authority).
func (s *Service) authorityDivergence(ctx context.Context, order core.WorkOrder) ([]core.ContextAuthorityDivergence, error) {
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	var cfg *config.Config
	if s.ConfigProvider != nil {
		if cfg, err = s.config(ctx); err != nil {
			return nil, err
		}
	}
	live, err := store.ServedRequirementsForTask(ctx, s.Store, task.ID, config.ServedRequirementAuthorityNodes(cfg))
	if err != nil {
		return nil, err
	}
	governance, err := store.GovernanceForTask(ctx, s.Store, task.ID, task.Repo)
	if err != nil {
		return nil, err
	}
	return core.CompareContextAuthority(order.ServedRequirementSnapshot, live.Requirements, order.GovernanceSnapshot, &governance), nil
}

// RefreshContext compares the claim's context with its earlier observations
// and records what it saw. It reads no task body, plan, design text, or
// snapshot: identities, versions, digests, and sizes answer the comparison.
func (s *Service) RefreshContext(ctx context.Context, id, session, prior string) (core.ContextFreshness, error) {
	if prior != "" && !core.ValidContextRevision(prior) {
		return core.ContextFreshness{}, store.Refusef("invalid prior_revision")
	}
	order, _, err := s.claimBoundOrder(ctx, id, session, claimRefresh)
	if err != nil {
		return core.ContextFreshness{}, store.ErrWorkOrderClaimUnauthorized
	}
	task, err := s.Store.GetDeliveryTask(ctx, order.TaskID)
	if err != nil {
		return core.ContextFreshness{}, store.ErrWorkOrderClaimUnauthorized
	}
	if err = store.ValidateContextClaim(ctx, task, order, order.AttemptID, session, time.Now()); err != nil {
		return core.ContextFreshness{}, err
	}
	f := s.refreshClaimContext(ctx, task, order, prior)
	latest, _, err := s.claimBoundOrder(ctx, id, session, claimRefresh)
	if err != nil || latest.AttemptID != order.AttemptID {
		return core.ContextFreshness{}, store.ErrWorkOrderClaimUnauthorized
	}
	if err = store.ValidateContextClaim(ctx, task, latest, order.AttemptID, session, time.Now()); err != nil {
		return core.ContextFreshness{}, err
	}
	return f, nil
}

// refreshClaimContext is refreshContext over the thin delivery reads. Its
// selection equals the one that get_work_order records, so the two compare.
func (s *Service) refreshClaimContext(ctx context.Context, task core.Task, order core.WorkOrder, prior string) core.ContextFreshness {
	unavailable := core.ContextFreshness{SelectionSchema: 1, ComparisonStatus: "unavailable", Diagnostic: "refresh_unavailable"}
	options := lineagecontext.Options{Task: &task}
	if lineagecontext.HasParentItem(task) {
		record, found, err := s.Store.GetClaimDelivery(ctx, order.ID, order.AttemptID)
		if err != nil || !found {
			// An older server made this claim and saved no parent descriptor.
			// Without it the selection cannot be compared, as with a missing
			// baseline. An observation of a selection without the parent item
			// would mislead the next comparison, so none is recorded.
			return unavailable
		}
		options.ParentItem = &record.Parent
	}
	pinned := order.Stage == core.StageReview || order.Stage == core.StageVerify
	var authority store.DeliveryAuthority
	if pinned {
		var err error
		authority, err = s.Store.GetDeliveryAuthority(ctx, order.ID)
		if err != nil || authority.Requirements == nil || authority.Governance == nil {
			return unavailable
		}
		options.PinnedRequirements = authority.Requirements
	}
	cfg, err := s.optionalConfig(ctx)
	if err != nil {
		return unavailable
	}
	lineage, err := lineagecontext.AssembleWithOptions(ctx, s.Store, lineagecontext.BudgetFromConfig(cfg), workOrderLineageRoots(order), order.TaskID, true, options)
	if err != nil {
		return unavailable
	}
	var snapshot core.ContextSnapshot
	var divergence []core.ContextAuthorityDivergence
	var comparisonErr error
	if pinned {
		snapshot = core.WithContextAuthority(lineage.Snapshot, "pinned", authority.Requirements, authority.Governance)
		if order.Stage == core.StageVerify {
			var live []core.ServedRequirementContext
			var governance *core.GovernanceSnapshot
			if live, governance, comparisonErr = s.liveDeliveryAuthority(ctx, cfg, task, true); comparisonErr == nil {
				divergence = core.CompareContextAuthority(authority.Requirements, live, authority.Governance, governance)
			}
		}
	} else {
		live, governance, err := s.liveDeliveryAuthority(ctx, cfg, task, order.Stage == core.StageImplement)
		if err != nil {
			return unavailable
		}
		snapshot = core.WithContextAuthority(lineage.Snapshot, "live", live, governance)
	}
	f := s.observeContext(ctx, order, snapshot, prior, "context.refresh_observed", divergence)
	if comparisonErr != nil && f.Diagnostic == "" {
		f.Diagnostic = "authority_comparison_unavailable"
	}
	return f
}

// liveDeliveryAuthority resolves the task's current requirement versions and,
// when designs is set, its current design versions without any design text.
func (s *Service) liveDeliveryAuthority(ctx context.Context, cfg *config.Config, task core.Task, designs bool) ([]core.ServedRequirementContext, *core.GovernanceSnapshot, error) {
	served, err := store.ServedRequirementsForDeliveryTask(ctx, s.Store, task, config.ServedRequirementAuthorityNodes(cfg))
	if err != nil || !designs {
		return served.Requirements, nil, err
	}
	events, err := s.Store.ListTaskDesignContextEvents(ctx, task.ID)
	if err != nil {
		return nil, nil, err
	}
	_, attached := store.ActiveTaskContextReferences(events)
	live, err := s.Store.GetLiveDeliveryMetadata(ctx, task.Repo, attached)
	if err != nil {
		return nil, nil, err
	}
	return served.Requirements, &core.GovernanceSnapshot{Designs: live.Designs}, nil
}

// optionalConfig returns the workspace configuration, or nil when the service
// has no provider.
func (s *Service) optionalConfig(ctx context.Context) (*config.Config, error) {
	if s.ConfigProvider == nil {
		return nil, nil
	}
	return s.config(ctx)
}

// workOrderLineageRoots are the graph roots of one order's context.
func workOrderLineageRoots(order core.WorkOrder) []core.LineageNode {
	return []core.LineageNode{
		{Type: core.LineageTask, ID: order.TaskID},
		{Type: core.LineageWorkOrder, ID: order.ID},
	}
}
