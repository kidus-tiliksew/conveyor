package core

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// DecisionEffectsHeading is the heading in a decision's context under which its
// author states each effect that could need a person. A line that is absent
// leaves that effect unknown, and an unknown effect stops the decision.
const DecisionEffectsHeading = "Effects"

// DecisionEffectsExample shows an author the only lines that rule an effect out.
const DecisionEffectsExample = "## Effects\n\n- Requirements: None. No confirmed requirement changes for <links>.\n- Cost: None. No money is spent for <links>.\n- Data access: None. Nobody gains or loses access to data for <links>.\n- Irreversible acts: None. A later commit restores the present state without loss for <links>."

// decisionEffects holds the one claim that rules each effect out. Free text
// cannot do that: a list of forbidden words never shows that an effect is absent.
// So any other wording leaves the effect unknown, however harmless it reads. The
// claim is a statement that review can find false, and it covers every link of
// the choice by name.
var decisionEffects = []struct {
	label string
	stop  DecisionStop
	claim *regexp.Regexp
}{
	{"Requirements", DecisionStopRequirement, regexp.MustCompile(`(?i)^none\.\s+no confirmed requirement changes for\s+(.+)$`)},
	{"Cost", DecisionStopCost, regexp.MustCompile(`(?i)^none\.\s+no money is spent for\s+(.+)$`)},
	{"Data access", DecisionStopDataAccess, regexp.MustCompile(`(?i)^none\.\s+nobody gains or loses access to data for\s+(.+)$`)},
	{"Irreversible acts", DecisionStopIrreversible, regexp.MustCompile(`(?i)^none\.\s+a later commit restores the present state without loss for\s+(.+)$`)},
}

var (
	decisionHeadingLine = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.*?)[ \t]*#*[ \t]*$`)
	decisionFenceLine   = regexp.MustCompile("^ {0,3}(```|~~~)")
	decisionEffectLine  = regexp.MustCompile(`(?i)^\s*(?:[-*+]\s+)?(requirements|cost|data access|irreversible acts)\s*:\s*(.*)$`)
	decisionNoEffect    = regexp.MustCompile(`(?i)^(?:none(?:[^\pL\pN].*)?)?$`)
	decisionLinkBreak   = regexp.MustCompile(`^(?:\s*,\s*(?:and\s+)?|\s+and\s+)`)
)

// decisionLinks are the requirements and paths that a choice governs.
func decisionLinks(d Decision) []string {
	links := slices.Clone(d.RequirementIDs)
	for _, scope := range d.Governs {
		links = append(links, scope.Paths...)
	}
	return links
}

// claimCoversLinks reports whether list names each link of the choice and
// nothing else. A claim about less than the whole scope leaves the rest unknown.
func claimCoversLinks(list string, links []string) bool {
	list = strings.TrimSuffix(strings.TrimSpace(strings.ReplaceAll(list, "`", "")), ".")
	// The longest link comes first, because one can start with another.
	ordered := slices.Clone(links)
	slices.SortFunc(ordered, func(a, b string) int { return len(b) - len(a) })
	named := map[string]bool{}
	for {
		index := slices.IndexFunc(ordered, func(link string) bool {
			rest, found := strings.CutPrefix(list, link)
			return found && (rest == "" || decisionLinkBreak.MatchString(rest))
		})
		if index < 0 {
			return false
		}
		named[ordered[index]] = true
		if list = list[len(ordered[index]):]; list == "" {
			break
		}
		list = list[len(decisionLinkBreak.FindString(list)):]
	}
	return !slices.ContainsFunc(links, func(link string) bool { return !named[link] })
}

