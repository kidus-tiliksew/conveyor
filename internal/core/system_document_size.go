package core

// Document size measure.
//
// DocumentSizeWarnings(kind string, content SizeContent) []string is the one
// shared measure for every caller: `conveyor plan check` and push, the
// planning chat tools, and the read that shows a pending proposal. Each
// finding is ready-to-show advice, and every caller shows it unchanged.
// A finding is a warning only: no caller refuses, fails, or blocks for it.

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Document kinds the size measure accepts.
const (
	SizeKindRequirement  = "requirement"
	SizeKindSystemDesign = "system_design"
	SizeKindDecision     = "decision"
)

// Size guidelines. A document at a guideline gives no finding. Task
// descriptions have their own sentence length, so a change here leaves them
// alone.
const (
	RequirementWordLimit          = 600
	RequirementStatementLimit     = 7
	SystemDesignWordLimit         = 600
	SystemDesignStepLimit         = 8
	SystemDesignRuleLimit         = 10
	DecisionWordLimit             = 500
	ArchitectureDecisionWordLimit = 800
	DecisionRuleLimit             = 5
	SentenceWordLimit             = 35
)

// SizeContent is the text a size measure reads. Only the fields of the given
// kind are read: Markdown and Statements for a requirement, Markdown for a
// System Design document, and Decision for a decision.
type SizeContent struct {
	// Markdown is the requirement or System Design document body. For a
	// requirement the conveyor:requirements block is skipped; its statement
	// text is read from Statements.
	Markdown string
	// Statements are the requirement's parsed REQ-n entries.
	Statements []RequirementStatement
	// Decision supplies statement, context, and alternatives_rejected.
	Decision Decision
}

var (
	sizeFenceOpen    = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	sizeListFence    = regexp.MustCompile("^(\\s*(?:(?:[-*+]|[0-9]{1,9}[.)])[ \\t]{1,4})+)((?:`{3,}|~{3,}).*)$")
	sizeHeadingOpen  = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*))?$`)
	sizeClosingHash  = regexp.MustCompile(`(?:^|[ \t]+)#+[ \t]*$`)
	sizeNumberedItem = regexp.MustCompile(`^\s*[0-9]{1,9}[.)](?:\s|$)`)
	sizeListItem     = regexp.MustCompile(`^\s*(?:[-*+]|[0-9]{1,9}[.)])(?:\s|$)`)
	sizeBreak        = regexp.MustCompile(`^ {0,3}(?:(?:[-*_=][ \t]*){3,})$`)
	sizeDelimiterRow = regexp.MustCompile(`^:?-+:?$`)
)

const requirementsBlockInfo = "conveyor:requirements"

// architectureSections are the headings that mark a decision's context as an
// architecture decision. A decision can also state its kind and hold these
// sections in fields of their own, and the measure treats both alike.
var architectureSections = []string{"Target state", "Transition rules", "Rollback plan"}

// sizeCounts is what the measure reads from one document.
type sizeCounts struct {
	architecture  bool
	words         int
	statements    int
	steps         int
	rules         int
	longSentences int
	longest       int
}

// sizeSplitAdvice follows every total. Without it, writers silence a warning by
// squeezing the prose, which leaves the document broad and hard to read.
const sizeSplitAdvice = "Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria."

