package core

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// DecisionEffectsHeading is the heading in a decision's context under which its
// author states each effect that could need a person. A line that is absent
// leaves that effect unknown, and an unknown effect stops the decision.
const DecisionEffectsHeading = "Effects"

// DecisionEffectsExample shows an author the lines that the assessment reads.
const DecisionEffectsExample = "## Effects\n\n- Requirements: None. <what stays true for this choice>\n- Cost: None. <what stays true for this choice>\n- Data access: None. <what stays true for this choice>\n- Irreversible acts: None. <what stays true for this choice>"

var decisionEffects = []struct {
	label string
	stop  DecisionStop
}{
	{"Requirements", DecisionStopRequirement},
	{"Cost", DecisionStopCost},
	{"Data access", DecisionStopDataAccess},
	{"Irreversible acts", DecisionStopIrreversible},
}

var (
	decisionHeadingLine = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.*?)[ \t]*#*[ \t]*$`)
	decisionFenceLine   = regexp.MustCompile("^ {0,3}(```|~~~)")
	decisionEffectLine  = regexp.MustCompile(`(?i)^\s*(?:[-*+]\s+)?(requirements|cost|data access|irreversible acts)\s*:\s*(.*)$`)
	decisionNoEffect    = regexp.MustCompile(`(?i)^none(?:[.,;:]\s*(.*))?$`)
	decisionWord        = regexp.MustCompile(`[\pL\pN]+`)
	// decisionUnknownEffect finds a reason that admits a doubt. A doubt is an
	// unknown effect, whatever the line claims before it.
	decisionUnknownEffect = regexp.MustCompile(`(?i)\?|\b(?:unsure|uncertain|unclear|unknown|unverified|untested|unchecked|undecided|maybe|perhaps|probably|possibly|presumably|apparently|hopefully|likely|might|may|could|should|would|guess\w*|assum\w*|suppos\w*|believe|think|seems?|appears?|tbd|todo|n/a)\b|\bnot (?:yet |been |fully |entirely |really )*(?:sure|certain|clear|known|checked|verified|assessed|confirmed|tested|decided|looked)\b|\b(?:do not|don't|does not|did not|cannot|can not|can't) (?:know|tell|say|verify|confirm|check)\b|\bno idea\b|\bas far as\b|\bto be (?:determined|decided|checked|confirmed)\b`)
)

// decisionCommonWords carry no evidence about one choice, so a reason that
// shares only these with the choice says nothing about it.
var decisionCommonWords = map[string]bool{"none": true, "this": true, "that": true, "these": true, "those": true, "with": true, "from": true, "into": true,
	"only": true, "each": true, "every": true, "same": true, "they": true, "them": true, "have": true, "been": true, "will": true, "when": true, "then": true,
	"than": true, "there": true, "here": true, "what": true, "which": true, "where": true, "choice": true, "decision": true, "change": true, "changes": true,
	"nothing": true, "effect": true, "effects": true, "keep": true, "keeps": true, "stay": true, "stays": true, "used": true, "uses": true, "does": true}

const decisionReasonWords = 4

// decisionStopText finds an effect in the words of the choice itself. The
// author's own Effects lines never clear a match: a false match costs one
// question, and a miss would let the factory act without a person.
var decisionStopText = []struct {
	stop    DecisionStop
	pattern *regexp.Regexp
}{
	{DecisionStopRequirement, regexp.MustCompile(`(?i)\b(?:chang|revis|amend|relax|waiv|overrid|replac|drop|remov|ignor|violat|weaken|contradict)\w*\b[^.\n]{0,60}(?:\brequirements?\b|\bacceptance criteri|\bREQ-\d|\bAC-\d|\breq-[a-z0-9])`)},
	{DecisionStopCost, regexp.MustCompile(`(?i)\b(?:purchas\w*|pa(?:id|y|ys|ying)|payments?|fees?|dollars?|euros?|charge[sd]?|subscriptions?|billing|billed|invoic\w*|licen[cs]e fees?|pricing|spend(?:ing|s)?|per[- ]month|per[- ]seat|credit cards?)\b|[$€£]\s?\d`)},
	{DecisionStopDataAccess, regexp.MustCompile(`(?i)\b(?:access control|permissions?|privileges?|credentials?|secrets?|api keys?|passwords?|personal data|pii|authenticat\w*|authoriz\w*|authoris\w*|oauth|encrypt\w*|decrypt\w*|publicly (?:readable|accessible|visible)|public access|data access|third[- ]part(?:y|ies))\b`)},
	{DecisionStopIrreversible, regexp.MustCompile(`(?i)\b(?:irreversibl\w*|cannot be undone|can not be undone|permanent(?:ly)?|purg\w*|destroy\w*|truncat\w* (?:the )?(?:table|data|history)|drop\w* (?:[\w-]+ ){0,4}(?:tables?|columns?|databases?|schemas?|index(?:es)?)\b|(?:hard[- ]?|bulk[- ]?)delet\w*|delet\w* (?:all|every|existing|stored|user|customer)|force[- ]push\w*|wip(?:e|es|ing) )`)},
}

