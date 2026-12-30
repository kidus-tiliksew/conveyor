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

// The prose fields that the check reads. Each one stands alone.
var proseFields = map[string]func(*Decision, string){
	"summary":          func(d *Decision, text string) { d.Summary = text },
	"statement":        func(d *Decision, text string) { d.Statement = text },
	"context":          func(d *Decision, text string) { d.Context = text + "\n\n" + effectsContext(readerPath, nil) },
	"target state":     func(d *Decision, text string) { d.TargetState = text },
	"transition rules": func(d *Decision, text string) { d.TransitionRules = text },
	"rollback plan":    func(d *Decision, text string) { d.RollbackPlan = text },
}

// A sentence means the same on one line and on several, so its line breaks must
// not change the stops, the gap or the refusal.
func TestAssessDecisionSafetyReadsWrappedSentences(t *testing.T) {
	breaks := map[string]string{"LF": "\n", "CRLF": "\r\n", "indented": "  \n\t  ", "indented CRLF": " \r\n    "}
	for _, test := range []struct {
		// A bar marks each place where the sentence can wrap.
		sentence string
		stops    []DecisionStop
		gap      string
	}{
		{sentence: "Guests can|read every file.", stops: []DecisionStop{DecisionStopDataAccess}},
		{sentence: "Guests|can|now|read|every file.", stops: []DecisionStop{DecisionStopDataAccess}},
		{sentence: "Relax the|requirement.", stops: []DecisionStop{DecisionStopRequirement}},
		{sentence: "The reader is billed per|seat.", stops: []DecisionStop{DecisionStopCost}},
		{sentence: "One fee applies per|month.", stops: []DecisionStop{DecisionStopCost}},
		{sentence: "The total rises per|seat.", stops: []DecisionStop{DecisionStopCost}},
		{sentence: "Drop the old|table.", stops: []DecisionStop{DecisionStopIrreversible}, gap: `"Drop"`},
		{sentence: "This replaces|DEC-12.", stops: []DecisionStop{DecisionStopHumanOwned}},
		{sentence: "Customers now|see each file.", gap: `"Customers now see"`},
		{sentence: "The readers skip the|promise.", gap: `"skip the promise"`},
	} {
		control := strings.ReplaceAll(test.sentence, "|", " ")
		for field, set := range proseFields {
			assess := func(text string) DecisionPolicy {
				policy := AssessDecisionSafety(readerDecision(func(d *Decision) { set(d, text) }), "app")
				policy.Modes = DecisionModes{Task: DecisionModeProductOnly}
				return policy
			}
			want := assess(control)
			if !slices.Equal(want.Stops, test.stops) || (want.SafetyGap == "") != (test.gap == "") || !strings.Contains(want.SafetyGap, test.gap) {
				t.Errorf("%s: %q: policy=%+v", field, control, want)
			}
			for name, lineBreak := range breaks {
				got := assess(strings.ReplaceAll(test.sentence, "|", lineBreak))
				if !slices.Equal(got.Stops, want.Stops) || got.SafetyGap != want.SafetyGap || got.SafetyAssessed != want.SafetyAssessed {
					t.Errorf("%s, %s: %q: policy=%+v, want %+v", field, name, test.sentence, got, want)
				}
				if got.Refusal("") == "" {
					t.Errorf("%s, %s: %q was permitted", field, name, test.sentence)
				}
			}
		}
	}
}

// Only the predecessor that the store checks is exempt from the override stop.
func TestAssessDecisionSafetyReadsWrappedOverrides(t *testing.T) {
	for text, stopped := range map[string]bool{
		"This replaces\nDEC-12.":                             false,
		"This replaces\nDEC-12 and\nDEC-13.":                 true,
		"This replaces\nDEC-12. It also ignores\nDEC-13.":    true,
		"This replaces\nDEC-12.\n\nIt also ignores\nDEC-13.": true,
	} {
		policy := AssessDecisionSafety(readerDecision(func(d *Decision) { d.Statement, d.Supersedes = text, "DEC-12" }), "app")
		if slices.Contains(policy.Stops, DecisionStopHumanOwned) != stopped || policy.SafetyGap != "" {
			t.Errorf("%q: policy=%+v", text, policy)
		}
	}
}