// DocumentSizeWarnings measures one document against the guidelines of its
// kind and returns one finding for each guideline it passes: totals first, then
// the sentence-length summary. An unknown kind returns no finding.
func DocumentSizeWarnings(kind string, content SizeContent) []string {
	counts, ok := measureDocument(kind, content)
	if !ok {
		return nil
	}
	var warnings []string
	switch kind {
	case SizeKindRequirement:
		warnings = appendSizeWarning(warnings, "requirement", counts.words, "words", RequirementWordLimit)
		warnings = appendSizeWarning(warnings, "requirement", counts.statements, "statements", RequirementStatementLimit)
	case SizeKindSystemDesign:
		warnings = appendSizeWarning(warnings, "design", counts.words, "words", SystemDesignWordLimit)
		warnings = appendSizeWarning(warnings, "design", counts.steps, "steps", SystemDesignStepLimit)
		warnings = appendSizeWarning(warnings, "design", counts.rules, "rules", SystemDesignRuleLimit)
	case SizeKindDecision:
		name, wordLimit := "decision", DecisionWordLimit
		if counts.architecture {
			name, wordLimit = "architecture decision", ArchitectureDecisionWordLimit
		}
		warnings = appendSizeWarning(warnings, name, counts.words, "words", wordLimit)
		warnings = appendSizeWarning(warnings, name, counts.rules, "rules", DecisionRuleLimit)
	}
	switch {
	case counts.longSentences == 1:
		warnings = append(warnings, fmt.Sprintf("1 sentence has over %d words (longest: %d). Split run-on sentences for clarity rather than compressing into shorthand.", SentenceWordLimit, counts.longest))
	case counts.longSentences > 1:
		warnings = append(warnings, fmt.Sprintf("%d sentences have over %d words (longest: %d). Split run-on sentences for clarity rather than compressing into shorthand.", counts.longSentences, SentenceWordLimit, counts.longest))
	}
	return warnings
}

// measureDocument reads every counted text of a document through the same
// Markdown block reader. The one difference between shapes is fenced text: a
// design drops it, a requirement and a standard decision count it, and an
// architecture decision drops only diagram source. A requirement body always
// drops its conveyor:requirements block, whose statement text is read from the
// decoded Statements instead.
func measureDocument(kind string, content SizeContent) (sizeCounts, bool) {
	measure := sizeMeasure{sentenceLimit: SentenceWordLimit}
	var counts sizeCounts
	switch kind {
	case SizeKindRequirement:
		measure.markdown(content.Markdown, func(info string) bool { return info == requirementsBlockInfo })
		for _, statement := range content.Statements {
			measure.markdown(statement.Statement, sizeKeepFences)
			if story := statement.UserStory; story != nil {
				measure.markdown(story.AsA, sizeKeepFences)
				measure.markdown(story.IWant, sizeKeepFences)
				measure.markdown(story.SoThat, sizeKeepFences)
			}
			for _, criterion := range statement.AcceptanceCriteria {
				measure.markdown(criterion.Statement, sizeKeepFences)
			}
		}
		counts.statements = len(content.Statements)
	case SizeKindSystemDesign:
		measure.markdown(content.Markdown, sizeDropFences)
		counts.steps = measure.sectionItems["How it works"]
		counts.rules = measure.sectionItems["Rules"]
	case SizeKindDecision:
		drop := sizeKeepFences
		if counts.architecture = content.Decision.Kind == DecisionArchitecture || isArchitectureContext(content.Decision.Context); counts.architecture {
			drop, measure.listFences = sizeDropDiagrams, true
		}
		counts.rules = measure.markdown(content.Decision.Statement, drop)
		measure.markdown(content.Decision.Context, drop)
		measure.markdown(content.Decision.AlternativesRejected, drop)
		for _, section := range []string{content.Decision.TargetState, content.Decision.TransitionRules, content.Decision.RollbackPlan} {
			measure.markdown(section, drop)
		}
	default:
		return sizeCounts{}, false
	}
	counts.words = measure.words
	counts.longSentences = measure.longSentences
	counts.longest = measure.longest
	return counts, true
}

// architectureContextSections returns the architecture sections that a
// decision's context fills: a real heading with text under it.
func architectureContextSections(context string) map[string]bool {
	scan := sizeMeasure{listFences: true}
	scan.markdown(context, sizeDropFences)
	return scan.filled
}

// isArchitectureContext reports whether a decision's context has a heading for
// every architecture section. It uses the block reader, so a heading inside a
// fence or a quotation is an example and does not count.
func isArchitectureContext(context string) bool {
	scan := sizeMeasure{listFences: true}
	scan.markdown(context, sizeDropFences)
	for _, section := range architectureSections {
		if !scan.headings[section] {
			return false
		}
	}
	return true
}

func appendSizeWarning(warnings []string, name string, count int, unit string, limit int) []string {
	if count <= limit {
		return warnings
	}
	return append(warnings, fmt.Sprintf("This %s has %d %s (guideline: %d). %s", name, count, unit, limit, sizeSplitAdvice))
}