// decisionStopText finds an effect in the words of the choice itself. The
// author's own Effects lines never clear a match: a false match costs one
// question, and a miss would let the factory act without a person.
var decisionStopText = []struct {
	stop    DecisionStop
	pattern *regexp.Regexp
}{
	{DecisionStopRequirement, regexp.MustCompile(`(?i)\b(?:chang|revis|amend|relax|waiv|overrid|replac|drop|remov|ignor|violat|weaken|contradict)\w*\b[^.\n]{0,60}(?:\brequirements?\b|\bacceptance criteri|\bREQ-\d|\bAC-\d|\breq-[a-z0-9])`)},
	{DecisionStopCost, regexp.MustCompile(`(?i)\bcosts? (?:about |around |up to )?\d|\d\s?(?:usd|eur|gbp|chf|cad|aud|jpy|inr|cents?)\b|\b(?:buys?|buying|bought|purchas\w*|pa(?:id|y|ys|ying)|payments?|fees?|dollars?|euros?|charge[sd]?|subscriptions?|billing|billed|invoic\w*|licen[cs]e fees?|pricing|spend(?:ing|s)?|per[- ]month|per[- ]seat|credit cards?)\b|[$€£]\s?\d`)},
	{DecisionStopDataAccess, regexp.MustCompile(`(?i)\b(?:guests?|visitors?|strangers?|outsiders?|anonymous|anyone|anybody|everyone|everybody|the public|external \w+)\b[^.\n]{0,60}\b(?:read|see|view|open|access|reach|get|list|download|export|copy|write|edit|change|delete)s?\b|\b(?:access control|permissions?|privileges?|credentials?|secrets?|api keys?|passwords?|personal data|pii|authenticat\w*|authoriz\w*|authoris\w*|oauth|encrypt\w*|decrypt\w*|publicly (?:readable|accessible|visible)|public access|data access|third[- ]part(?:y|ies))\b`)},
	{DecisionStopIrreversible, regexp.MustCompile(`(?i)\b(?:irreversibl\w*|cannot be undone|can not be undone|permanent(?:ly)?|purg\w*|destroy\w*|truncat\w* (?:the )?(?:table|data|history)|drop\w* (?:[\w-]+ ){0,4}(?:tables?|columns?|databases?|schemas?|index(?:es)?)\b|(?:hard[- ]?|bulk[- ]?)delet\w*|delet\w* (?:all|every|existing|stored|user|customer)|force[- ]push\w*|wip(?:e|es|ing) )`)},
}

