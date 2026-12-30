package core

import (
	"slices"
	"strings"
	"testing"
)

var acceptedClaims = map[string]string{
	"Requirements":      "None. No confirmed requirement changes for <links>.",
	"Cost":              "None. No money is spent for <links>.",
	"Data access":       "None. Nobody gains or loses access to data for <links>.",
	"Irreversible acts": "None. A later commit restores the present state without loss for <links>.",
}

func effectsContext(links string, changed map[string]string) string {
	text := "Reasons.\n\n## Effects\n"
	for _, label := range []string{"Requirements", "Cost", "Data access", "Irreversible acts"} {
		line, replaced := changed[label]
		if !replaced {
			line = strings.ReplaceAll(acceptedClaims[label], "<links>", links)
		}
		text += "\n- " + label + ": " + line
	}
	return text + "\n"
}

const readerPath = "internal/reader/**"

func readerDecision(change func(*Decision)) Decision {
	d := Decision{Summary: "One reader parses every file.", Statement: "Use one reader.", Context: effectsContext(readerPath, nil), AlternativesRejected: "Buy a paid parser.",
		Governs: []GovernedScope{{Repository: "app", Paths: []string{readerPath}}}}
	if change != nil {
		change(&d)
	}
	return d
}

func TestAssessDecisionSafety(t *testing.T) {
	line := func(label, line string) Decision {
		return readerDecision(func(d *Decision) { d.Context = effectsContext(readerPath, map[string]string{label: line}) })
	}
	text := func(statement string) Decision { return readerDecision(func(d *Decision) { d.Statement = statement }) }
	context := func(context string) Decision { return readerDecision(func(d *Decision) { d.Context = context }) }
	path := func(repository, glob string) Decision {
		return readerDecision(func(d *Decision) {
			d.Governs, d.Context = []GovernedScope{{Repository: repository, Paths: []string{glob}}}, effectsContext(glob, nil)
		})
	}
	linked := func(links string) Decision {
		return readerDecision(func(d *Decision) {
			d.RequirementIDs, d.Context = []string{"req-read", "req-reader"}, effectsContext(links, nil)
		})
	}
	for name, test := range map[string]struct {
		decision Decision
		gap      bool
		stop     DecisionStop
	}{
		"clear": {decision: readerDecision(nil)},
		"requirement link only": {decision: readerDecision(func(d *Decision) {
			d.Governs, d.RequirementIDs, d.Context = nil, []string{"req-a"}, effectsContext("req-a", nil)
		})},
		"every link named":     {decision: linked("`req-reader`, req-read, and " + readerPath)},
		"links with and":       {decision: linked("req-read and req-reader and " + readerPath)},
		"another case":         {decision: line("Cost", "none.  no Money is spent for "+readerPath)},
		"rejected alternative": {decision: readerDecision(func(d *Decision) { d.AlternativesRejected = "A service that costs 500 USD annually." })},

		"a link is missing":      {decision: linked("req-reader, " + readerPath), gap: true},
		"only a longer link":     {decision: linked("req-reader, req-reader, " + readerPath), gap: true},
		"a link too many":        {decision: linked("req-read, req-reader, req-other, " + readerPath), gap: true},
		"words after the links":  {decision: line("Cost", "None. No money is spent for "+readerPath+" this year."), gap: true},
		"a second sentence":      {decision: line("Cost", "None. No money is spent for "+readerPath+". Later it is."), gap: true},
		"no effects":             {decision: context("It is safe."), gap: true},
		"claims outside heading": {decision: context(strings.Replace(effectsContext(readerPath, nil), "## Effects", "Effects", 1)), gap: true},
		"claims inside a fence":  {decision: context("```\n" + effectsContext(readerPath, nil) + "```\n"), gap: true},
		"every path":             {decision: path("app", "**/*.go"), gap: true},
		"another repository":     {decision: path("other", readerPath), gap: true},

		"stated effect":              {decision: line("Cost", "Ten dollars each month."), stop: DecisionStopCost},
		"override of a decision":     {decision: text("This replaces DEC-12."), stop: DecisionStopHumanOwned},
		"names its own predecessor":  {decision: readerDecision(func(d *Decision) { d.Statement, d.Supersedes = "This replaces DEC-12.", "DEC-12" })},
		"sensitive path":             {decision: path("app", "internal/auth/session.go"), stop: DecisionStopDataAccess},
		"migration path":             {decision: path("app", "db/migrations/**"), stop: DecisionStopIrreversible},
		"similar path name":          {decision: path("app", "internal/author/list.go")},
		"accepted claim, paid text":  {decision: text("Use the paid tier."), stop: DecisionStopCost},
		"accepted claim, 500 USD":    {decision: text("The reader costs 500 USD annually."), stop: DecisionStopCost},
		"accepted claim, guests":     {decision: text("Guests can now read every file."), stop: DecisionStopDataAccess},
		"accepted claim, drop table": {decision: text("Drop the old events table."), stop: DecisionStopIrreversible},
		"accepted claim, relaxed":    {decision: text("Relax the retention requirement."), stop: DecisionStopRequirement},
		"effect in the rollback":     {decision: readerDecision(func(d *Decision) { d.RollbackPlan = "Purge the old files." }), stop: DecisionStopIrreversible},
		"text touches cost":          {decision: text("The reader has a yearly price."), gap: true},
		"text touches access":        {decision: text("Customers now see each file."), gap: true},
		"text touches loss":          {decision: text("The old files are lost."), gap: true},
		"text touches a promise":     {decision: text("The reader skips the retention promise."), gap: true},
	} {
		policy := AssessDecisionSafety(test.decision, "app")
		if test.gap && policy.SafetyGap == "" || !test.gap && test.stop == "" && policy.SafetyGap != "" || policy.SafetyAssessed != (policy.SafetyGap == "") {
			t.Errorf("%s: policy=%+v", name, policy)
		}
		if test.stop != "" && !slices.Contains(policy.Stops, test.stop) || test.stop == "" && !test.gap && len(policy.Stops) != 0 {
			t.Errorf("%s: stops=%v, want %q", name, policy.Stops, test.stop)
		}
		policy.Modes = DecisionModes{Task: DecisionModeProductOnly}
		if permitted := policy.Refusal(test.decision.Kind) == ""; permitted != (!test.gap && test.stop == "") {
			t.Errorf("%s: permitted=%t", name, permitted)
		}
	}
	if policy := AssessDecisionSafety(readerDecision(nil), ""); policy.SafetyAssessed {
		t.Error("an unknown repository passed")
	}
}