// sizeFencePolicy reports whether the measure drops a fenced block, given its
// info string.
type sizeFencePolicy func(info string) bool

func sizeDropFences(string) bool { return true }
func sizeKeepFences(string) bool { return false }

// sizeDropDiagrams drops a fence whose first info word is mermaid. Readers see
// the drawing, not its source, so the source is not prose to shorten.
func sizeDropDiagrams(info string) bool {
	fields := strings.Fields(info)
	return len(fields) > 0 && fields[0] == "mermaid"
}

// sizeMeasure accumulates word, sentence, and list counts over the counted
// text of one document.
type sizeMeasure struct {
	// sentenceLimit is the most words a sentence holds before it is long.
	sentenceLimit int
	words         int
	longSentences int
	longest       int
	// sectionItems counts numbered list items under each heading text, up
	// to the next heading of the same or a higher level.
	sectionItems map[string]int
	// headings holds the text of every heading outside a fence.
	headings map[string]bool
	// filled holds the heading of every section with text of its own. A
	// heading below it is no text, and a diagram is.
	filled map[string]bool
	// listFences also reads a fence that opens on a list item's own line, so
	// that an example or a diagram in a list is not read as prose. Only
	// architecture decisions use it; the other shapes keep their counts.
	listFences bool
	sentence   int
}

type sizeFence struct {
	marker string
	drop   bool
	// indent is the width of the list marker before the fence. A line with
	// less indentation leaves the list item and so ends the fence.
	indent int
}

