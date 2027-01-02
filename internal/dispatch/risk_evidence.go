package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// HeadRiskOrderEvidence records what one head's submission or refresh brings
// for its risk order. It copies the governing requirement and design versions
// and acceptance criteria that verification selects kits with, the
// requirement version changes since the previous head risk order, and the
// decisions the submission recorded. decisions is the submitted batch, and nil
// for a refresh, which records none. Each fact it cannot read is named in
// Unavailable with a nil list, never an empty one. It reads the store only and
// writes nothing, so the caller attaches the result to the order request.
func HeadRiskOrderEvidence(ctx context.Context, st store.Store, cfg *config.Config, task core.Task, decisions []core.Decision) *core.RiskOrderEvidence {
	evidence := &core.RiskOrderEvidence{ChangedDecisions: []core.RiskChangedDecision{}}
	unavailable := func(fact string, err error) {
		evidence.Unavailable = append(evidence.Unavailable, core.RiskFactDiagnostic{Fact: fact, Message: riskReasonText(err.Error())})
	}
	for _, decision := range decisions {
		evidence.ChangedDecisions = append(evidence.ChangedDecisions, core.RiskChangedDecision{Kind: string(decision.Kind), Summary: decision.Summary, Statement: decision.Statement})
	}
	served, servedErr := store.ServedRequirementsForDeliveryTask(ctx, st, task, config.ServedRequirementAuthorityNodes(cfg))
	governance, governanceErr := store.GovernanceForTask(ctx, st, task.ID, task.Repo)
	switch {
	case servedErr != nil:
		unavailable("selection_pins", servedErr)
	case governanceErr != nil:
		unavailable("selection_pins", governanceErr)
	default:
		evidence.SelectionPins, evidence.Criteria = riskSelectionPins(served.Requirements, governance.Designs)
	}
	if servedErr != nil {
		unavailable("changed_requirements", servedErr)
		return evidence
	}
	current := map[string]int{}
	for _, requirement := range served.Requirements {
		current[requirement.ID] = requirement.Version
	}
	baseline, first, err := riskRequirementBaseline(ctx, st, task.ID)
	if err != nil {
		unavailable("changed_requirements", err)
		return evidence
	}
	evidence.ChangedRequirements = riskRequirementChanges(baseline, current, first)
	return evidence
}

// riskSelectionPins returns the pins and criteria that verification selects
// kits with: each served requirement version and governing design version,
// and each valid acceptance criterion of a served requirement version.
func riskSelectionPins(requirements []core.ServedRequirementContext, designs []core.GovernanceDesignContext) ([]core.RiskEvidencePin, []core.RiskEvidencePin) {
	pins, criteria := []core.RiskEvidencePin{}, []core.RiskEvidencePin{}
	seen := map[core.RiskEvidencePin]bool{}
	for _, requirement := range requirements {
		pins = append(pins, core.RiskEvidencePin{Kind: verification.PinRequirement, DocumentID: requirement.ID, Version: requirement.Version})
		for _, statement := range requirement.Statements {
			for _, criterion := range statement.AcceptanceCriteria {
				pin := core.RiskEvidencePin{Kind: verification.PinAcceptanceCriterion, DocumentID: requirement.ID, Version: requirement.Version, AcceptanceCriterionID: criterion.ID}
				if !verification.ValidCriterionID(criterion.ID) || seen[pin] {
					continue
				}
				seen[pin] = true
				criteria = append(criteria, pin)
			}
		}
	}
	for _, design := range designs {
		pins = append(pins, core.RiskEvidencePin{Kind: verification.PinSystemDesign, DocumentID: design.ID, Version: design.Version})
	}
	return pins, criteria
}

// riskRequirementBaseline returns the requirement versions that the task's
// previous head risk order recorded. A task without one compares with the
// versions its requirement context records name, and first is then true.
func riskRequirementBaseline(ctx context.Context, st store.Store, taskID string) (map[string]int, bool, error) {
	orders, err := st.ListTaskRiskOrders(ctx, taskID)
	if err != nil {
		return nil, false, err
	}
	var previous *core.RiskOrder
	for i := range orders {
		order := &orders[i]
		if order.Subject.HeadSHA == "" || order.Evidence == nil || order.Evidence.SelectionPins == nil {
			continue
		}
		if previous == nil || order.CreatedAt.After(previous.CreatedAt) || (order.CreatedAt.Equal(previous.CreatedAt) && order.Order.ID > previous.Order.ID) {
			previous = order
		}
	}
	baseline := map[string]int{}
	if previous != nil {
		for _, pin := range previous.Evidence.SelectionPins {
			if pin.Kind == verification.PinRequirement {
				baseline[pin.DocumentID] = pin.Version
			}
		}
		return baseline, false, nil
	}
	events, err := st.ListTaskContextEvents(ctx, taskID)
	if err != nil {
		return nil, false, err
	}
	for _, event := range events {
		var payload struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.ID == "" {
			continue
		}
		switch event.Kind {
		case store.TaskContextRequirementAdded, store.TaskContextRequirementActive:
			baseline[payload.ID] = payload.Version
		case store.TaskContextRequirementRemoved:
			delete(baseline, payload.ID)
		}
	}
	return baseline, true, nil
}

// riskRequirementChanges compares served requirement versions with a
// baseline. After an earlier head risk order it reports additions, removals,
// and version moves. For the first one the baseline is the task's attachment
// records, which need not list every served requirement, so only a version
// move of a requirement in both counts as a change.
func riskRequirementChanges(baseline, current map[string]int, first bool) []core.RiskChangedRequirement {
	changes := []core.RiskChangedRequirement{}
	for id, version := range current {
		before, known := baseline[id]
		switch {
		case known && before != 0 && before != version:
			changes = append(changes, core.RiskChangedRequirement{ID: id, Change: core.RiskRequirementVersionChanged, FromVersion: before, ToVersion: version})
		case !known && !first:
			changes = append(changes, core.RiskChangedRequirement{ID: id, Change: core.RiskRequirementAdded, ToVersion: version})
		}
	}
	if !first {
		for id, version := range baseline {
			if _, still := current[id]; !still {
				changes = append(changes, core.RiskChangedRequirement{ID: id, Change: core.RiskRequirementRemoved, FromVersion: version})
			}
		}
	}
	slices.SortFunc(changes, func(a, b core.RiskChangedRequirement) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), strings.Compare(a.Change, b.Change))
	})
	return changes
}