// decisionStopPaths finds an effect in the code that the choice governs. Each
// name matches one whole path segment, or its start before a separator.
var decisionStopPaths = []struct {
	stop    DecisionStop
	pattern *regexp.Regexp
}{
	{DecisionStopCost, regexp.MustCompile(`(?i)(?:^|/)(?:billing|payments?|pricing|invoices?)(?:[._/*-]|$)`)},
	{DecisionStopDataAccess, regexp.MustCompile(`(?i)(?:^|/)(?:auth|authn|authz|oauth|identity|permissions?|secrets?|credentials?|\.env)(?:[._/*-]|$)`)},
	{DecisionStopIrreversible, regexp.MustCompile(`(?i)(?:^|/)(?:migrations?|terraform|deploy|deployments?)(?:[._/*-]|$)`)},
}

var decisionOverridePhrase = regexp.MustCompile(`(?i)\b(?:overrid|supersed|replac|revers|ignor|contradict|violat|waiv)\w*\b[^.\n]{0,60}\bDEC-[1-9][0-9]*\b`)

// decisionScopeWords are the words that tie a reason to this one choice: those of
// its summary and statement, and the names in its links.
func decisionScopeWords(d Decision) map[string]bool {
	texts := append([]string{d.Summary, d.Statement}, d.RequirementIDs...)
	for _, scope := range d.Governs {
		texts = append(texts, scope.Paths...)
	}
	words := map[string]bool{}
	for _, word := range decisionWord.FindAllString(strings.ToLower(strings.Join(texts, " ")), -1) {
		if stem := strings.TrimSuffix(word, "s"); len(word) >= 4 && !decisionCommonWords[word] && !decisionCommonWords[stem] {
			words[stem] = true
		}
	}
	return words
}

// decisionReasonGap states why a reason after "None" is no evidence that the
// effect is absent from this choice, or returns an empty string.
func decisionReasonGap(reason string, scope map[string]bool) string {
	words := decisionWord.FindAllString(strings.ToLower(reason), -1)
	switch {
	case len(words) == 0:
		return "gives no reason"
	case decisionUnknownEffect.MatchString(reason):
		return "leaves the effect open"
	case len(words) < decisionReasonWords:
		return "gives too short a reason"
	case !slices.ContainsFunc(words, func(word string) bool { return scope[strings.TrimSuffix(word, "s")] }):
		return "names nothing of this choice"
	}
	return ""
}

