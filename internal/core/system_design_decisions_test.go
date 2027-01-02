package core

import (
	"reflect"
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

// A link set is checked and put in order the same way on its own and inside a
// whole decision, so a person who replaces a decision's links meets the rules
// of a proposal.
func TestNormalizeDecisionLinks(t *testing.T) {
	want := DecisionLinks{
		RequirementIDs: []string{"req-a", "req-b"},
		Governs:        []GovernedScope{{Repository: "app", Paths: []string{"cmd/**", "src/**"}}, {Repository: "web", Paths: []string{"ui/*.ts"}}},
	}
	messy := DecisionLinks{
		RequirementIDs: []string{" req-b ", "req-a", "req-b"},
		Governs: []GovernedScope{
			{Repository: "web", Paths: []string{"ui/*.ts"}},
			{Repository: " app ", Paths: []string{"src/**", `cmd\**`}},
			{Repository: "app", Paths: []string{"src/**"}},
		},
	}
	got, err := NormalizeDecisionLinks(messy)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("links=%+v err=%v, want %+v", got, err, want)
	}
	if !got.Equal(want) || got.Equal(DecisionLinks{RequirementIDs: want.RequirementIDs}) {
		t.Fatal("equal links compare unequal, or unequal links compare equal")
	}
	decision, err := NormalizeDecision(Decision{Statement: "S.", Context: "C.", AlternativesRejected: "A.", Summary: "S.", Origin: DecisionOriginOperator, RequirementIDs: messy.RequirementIDs, Governs: messy.Governs})
	if err != nil || !reflect.DeepEqual(decision.Links(), want) {
		t.Fatalf("decision links=%+v err=%v", decision.Links(), err)
	}
	// Either category alone is enough, and an empty list clears it.
	for name, links := range map[string]DecisionLinks{
		"requirements only": {RequirementIDs: []string{"req-a"}, Governs: []GovernedScope{}},
		"paths only":        {RequirementIDs: []string{}, Governs: []GovernedScope{{Repository: "app", Paths: []string{"**"}}}},
	} {
		got, err := NormalizeDecisionLinks(links)
		if err != nil || (len(got.RequirementIDs) == 0) == (len(got.Governs) == 0) {
			t.Errorf("%s: links=%+v err=%v", name, got, err)
		}
		if got.RequirementIDs != nil && len(got.RequirementIDs) == 0 || got.Governs != nil && len(got.Governs) == 0 {
			t.Errorf("%s: an empty list stays non-nil: %+v", name, got)
		}
	}
	for name, links := range map[string]DecisionLinks{
		"nothing":               {},
		"empty lists":           {RequirementIDs: []string{}, Governs: []GovernedScope{}},
		"malformed requirement": {RequirementIDs: []string{"req/other"}},
		"blank requirement":     {RequirementIDs: []string{"  "}},
		"blank repository":      {Governs: []GovernedScope{{Repository: " ", Paths: []string{"**"}}}},
		"repository path":       {Governs: []GovernedScope{{Repository: "org/app", Paths: []string{"**"}}}},
		"no path":               {Governs: []GovernedScope{{Repository: "app", Paths: []string{}}}},
		"absolute path":         {Governs: []GovernedScope{{Repository: "app", Paths: []string{"/etc/**"}}}},
		"escaping path":         {Governs: []GovernedScope{{Repository: "app", Paths: []string{"a/../../b"}}}},
		"parent path":           {Governs: []GovernedScope{{Repository: "app", Paths: []string{"a/.."}}}},
		"character class":       {Governs: []GovernedScope{{Repository: "app", Paths: []string{"src/[ab].go"}}}},
		"one bad among good":    {RequirementIDs: []string{"req-a"}, Governs: []GovernedScope{{Repository: "app", Paths: []string{"src/**", "../out"}}}},
	} {
		if got, err := NormalizeDecisionLinks(links); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}