// markdown reads one counted text as Markdown blocks and returns the number
// of numbered list items in it.
//
//   - A paragraph runs over soft-wrapped lines; a blank line ends it.
//   - A list item, an ATX heading, a table, a fence, and a thematic break
//     each start a new block, and every block end ends a sentence.
//   - An ATX heading drops its closing hashes only when white space comes
//     before them, as CommonMark states.
//   - A table is a header row with a pipe, then a delimiter row with a pipe
//     whose cells hold only hyphens and colons; outer pipes are optional. Its
//     rows run to a blank line or the next block. Their words count, and they
//     are not checked for sentence length.
//   - Fenced text is dropped or counted by policy. Counted fenced text is one
//     block of plain text: no list item, heading, or table inside it.
//
// A sentence ends at `.`, `?`, or `!` before white space, and at the end of
// a block.
func (m *sizeMeasure) markdown(text string, drop sizeFencePolicy) int {
	if m.sectionItems == nil {
		m.sectionItems = map[string]int{}
		m.headings, m.filled = map[string]bool{}, map[string]bool{}
	}
	type section struct {
		level int
		text  string
	}
	var sections []section
	var fence *sizeFence
	inTable, delimiterRow := false, -1
	numbered := 0
	fill := func(line string) {
		if strings.IndexFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
			return
		}
		for _, open := range sections {
			m.filled[open.text] = true
		}
	}
	countItem := func(line string) {
		if !sizeNumberedItem.MatchString(line) {
			return
		}
		numbered++
		seen := map[string]bool{}
		for _, open := range sections {
			if !seen[open.text] {
				seen[open.text] = true
				m.sectionItems[open.text]++
			}
		}
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for index, line := range lines {
		if fence != nil && fence.indent > 0 && strings.TrimSpace(line) != "" {
			if len(line)-len(strings.TrimLeft(line, " \t")) < fence.indent {
				fence = nil
				m.endSentence()
			} else {
				line = line[fence.indent:]
			}
		}
		if fence != nil {
			if sizeClosesFence(line, fence.marker) {
				fence = nil
				m.endSentence()
				continue
			}
			fill(line)
			if !fence.drop {
				m.words += sizeWordCount(line)
				m.text(line)
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			inTable = false
			m.endSentence()
			continue
		}
		opener, indent := line, 0
		if m.listFences {
			if match := sizeListFence.FindStringSubmatch(line); match != nil {
				opener, indent = match[2], len(match[1])
			}
		}
		if match := sizeFenceOpen.FindStringSubmatch(opener); match != nil && !(match[1][0] == '`' && strings.Contains(match[2], "`")) {
			inTable = false
			m.endSentence()
			if indent > 0 {
				countItem(line)
			}
			fence = &sizeFence{marker: match[1], drop: drop(strings.TrimSpace(match[2])), indent: indent}
			continue
		}
		if match := sizeHeadingOpen.FindStringSubmatch(line); match != nil {
			inTable = false
			m.endSentence()
			level := len(match[1])
			heading := strings.TrimSpace(sizeClosingHash.ReplaceAllString(strings.TrimRight(match[2], " \t"), ""))
			for len(sections) > 0 && sections[len(sections)-1].level >= level {
				sections = sections[:len(sections)-1]
			}
			sections = append(sections, section{level: level, text: heading})
			m.headings[heading] = true
			m.words += sizeWordCount(heading)
			m.text(heading)
			m.endSentence()
			continue
		}
		if inTable && index != delimiterRow && (sizeListItem.MatchString(line) || sizeBreak.MatchString(line)) {
			inTable = false
		}
		if !inTable && index+1 < len(lines) && sizeTableStart(line, lines[index+1]) {
			inTable, delimiterRow = true, index+1
			m.endSentence()
		}
		// A list marker without text after it says nothing.
		fill(sizeListItem.ReplaceAllString(line, ""))
		if inTable {
			m.words += sizeWordCount(line)
			continue
		}
		if sizeBreak.MatchString(line) {
			m.endSentence()
			continue
		}
		if sizeListItem.MatchString(line) {
			m.endSentence()
			countItem(line)
		}
		m.words += sizeWordCount(line)
		m.text(line)
	}
	m.endSentence()
	return numbered
}

// sizeClosesFence reports whether line closes a fence opened by marker: the
// same character, at least as many, and nothing else but white space.
func sizeClosesFence(line, marker string) bool {
	trimmed := strings.TrimRight(line, " \t")
	indent := len(trimmed) - len(strings.TrimLeft(trimmed, " "))
	if indent > 3 {
		return false
	}
	trimmed = trimmed[indent:]
	return strings.HasPrefix(trimmed, marker) && strings.Trim(trimmed, marker[:1]) == ""
}

// sizeTableStart reports whether header and delimiter begin a table.
func sizeTableStart(header, delimiter string) bool {
	if !strings.Contains(header, "|") || !strings.Contains(delimiter, "|") {
		return false
	}
	cells := sizeTableCells(delimiter)
	for _, cell := range cells {
		if !sizeDelimiterRow.MatchString(cell) {
			return false
		}
	}
	return len(cells) == len(sizeTableCells(header))
}

func sizeTableCells(row string) []string {
	row = strings.TrimSpace(strings.ReplaceAll(row, `\|`, ""))
	row = strings.TrimPrefix(row, "|")
	row = strings.TrimSuffix(row, "|")
	cells := strings.Split(row, "|")
	for index := range cells {
		cells[index] = strings.TrimSpace(cells[index])
	}
	return cells
}

// text adds the words of text to the open sentence. A sentence ends at `.`,
// `?`, or `!` before white space, so a field that ends a token ends it.
func (m *sizeMeasure) text(text string) {
	for _, token := range strings.Fields(text) {
		if sizeIsWord(token) {
			m.sentence++
		}
		if strings.ContainsAny(token[len(token)-1:], ".?!") {
			m.endSentence()
		}
	}
}

func (m *sizeMeasure) endSentence() {
	if m.sentence > m.sentenceLimit {
		m.longSentences++
		if m.sentence > m.longest {
			m.longest = m.sentence
		}
	}
	m.sentence = 0
}

// sizeWordCount counts the words of text. A word is a run of characters
// with no white space that holds at least one letter, so a list marker, a
// bare number, and a Markdown mark are not words.
func sizeWordCount(text string) int {
	count := 0
	for _, token := range strings.Fields(text) {
		if sizeIsWord(token) {
			count++
		}
	}
	return count
}

func sizeIsWord(token string) bool {
	for _, character := range token {
		if unicode.IsLetter(character) {
			return true
		}
	}
	return false
}