// decisionMentionText finds words of the choice that touch an effect without
// stating one. The server cannot tell what they mean, so the effect is unknown
// until the author rewords the text or a person answers. A bare claim under
// Effects never settles such a text.
var decisionMentionText = []struct {
	label   string
	pattern *regexp.Regexp
}{
	{"Requirements", regexp.MustCompile(`(?i)\b(?:no longer|instead of|less than|fewer|skip\w*|without|except\w*|defer\w*|break\w*|differ\w*|new)\b[^.\n]{0,60}\b(?:requirements?|acceptance criteri\w*|promises?|REQ-\d+|AC-\d+)`)},
	{"Cost", regexp.MustCompile(`(?i)\b(?:cost\w*|pric\w*|budget\w*|expens\w*|money|monetary|funds?|funding|free tiers?|trials?|vendors?|usd|eur|gbp|cents?)\b`)},
	{"Data access", regexp.MustCompile(`(?i)\b(?:access\w*|expos\w*|visib\w*|leak\w*|private|confidential|sensitive|roles?|log-?ins?|sign-?ins?|shar(?:e|es|ed|ing) with)\b|\b(?:users?|people|persons?|customers?|clients?|tenants?|members?|viewers?|partners?|admins?|administrators?|teams?|contractors?)\b[^.\n]{0,60}\b(?:read|see|view|open|reach|get|download|export|copy|write|edit)s?\b`)},
	{"Irreversible acts", regexp.MustCompile(`(?i)\b(?:delet\w*|eras\w*|overwrit\w*|discard\w*|drop(?:s|ped|ping)?|los(?:e|es|ing|t)|loss(?:es)?|forever|one-way|no way back|migrat\w*|undo\w*|undone|(?:cannot|can not|can't|never)[^.\n]{0,40}(?:restor|revert|recover|roll)\w*)\b`)},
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
// only when the author ruled out every effect with its accepted claim for the
// whole scope, no other text of the choice touches an effect, and the scope is
// one that the server can judge. Anything else leaves it unset with the gap
// named, so an unknown effect stops the decision. The kind and a general claim
// that a choice is safe never count as evidence.
func AssessDecisionSafety(d Decision, repository string) DecisionPolicy {
	var policy DecisionPolicy
	stop := func(found DecisionStop) {
		if !slices.Contains(policy.Stops, found) {
			policy.Stops = append(policy.Stops, found)
		}
	}
	stated, prose := splitDecisionEffects(d.Context)
	links := decisionLinks(d)
	gap := func(format string, args ...any) {
		if policy.SafetyGap == "" {
			policy.SafetyGap = fmt.Sprintf(format, args...)
		}
	}
	// other holds what the author wrote in place of an accepted claim.
	var other []string
	for _, effect := range decisionEffects {
		lines := stated[strings.ToLower(effect.label)]
		if len(lines) == 0 {
			gap("its context has no %q line under an %q heading", effect.label, DecisionEffectsHeading)
		}
		for _, line := range lines {
			claim := effect.claim.FindStringSubmatch(line)
			switch {
			case claim != nil && claimCoversLinks(claim[1], links):
			case claim != nil:
				gap("its %q line does not name exactly the requirements and paths that the decision governs", effect.label)
				other = append(other, claim[1])
			case decisionNoEffect.MatchString(line):
				gap("its %q line is not the accepted statement for that effect", effect.label)
				other = append(other, line)
			default:
				stop(effect.stop)
			}
		}
	}
	// The rejected alternatives are not part of the choice, so their words do
	// not count against it.
	choice := decisionSentences(append([]string{d.Summary, d.Statement, prose, d.TargetState, d.TransitionRules, d.RollbackPlan}, other...)...)
	for _, match := range decisionStopText {
		if slices.ContainsFunc(choice, match.pattern.MatchString) {
			stop(match.stop)
		}
	}
	for _, mention := range decisionMentionText {
		for _, text := range choice {
			if found := mention.pattern.FindString(text); found != "" {
				gap("its text says %q, which leaves the effect %q open", found, mention.label)
			}
		}
	}
	for _, text := range choice {
		for _, phrase := range decisionOverridePhrase.FindAllString(text, -1) {
			for _, id := range decisionTokenPattern.FindAllString(phrase, -1) {
				// The store checks who owns the decision that Supersedes names. Any
				// other one is overridden without that check.
				if id != d.Supersedes {
					stop(DecisionStopHumanOwned)
				}
			}
		}
	}
	if repository == "" {
		gap("the repository of the task is unknown")
	}
	for _, scope := range d.Governs {
		if scope.Repository != repository {
			gap("it governs repository %q, which is not the repository of the task", scope.Repository)
		}
		for _, glob := range scope.Paths {
			if strings.ContainsAny(strings.SplitN(glob, "/", 2)[0], "*?{") {
				gap("path %q is too wide to judge", glob)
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

var (
	decisionBlankLines = regexp.MustCompile(`\n(?:[\t\v\f\r\p{Zs}]*\n)+`)
	decisionLineWrap   = regexp.MustCompile(`[\t\v\f\r\p{Zs}]*\n[\t\v\f\r\p{Zs}]*`)
)

// decisionSentences returns the sentences of each field in order, each on one
// line. An author can wrap a sentence anywhere, so a single line break must not
// hide an effect. Words from two fields, paragraphs or sentences never state an
// effect together, so they stay apart.
func decisionSentences(fields ...string) []string {
	var sentences []string
	for _, field := range fields {
		field = strings.Trim(strings.ReplaceAll(field, "\r\n", "\n"), "\n")
		for _, paragraph := range decisionBlankLines.Split(field, -1) {
			sentences = append(sentences, splitDecisionSentences(decisionLineWrap.ReplaceAllString(paragraph, " "))...)
		}
	}
	return sentences
}

// decisionQuotes maps each mark that closes a quote or an aside to the mark that
// opens it.
var decisionQuotes = map[rune]rune{'"': '"', '”': '“', '’': '‘', '\'': '\'', '»': '«', ')': '(', ']': '[', '`': '`'}

// decisionQuoteLead is how much text before a quoted question is read with it.
// It leaves room for the words of a match and the distance between them.
const decisionQuoteLead = 200

// splitDecisionSentences returns the sentences of one line. A period ends a
// match everywhere. A question or exclamation mark ends a sentence only before a
// space, so that one in a URL does not. Inside quotes or parentheses, as in the
// name of a button, it belongs to the sentence around them: a split there would
// hide an effect which that sentence states.
//
// A quoted question can still come before a new sentence, and its words must not
// join that one. The text around the quote can be one sentence in either case,
// and nothing here can tell. So the quote with the text before it is one result,
// and the text around it is another, with the quoted words masked at the same length.
func splitDecisionSentences(line string) []string {
	var sentences []string
	text := []rune(line)
	enclosed := enclosedDecisionText(text)
	start := 0
	for i, mark := range text {
		asks := mark == '?' || mark == '!'
		open := -1
		if asks {
			open = quotedQuestion(text, start, i)
		}
		if open >= 0 {
			end := i + 1
			for end < len(text) && isDecisionQuote(text[end]) {
				end++
			}
			// The whole sentence again for each quote would make a long text
			// slow to read.
			from := max(start, open-decisionQuoteLead)
			for from > start && !unicode.IsSpace(text[from-1]) {
				from--
			}
			sentences = append(sentences, string(text[from:end]))
			for masked := open + 1; masked <= i; masked++ {
				text[masked] = '_'
			}
		}
		if mark == '.' || asks && !enclosed[i] && blankDecisionText(text, i+1) {
			sentences = append(sentences, string(text[start:i+1]))
			start = i + 1
		}
	}
	return append(sentences, string(text[start:]))
}

// enclosedDecisionText reports for each position whether a quote or an aside can
// hold it. A stray mark, or a mark inside code, makes an exact pairing
// impossible. So a position is free only if no kind of mark is on both sides of
// it, or if the marks of that kind balance on each side alone. In any other case
// the answer is yes: that keeps the words together, and a false match costs one
// question.
func enclosedDecisionText(text []rune) []bool {
	enclosed := make([]bool, len(text))
	for closer, opener := range decisionQuotes {
		// Each scan reports for a position whether a mark of this kind comes
		// earlier in the scan, and whether one of those has no partner.
		scan := func(forward bool) (seen, open []bool) {
			seen, open = make([]bool, len(text)), make([]bool, len(text))
			// Runs of backticks pair by length. Every other mark has length 1.
			waiting, total, found := map[int]int{}, 0, false
			for step := range text {
				i := step
				if !forward {
					i = len(text) - 1 - step
				}
				seen[i], open[i] = found, total > 0
				starts, ends, length := text[i] == opener, text[i] == closer, 1
				switch closer {
				case '`':
					if i > 0 && text[i-1] == '`' {
						continue
					}
					for i+length < len(text) && text[i+length] == '`' {
						length++
					}
				case '’', '\'':
					// An apostrophe looks the same. A quote opens only at the
					// start of a word and closes only at the end of one.
					starts = starts && !wordDecisionText(text, i-1) && !blankDecisionText(text, i+1)
					ends = ends && !wordDecisionText(text, i+1) && !blankDecisionText(text, i-1)
				}
				if !forward {
					starts, ends = ends, starts
				}
				if ends && waiting[length] > 0 {
					waiting[length]--
					total--
				} else if starts {
					waiting[length]++
					total++
				}
				found = found || starts
			}
			return seen, open
		}
		seenBefore, openBefore := scan(true)
		seenAfter, openAfter := scan(false)
		for i := range text {
			if seenBefore[i] && seenAfter[i] && (openBefore[i] || openAfter[i]) {
				enclosed[i] = true
			}
		}
	}
	return enclosed
}

func wordDecisionText(text []rune, i int) bool {
	return i >= 0 && i < len(text) && (unicode.IsLetter(text[i]) || unicode.IsDigit(text[i]))
}

// blankDecisionText treats both ends of the text as a space.
func blankDecisionText(text []rune, i int) bool {
	return i < 0 || i >= len(text) || unicode.IsSpace(text[i])
}

// decisionSpeech holds the words that introduce a quoted sentence, unlike the
// words that lead to a quoted name.
var decisionSpeech = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields("ask asks asked say says said reply replies replied answer answers answered respond responds responded " +
		"exclaim exclaims exclaimed shout shouts shouted wonder wonders wondered print prints printed show shows showed display displays displayed") {
		words[word] = true
	}
	return words
}()

// quotedQuestion returns the index of the mark that opens a quote, when the mark
// at last ends a whole question or exclamation in that quote and a new sentence
// can follow. Otherwise it returns -1. The name of a button or a channel can look
// the same, so the words before the quote must introduce speech. A quote with
// nothing or a colon before it needs more than one word. When in doubt the answer
// is -1, which keeps the words together.
func quotedQuestion(text []rune, start, last int) int {
	next := last + 1
	for next < len(text) && isDecisionQuote(text[next]) {
		next++
	}
	if next == last+1 || next == len(text) || !unicode.IsSpace(text[next]) {
		return -1
	}
	for next < len(text) && (unicode.IsSpace(text[next]) || isDecisionQuote(text[next])) {
		next++
	}
	if next == len(text) || !unicode.IsUpper(text[next]) {
		return -1
	}
	// The nearest opening mark leaves out the fewest words.
	open := last - 1
	for open >= start && (text[open] != decisionQuotes[text[last+1]] || text[open] == '\'' && wordDecisionText(text, open-1)) {
		open--
	}
	if open < start {
		return -1
	}
	before := open
	for before > start && (unicode.IsSpace(text[before-1]) || text[before-1] == ',' || isDecisionQuote(text[before-1])) {
		before--
	}
	if before == start || text[before-1] == ':' {
		if slices.ContainsFunc(text[open:last], unicode.IsSpace) {
			return open
		}
		return -1
	}
	word := before
	for word > start && unicode.IsLetter(text[word-1]) {
		word--
	}
	if decisionSpeech[strings.ToLower(string(text[word:before]))] {
		return open
	}
	return -1
}

func isDecisionQuote(mark rune) bool {
	_, closes := decisionQuotes[mark]
	return closes || strings.ContainsRune("“‘«([", mark)
}

// splitDecisionEffects returns the value of each effect line under an Effects
// heading and the rest of the context. A line inside a fence is an example. A
// blank line takes the place of each effect line, so that the text before and
// after it does not read as one sentence.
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
				rest = append(rest, "")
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
