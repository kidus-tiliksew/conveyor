package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const factoryDecisionsField = "factory_decisions"

// factoryDecisionsWriters are the only tools that take the field. Every other
// tool refuses it by presence, so no caller believes that a dropped decision was
// recorded.
var factoryDecisionsWriters = map[string]bool{"submit_plan": true, "submit_for_review": true}

func refuseMisplacedFactoryDecisions(tool string, args map[string]any) error {
	if _, supplied := args[factoryDecisionsField]; !supplied || factoryDecisionsWriters[tool] {
		return nil
	}
	return invalidToolArgument(mcpArgumentRefusal("factory_decisions_misplaced", "Send factory_decisions only with submit_plan or submit_for_review.",
		"Conveyor recorded no decision.", fmt.Errorf("%s takes no factory_decisions", tool)))
}

// factoryDecisionInput holds decision content alone. Authorship, ownership,
// status, policy and task come from the server, so a field that names one of
// them is unknown here and refused.
type factoryDecisionInput struct {
	Kind                 core.DecisionKind    `json:"kind"`
	Summary              string               `json:"summary"`
	Statement            string               `json:"statement"`
	Context              string               `json:"context"`
	AlternativesRejected string               `json:"alternatives_rejected"`
	RequirementIDs       []string             `json:"requirement_ids"`
	Governs              []core.GovernedScope `json:"governs"`
	Supersedes           string               `json:"supersedes"`
	TargetState          string               `json:"target_state"`
	TransitionRules      string               `json:"transition_rules"`
	RollbackPlan         string               `json:"rollback_plan"`
}

func factoryDecisionsArg(args map[string]any, unchanged string) ([]core.Decision, error) {
	value, present := args[factoryDecisionsField]
	if !present {
		return nil, nil
	}
	refuse := func(err error) error {
		return mcpArgumentRefusal("factory_decisions_shape", "Send factory_decisions as an array of decisions with the declared fields.", unchanged, err)
	}
	if _, isArray := value.([]any); !isArray {
		return nil, refuse(errors.New("factory_decisions must be an array"))
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, refuse(fmt.Errorf("factory_decisions must be an array: %w", err))
	}
	var inputs []factoryDecisionInput
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&inputs); err != nil {
		return nil, refuse(fmt.Errorf("invalid factory_decisions: %w", err))
	}
	if len(inputs) > store.MaxTaskDecisions {
		return nil, refuse(fmt.Errorf("factory_decisions holds at most %d decisions", store.MaxTaskDecisions))
	}
	decisions := make([]core.Decision, 0, len(inputs))
	for _, input := range inputs {
		if input.Kind != core.DecisionStandard && input.Kind != core.DecisionArchitecture {
			return nil, refuse(errors.New("each factory decision states kind standard or architecture"))
		}
		decisions = append(decisions, core.Decision{
			Kind: input.Kind, Summary: input.Summary, Statement: input.Statement, Context: input.Context, AlternativesRejected: input.AlternativesRejected,
			RequirementIDs: input.RequirementIDs, Governs: input.Governs, Supersedes: strings.TrimSpace(input.Supersedes),
			TargetState: input.TargetState, TransitionRules: input.TransitionRules, RollbackPlan: input.RollbackPlan,
		})
	}
	return decisions, nil
}

var factoryDecisionsSchema = map[string]any{
	"type": "array", "maxItems": store.MaxTaskDecisions,
	"items": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"kind":                  map[string]any{"type": "string", "enum": []string{"standard", "architecture"}, "description": "standard is a routine local choice. architecture sets a structural boundary or a transition. When you cannot tell, ask a person instead."},
			"summary":               map[string]any{"type": "string", "description": "What the choice means for the product, in plain words."},
			"statement":             map[string]any{"type": "string"},
			"context":               map[string]any{"type": "string", "description": "The reasons, with an Effects heading over the accepted line for each of Requirements, Cost, Data access, and Irreversible acts. The work order shows the exact lines. Any other wording counts as an unknown effect."},
			"alternatives_rejected": map[string]any{"type": "string"},
			"requirement_ids":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Confirmed requirement document IDs. Give at least one here or in governs."},
			"governs": map[string]any{"type": "array", "items": map[string]any{"type": "object",
				"properties": map[string]any{"repository": map[string]any{"type": "string"}, "paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
				"required":   []string{"repository", "paths"}, "additionalProperties": false}},
			"supersedes":       map[string]any{"type": "string", "description": "An active factory-owned decision that this one replaces on merge."},
			"target_state":     map[string]any{"type": "string"},
			"transition_rules": map[string]any{"type": "string"},
			"rollback_plan":    map[string]any{"type": "string"},
		},
		"required":             []string{"kind", "summary", "statement", "context", "alternatives_rejected"},
		"additionalProperties": false,
	},
}

var decisionCoverageSchema = map[string]any{
	"type": "array", "maxItems": store.MaxTaskDecisions,
	"items": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decision_id": map[string]any{"type": "string"},
			"judgment":    map[string]any{"type": "string", "enum": []string{"accepted", "rejected"}},
			"summary":     map[string]any{"type": "string"},
		},
		"required":             []string{"decision_id", "judgment", "summary"},
		"additionalProperties": false,
	},
}
