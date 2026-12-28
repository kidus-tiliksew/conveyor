package core

import (
	"strings"
	"testing"
)

// An architecture decision states each of its three sections, in a field or as
// text under the section's heading.
func TestArchitectureDecisionSections(t *testing.T) {
	const target, transition, rollback = "## Target state\n\nTwo services.\n\n", "## Transition rules\n\n1. Move reads first.\n\n", "## Rollback plan\n\nRoute back.\n"
	for name, test := range map[string]struct {
		context string
		fields  [3]string
		missing string
	}{
		"headings with text":      {context: target + transition + rollback},
		"fields only":             {context: "C.", fields: [3]string{"A.", "B.", "C."}},
		"field fills a heading":   {context: "## Target state\n\n" + transition + rollback, fields: [3]string{"A.", "", ""}},
		"fields and one heading":  {context: rollback, fields: [3]string{"A.", "B.", ""}},
		"text under a subheading": {context: "## Target state\n\n### Services\n\nTwo.\n\n" + transition + rollback},
		"a diagram is text":       {context: "## Target state\n\n```mermaid\na --> b\n```\n\n" + transition + rollback},

		"headings only":             {context: "## Target state\n\n## Transition rules\n\n## Rollback plan\n", missing: "target_state"},
		"empty target state":        {context: "Intro.\n\n## Target state\n\n" + transition + rollback, missing: "target_state"},
		"empty transition rules":    {context: target + "## Transition rules\n\n" + rollback, missing: "transition_rules"},
		"empty rollback plan":       {context: target + transition + "## Rollback plan\n\n   \n", missing: "rollback_plan"},
		"subheading without text":   {context: target + transition + "## Rollback plan\n\n### Steps\n", missing: "rollback_plan"},
		"marks without text":        {context: target + transition + "## Rollback plan\n\n1.\n- \n---\n", missing: "rollback_plan"},
		"empty fence":               {context: target + transition + "## Rollback plan\n\n```\n\n```\n", missing: "rollback_plan"},
		"heading inside a fence":    {context: target + transition + "```\n" + rollback + "```\n", missing: "rollback_plan"},
		"blank field, no heading":   {context: target + transition, fields: [3]string{"", "", "  "}, missing: "rollback_plan"},
		"no section at all":         {context: "C.", missing: "target_state"},
		"text under a later parent": {context: target + transition + "## Rollback plan\n\n## Notes\n\nText.\n", missing: "rollback_plan"},
	} {
		_, err := NormalizeDecision(Decision{Statement: "S.", Context: test.context, AlternativesRejected: "A.", Origin: DecisionOriginOperator, Kind: DecisionArchitecture,
			Summary: "S.", RequirementIDs: []string{"req-a"}, TargetState: test.fields[0], TransitionRules: test.fields[1], RollbackPlan: test.fields[2]})
		if (err == nil) != (test.missing == "") || (err != nil && !strings.Contains(err.Error(), "requires "+test.missing+",")) {
			t.Errorf("%s: error=%v, want missing %q", name, err, test.missing)
		}
	}
}