// Words that belong to different sentences say nothing together, so they must
// not cost the person a question.
func TestAssessDecisionSafetyKeepsSentencesApart(t *testing.T) {
	pairs := [][2]string{
		{"The reader greets guests", "Read every file"},
		{"The reader helps customers", "See each file"},
		{"The reader replaces", "DEC-12 stays in force"},
		{"The reader has a new parser", "The retention promise stays"},
		{"The reader prints $", "5 files open at once"},
	}
	passes := func(name string, change func(*Decision)) {
		t.Helper()
		if policy := AssessDecisionSafety(readerDecision(change), "app"); !policy.SafetyAssessed || len(policy.Stops) != 0 {
			t.Errorf("%s: policy=%+v", name, policy)
		}
	}
	for _, pair := range pairs {
		for _, separator := range []string{"\n\n", "\r\n\r\n", "\n \t\n", "\n\u00a0\n", "\n\n\n", ". ", ".\n", "? ", "?\n", "! ", "!\r\n", "?! "} {
			for field, set := range proseFields {
				passes(field+": "+pair[0]+separator+pair[1], func(d *Decision) { set(d, pair[0]+separator+pair[1]) })
			}
		}
		for first, setFirst := range proseFields {
			for second, setSecond := range proseFields {
				if first != second {
					passes(first+" and "+second+": "+pair[0], func(d *Decision) { setFirst(d, pair[0]); setSecond(d, pair[1]) })
				}
			}
		}
		// The claims leave the text, but the text around them does not join up.
		passes("around the claims: "+pair[0], func(d *Decision) {
			claims := strings.TrimSpace(strings.TrimPrefix(effectsContext(readerPath, nil), "Reasons.\n\n## Effects\n"))
			d.Context = "## Effects\n" + pair[0] + "\n" + claims + "\n" + pair[1]
		})
	}
	// Two lines that are no accepted claim leave their effects open, but they
	// state no effect together.
	policy := AssessDecisionSafety(readerDecision(func(d *Decision) {
		d.Context = effectsContext(readerPath, map[string]string{"Requirements": "None, it greets guests", "Cost": "None, read every file"})
	}), "app")
	if policy.SafetyAssessed || len(policy.Stops) != 0 {
		t.Errorf("two effect lines: policy=%+v", policy)
	}
}