// Only the accepted claim of its own effect rules an effect out. Every other
// line refuses the choice, whatever it says after "None".
func TestAssessDecisionSafetyAcceptsNoOtherWording(t *testing.T) {
	lines := []string{
		"", "None", "None.", "None. Not sure.", "None. No.", "None, really.",
		"None. The reader costs 500 USD annually.",
		"None. Guests can now read every file.",
		"None. Use a paid subscription for the reader at $50 per month.",
		"None. The reader bills the team five hundred each year.",
		"None. Every contractor sees the reader output.",
		"None. The reader wipes old files.",
		"None. The reader uses the standard library.",
		"None. The reader stays as it is today.",
		"None. No money is spent.",
		"None. No money is spent for the reader.",
		"None. No money is spent for " + readerPath + " except 500 USD annually.",
	}
	for label := range acceptedClaims {
		wrong := slices.Clone(lines)
		for other, claim := range acceptedClaims {
			if other != label {
				wrong = append(wrong, strings.ReplaceAll(claim, "<links>", readerPath))
			}
		}
		for _, line := range wrong {
			d := readerDecision(func(d *Decision) { d.Context = effectsContext(readerPath, map[string]string{label: line}) })
			policy := AssessDecisionSafety(d, "app")
			policy.Modes = DecisionModes{Task: DecisionModeProductOnly}
			if policy.SafetyAssessed || policy.Refusal(d.Kind) == "" {
				t.Errorf("%s: %q was accepted", label, line)
			}
		}
	}
}

// The lines that a work order shows an author are the lines that pass.
func TestDecisionEffectsExampleIsAccepted(t *testing.T) {
	d := readerDecision(func(d *Decision) { d.Context = strings.ReplaceAll(DecisionEffectsExample, "<links>", readerPath) })
	if policy := AssessDecisionSafety(d, "app"); !policy.SafetyAssessed || len(policy.Stops) != 0 {
		t.Fatalf("policy=%+v", policy)
	}
}