// AssessDecisionSafety looks for the effects that need a person in one factory
// decision of a task in repository. It returns a policy with SafetyAssessed set
// only when the author ruled out every effect with a reason about this choice and
// the scope is one that the server can judge. A missing or unclear input leaves it unset with
// the gap named, so an unknown effect stops the decision. The kind and the
// caller's own claim that a choice is safe never count as evidence.
func AssessDecisionSafety(d Decision, repository string) DecisionPolicy {
	var policy DecisionPolicy
	stop := func(found DecisionStop) {
		if !slices.Contains(policy.Stops, found) {
			policy.Stops = append(policy.Stops, found)
		}
	}
	stated, prose := splitDecisionEffects(d.Context)
	scope := decisionScopeWords(d)
	var reasons []string
	for _, effect := range decisionEffects {
		lines := stated[strings.ToLower(effect.label)]
		if len(lines) == 0 && policy.SafetyGap == "" {
			policy.SafetyGap = fmt.Sprintf("its context has no %q line under an %q heading", effect.label, DecisionEffectsHeading)
		}
		for _, line := range lines {
			none := decisionNoEffect.FindStringSubmatch(line)
			if none == nil && line != "" {
				stop(effect.stop)
				continue
			}
			reason := ""
			if none != nil {
				reason = none[1]
			}
			reasons = append(reasons, reason)
			if gap := decisionReasonGap(reason, scope); gap != "" && policy.SafetyGap == "" {
				policy.SafetyGap = fmt.Sprintf("its %q line %s", effect.label, gap)
			}
		}
	}
	// The rejected alternatives are not part of the choice, so their words do
	// not count against it. A reason under Effects is part of it: one that
	// describes an effect contradicts its own "None".
	choice := strings.Join(append([]string{d.Summary, d.Statement, prose, d.TargetState, d.TransitionRules, d.RollbackPlan}, reasons...), "\n")
	for _, match := range decisionStopText {
		if match.pattern.MatchString(choice) {
			stop(match.stop)
		}
	}
	for _, phrase := range decisionOverridePhrase.FindAllString(choice, -1) {
		for _, id := range decisionTokenPattern.FindAllString(phrase, -1) {
			// The store checks who owns the decision that Supersedes names. Any
			// other one is overridden without that check.
			if id != d.Supersedes {
				stop(DecisionStopHumanOwned)
			}
		}
	}
	if repository == "" && policy.SafetyGap == "" {
		policy.SafetyGap = "the repository of the task is unknown"
	}
	for _, scope := range d.Governs {
		if scope.Repository != repository && policy.SafetyGap == "" {
			policy.SafetyGap = fmt.Sprintf("it governs repository %q, which is not the repository of the task", scope.Repository)
		}
		for _, glob := range scope.Paths {
			if strings.ContainsAny(strings.SplitN(glob, "/", 2)[0], "*?{") && policy.SafetyGap == "" {
				policy.SafetyGap = fmt.Sprintf("path %q is too wide to judge", glob)
			}
			for _, match := range decisionStopPaths {
				if match.pattern.MatchString(glob) {
					stop(match.stop)
				}
			}
		}
	}
	policy.SafetyAssessed = policy.SafetyGap == ""
	return policy
}

// splitDecisionEffects returns the value of each effect line under an Effects
// heading and the rest of the context. A line inside a fence is an example.
func splitDecisionEffects(context string) (map[string][]string, string) {
	stated, rest := map[string][]string{}, []string{}
	fence, inside := "", false
	for _, line := range strings.Split(strings.ReplaceAll(context, "\r\n", "\n"), "\n") {
		if mark := decisionFenceLine.FindStringSubmatch(line); mark != nil && (fence == "" || fence == mark[1]) {
			if fence == "" {
				fence = mark[1]
			} else {
				fence = ""
			}
			rest = append(rest, line)
			continue
		}
		if fence == "" {
			if heading := decisionHeadingLine.FindStringSubmatch(line); heading != nil {
				inside = strings.EqualFold(heading[1], DecisionEffectsHeading)
			} else if effect := decisionEffectLine.FindStringSubmatch(line); inside && effect != nil {
				label := strings.ToLower(effect[1])
				stated[label] = append(stated[label], strings.TrimSpace(effect[2]))
				continue
			}
		}
		rest = append(rest, line)
	}
	return stated, strings.Join(rest, "\n")
}

// decisionStopReasons say what each effect means for the product, so that a
// person who does not read code can answer.
var decisionStopReasons = map[DecisionStop]string{
	DecisionStopRequirement:  "it can change what a confirmed requirement promises",
	DecisionStopCost:         "it can spend money",
	DecisionStopDataAccess:   "it can change who reaches data",
	DecisionStopIrreversible: "it can do something that cannot be undone",
	DecisionStopHumanOwned:   "it can override a decision that a person owns",
}

// Question describes a refused decision for the person who must answer it.
// Product-only mode gives the product effect alone. The other modes add the
// technical choice and what it rejected.
func (p DecisionPolicy) Question(d Decision) string {
	question := "Effect of the choice: " + sentence(d.Summary)
	if p.Modes.Effective() == DecisionModeProductOnly {
		return question
	}
	return question + " Technical choice: " + sentence(d.Statement) + " Alternatives rejected: " + sentence(d.AlternativesRejected)
}

func sentence(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" || strings.ContainsAny(text[len(text)-1:], ".!?") {
		return text
	}
	return text + "."
}