// A mark inside a sentence does not end it, and a wrap counts as one space
// toward the distance that a match can span.
func TestAssessDecisionSafetyKeepsMatchBounds(t *testing.T) {
	assess := func(text string) DecisionPolicy {
		policy := AssessDecisionSafety(readerDecision(func(d *Decision) { d.Statement = text }), "app")
		policy.Modes = DecisionModes{Task: DecisionModeProductOnly}
		return policy
	}
	// A bar marks each place where the sentence can wrap.
	for text, stop := range map[string]DecisionStop{
		"Guests using the ``Ready? Go`` option can|read every file.":              DecisionStopDataAccess,
		"Guests using the ``a ` b? Go`` option can|read every file.":              DecisionStopDataAccess,
		"Guests (matching `[^)]+`? Yes) can|read files.":                          DecisionStopDataAccess,
		"Guests (after “:)”, ready? Yes) can|read files.":                         DecisionStopDataAccess,
		"Guests at 5\" (or 6\" wide? Yes) can|read files.":                        DecisionStopDataAccess,
		"Guests with one ` mark (ready? Yes) can|read files.":                     DecisionStopDataAccess,
		"The (a) page greets guests?|Read the (b) file.":                          "",
		"Guests in the “Ready?” Slack channel can|read every file.":               DecisionStopDataAccess,
		"Guests in the 'Ready!' Slack channel can|read every file.":               DecisionStopDataAccess,
		"Guests in the (new!) Slack channel can|read every file.":                 DecisionStopDataAccess,
		"Guests who press “Ready?”|Can read every file.":                          DecisionStopDataAccess,
		"Guests that the bot asks “Are you ready?” On Slack can|read every file.": DecisionStopDataAccess,
		"The new “Guests!” Slack channel can|read every file.":                    DecisionStopDataAccess,
		"“Guests!” Slack channels can|read every file.":                           DecisionStopDataAccess,
		"The reader asks guests “Are you ready?”|Then it stops.":                  "",
		"“Any guests?”|Read every file.":                                          "",
		"The prompt is: “Any guests?”|Read every file.":                           "",
		"The reader replies, “No guests!”|Read every file.":                       "",
		"Guests open /files?view=all to|read them.":                               DecisionStopDataAccess,
		"Guests using the \"Ready? Go\" option can|read every file.":              DecisionStopDataAccess,
		"Guests using the “Ready! Go”|option can read every file.":                DecisionStopDataAccess,
		"Guests using the ‘Ready? Go’ option can|read every file.":                DecisionStopDataAccess,
		"Guests using the 'Ready? Go' option can|read every file.":                DecisionStopDataAccess,
		"Guests using the ‘Don’t wait! Go’ option can|read every file.":           DecisionStopDataAccess,
		"Guests using the 'Don't wait! Go' option can|read every file.":           DecisionStopDataAccess,
		"Guests using the `Ready? Go` option can|read every file.":                DecisionStopDataAccess,
		"Guests using the [Ready? Go](/go) option can|read every file.":           DecisionStopDataAccess,
		"Guests (are they ready? Yes) can|read every file.":                       DecisionStopDataAccess,
		"Guests (in (a) or (b), ready? Yes) can|read every file.":                 DecisionStopDataAccess,
		"Guests who press “Ready?”|can read every file.":                          DecisionStopDataAccess,
		"Guests who press 'Ready!'|can read every file.":                          DecisionStopDataAccess,
		"This replaces “Ready?”|DEC-12.":                                          DecisionStopHumanOwned,
		"Guests can:|- read every file":                                           DecisionStopDataAccess,
		"Guests " + strings.Repeat("x", 58) + "|read files.":                      DecisionStopDataAccess,
		"Guests " + strings.Repeat("x", 59) + "|read files.":                      "",
		"The reader asks “Any guests?”|Read every file.":                          "",
		"The reader says “Hello guests!”|Read every file.":                        "",
		"The reader asks \"Any guests?\"|Read every file.":                        "",
		"The reader asks ‘Any guests?’|Read every file.":                          "",
		"The reader asks 'Any guests?'|Read every file.":                          "",
		"The reader asks (“Any guests?”)|“Read every file.”":                      "",
		"The reader's log greets guests?|Read the readers' files.":                "",
		"The reader says \"Hi guests. Bye\"|and can read every file.":             "",
		"The \"Ready? Go\" option greets guests!|Read every file.":                "",
	} {
		for _, lineBreak := range []string{" ", "\n", "\r\n\t"} {
			policy := assess(strings.ReplaceAll(text, "|", lineBreak))
			if stop == "" && (len(policy.Stops) != 0 || policy.SafetyGap != "" || policy.Refusal("") != "") ||
				stop != "" && (!slices.Equal(policy.Stops, []DecisionStop{stop}) || policy.Refusal("") == "") {
				t.Errorf("%q with %q: policy=%+v, want stop %q", text, lineBreak, policy, stop)
			}
		}
	}
	// A quoted question still belongs to the words before it, also far into a
	// long sentence, and a text full of such questions stays quick to read.
	for text, stop := range map[string]DecisionStop{
		"The bot tells guests and asks “Do you read files?” Then it stops.":                                          DecisionStopDataAccess,
		strings.Repeat("it asks “a b?” Then ", 100) + "guests hear it as it asks “Do you read files?” Then it stops": DecisionStopDataAccess,
		strings.Repeat("it asks “a b?” Then ", 1600):                                                                 "",
	} {
		if policy := assess(text); slices.Contains(policy.Stops, DecisionStopDataAccess) != (stop != "") {
			t.Errorf("%.80q: policy=%+v", text, policy)
		}
	}
	// The kind of effect decides which gap comes first, not its place in the text.
	policy := AssessDecisionSafety(readerDecision(func(d *Decision) {
		d.Summary, d.Statement = "The old files are lost.", "The reader has a yearly\nprice."
	}), "app")
	if !strings.Contains(policy.SafetyGap, `"price"`) {
		t.Errorf("gap=%q", policy.SafetyGap)
	}
}
