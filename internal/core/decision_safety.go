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
const DecisionEffectsExample = "## Effects\n\n- Requirements: None. <reason>\n- Cost: None. <reason>\n- Data access: None. <reason>\n- Irreversible acts: None. <reason>"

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
	// A bare "None" states no evidence, so the line must also give a reason.
	decisionNoEffect = regexp.MustCompile(`(?i)^none[.,;:]\s*\S+\s+\S+`)
)

// decisionStopText finds an effect in the words of the choice itself. The
// author's own Effects lines never clear a match: a false match costs one
// question, and a miss would let the factory act without a person.
var decisionStopText = []struct {
	stop    DecisionStop
	pattern *regexp.Regexp
}{
	{DecisionStopRequirement, regexp.MustCompile(`(?i)\b(?:chang|revis|amend|relax|waiv|overrid|replac|drop|remov|ignor|violat|weaken|contradict)\w*\b[^.\n]{0,60}(?:\brequirements?\b|\bacceptance criteri|\bREQ-\d|\bAC-\d|\breq-[a-z0-9])`)},
	{DecisionStopCost, regexp.MustCompile(`(?i)\b(?:purchas\w*|paid|subscriptions?|billing|billed|invoic\w*|licen[cs]e fees?|pricing|spend(?:ing|s)?|per[- ]month|per[- ]seat|credit cards?)\b|[$€£]\s?\d`)},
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

// AssessDecisionSafety looks for the effects that need a person in one factory
// decision of a task in repository. It returns a policy with SafetyAssessed set
// only when the author stated every effect with a reason and the scope is one
// that the server can judge. A missing or unclear input leaves it unset with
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
	for _, effect := range decisionEffects {
		lines := stated[strings.ToLower(effect.label)]
		if len(lines) == 0 && policy.SafetyGap == "" {
			policy.SafetyGap = fmt.Sprintf("its context has no %q line under an %q heading", effect.label, DecisionEffectsHeading)
		}
		for _, line := range lines {
			switch {
			case decisionNoEffect.MatchString(line):
			case line == "" || strings.EqualFold(strings.TrimRight(line, ".,;: "), "none"):
				if policy.SafetyGap == "" {
					policy.SafetyGap = fmt.Sprintf("its %q line gives no reason", effect.label)
				}
			default:
				stop(effect.stop)
			}
		}
	}
	// The rejected alternatives are not part of the choice, so their words do
	// not count against it.
	choice := strings.Join([]string{d.Summary, d.Statement, prose, d.TargetState, d.TransitionRules, d.RollbackPlan}, "\n")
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
