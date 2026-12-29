package core

import (
	"slices"
	"strings"
	"testing"
)

func TestAssessDecisionSafety(t *testing.T) {
	effects := func(change ...string) string {
		text := "Reasons.\n\n## Effects\n\n- Requirements: None. The reader keeps every promise.\n- Cost: None. The reader uses the standard library.\n- Data access: None. The same people see each file.\n- Irreversible acts: None. A later change restores the second reader.\n"
		return strings.NewReplacer(change...).Replace(text)
	}
	cost := func(line string) string { return effects("None. The reader uses the standard library.", line) }
	decision := func(change func(*Decision)) Decision {
		d := Decision{Summary: "One reader parses every file.", Statement: "Use one reader.", Context: effects(), AlternativesRejected: "Buy a paid parser.",
			Governs: []GovernedScope{{Repository: "app", Paths: []string{"internal/reader/**"}}}}
		if change != nil {
			change(&d)
		}
		return d
	}
	text := func(statement string) Decision { return decision(func(d *Decision) { d.Statement = statement }) }
	context := func(context string) Decision { return decision(func(d *Decision) { d.Context = context }) }
	path := func(repository, glob string) Decision {
		return decision(func(d *Decision) { d.Governs = []GovernedScope{{Repository: repository, Paths: []string{glob}}} })
	}
	for name, test := range map[string]struct {
		decision Decision
		gap      bool
		stops    []DecisionStop
	}{
		"clear":                       {decision: decision(nil)},
		"requirement link only":       {decision: decision(func(d *Decision) { d.Governs, d.RequirementIDs = nil, []string{"req-a"} })},
		"no effects":                  {decision: context("It is safe."), gap: true},
		"one effect missing":          {decision: context(effects("- Cost: None. The reader uses the standard library.\n", "")), gap: true},
		"none without a reason":       {decision: context(effects("None. The reader uses the standard library.", "None.")), gap: true},
		"effects outside the heading": {decision: context(strings.Replace(effects(), "## Effects", "Effects", 1)), gap: true},
		"effects inside a fence":      {decision: context("```\n" + effects() + "```\n"), gap: true},
		"stated cost":                 {decision: context(effects("None. The reader uses the standard library.", "Ten dollars each month.")), stops: []DecisionStop{DecisionStopCost}},
		"reason contradicts none":     {decision: context(cost("None. Use a paid subscription for the reader at $50 per month.")), stops: []DecisionStop{DecisionStopCost}},
		"reason names another effect": {decision: context(cost("None. The reader permanently deletes old files.")), stops: []DecisionStop{DecisionStopIrreversible}},
		"not sure":                    {decision: context(cost("None. Not sure.")), gap: true},
		"doubt in a long reason":      {decision: context(cost("None. The reader is probably free for this file.")), gap: true},
		"not checked":                 {decision: context(cost("None. The price of the reader was not checked.")), gap: true},
		"too short":                   {decision: context(cost("None. Free reader.")), gap: true},
		"about no choice":             {decision: context(cost("None. Everything here is free of money.")), gap: true},
		"text contradicts the line":   {decision: text("Use the paid tier."), stops: []DecisionStop{DecisionStopCost}},
		"requirement change":          {decision: text("Relax the retention requirement."), stops: []DecisionStop{DecisionStopRequirement}},
		"access":                      {decision: text("Give guests read permissions."), stops: []DecisionStop{DecisionStopDataAccess}},
		"irreversible":                {decision: text("Drop the old events table."), stops: []DecisionStop{DecisionStopIrreversible}},
		"overrides another decision":  {decision: text("This replaces DEC-12."), stops: []DecisionStop{DecisionStopHumanOwned}},
		"names its own predecessor":   {decision: decision(func(d *Decision) { d.Statement, d.Supersedes = "This replaces DEC-12.", "DEC-12" })},
		"sensitive path":              {decision: path("app", "internal/auth/session.go"), stops: []DecisionStop{DecisionStopDataAccess}},
		"migration path":              {decision: path("app", "db/migrations/**"), stops: []DecisionStop{DecisionStopIrreversible}},
		"similar path name":           {decision: path("app", "internal/author/list.go")},
		"every path":                  {decision: path("app", "**/*.go"), gap: true},
		"another repository":          {decision: path("other", "internal/reader/**"), gap: true},
	} {
		policy := AssessDecisionSafety(test.decision, "app")
		if (policy.SafetyGap != "") != test.gap || policy.SafetyAssessed == test.gap || (!test.gap && !slices.Equal(policy.Stops, test.stops)) {
			t.Errorf("%s: policy=%+v", name, policy)
		}
		policy.Modes = DecisionModes{Task: DecisionModeProductOnly}
		if permitted := policy.Refusal(test.decision.Kind) == ""; permitted != (!test.gap && len(test.stops) == 0) {
			t.Errorf("%s: permitted=%t", name, permitted)
		}
	}
	if policy := AssessDecisionSafety(decision(nil), ""); policy.SafetyAssessed {
		t.Error("an unknown repository passed")
	}
}
