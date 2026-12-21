package core

// Document size measure (req-short-documents REQ-2, REQ-3; DEC-191; DEC-188).
//
// DocumentSizeWarnings(kind string, content SizeContent) []string is the one
// shared measure for every caller: `conveyor plan check` and push, the
// planning chat tools, and the read that shows a pending proposal. Each
// finding is a ready-to-show sentence, and every caller shows it unchanged.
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

// Size limits (DEC-191). A document at a limit gives no finding.
const (
	RequirementWordLimit      = 250
	RequirementStatementLimit = 7
	SystemDesignWordLimit     = 600
	SystemDesignStepLimit     = 8
	SystemDesignRuleLimit     = 10
	DecisionWordLimit         = 120
	DecisionRuleLimit         = 5
	SentenceWordLimit         = 25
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
	sizeHeadingOpen  = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*))?$`)
	sizeClosingHash  = regexp.MustCompile(`(?:^|[ \t]+)#+[ \t]*$`)
	sizeNumberedItem = regexp.MustCompile(`^\s*[0-9]{1,9}[.)](?:\s|$)`)
	sizeListItem     = regexp.MustCompile(`^\s*(?:[-*+]|[0-9]{1,9}[.)])(?:\s|$)`)
	sizeBreak        = regexp.MustCompile(`^ {0,3}(?:(?:[-*_=][ \t]*){3,})$`)
	sizeDelimiterRow = regexp.MustCompile(`^:?-+:?$`)
)

const requirementsBlockInfo = "conveyor:requirements"

// sizeCounts is what the measure reads from one document.
type sizeCounts struct {
	words         int
	statements    int
	steps         int
	rules         int
	longSentences int
	longest       int
}

// DocumentSizeWarnings measures one document against the limits of its kind
// and returns one sentence for each limit it passes: totals first, then the
// sentence-length summary. An unknown kind returns no finding.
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
		warnings = appendSizeWarning(warnings, "decision", counts.words, "words", DecisionWordLimit)
		warnings = appendSizeWarning(warnings, "decision", counts.rules, "rules", DecisionRuleLimit)
	}
	switch {
	case counts.longSentences == 1:
		warnings = append(warnings, fmt.Sprintf("1 sentence is longer than %d words. The longest has %d.", SentenceWordLimit, counts.longest))
	case counts.longSentences > 1:
		warnings = append(warnings, fmt.Sprintf("%d sentences are longer than %d words. The longest has %d.", counts.longSentences, SentenceWordLimit, counts.longest))
	}
	return warnings
}

// measureDocument reads every counted text of a document through the same
// Markdown block reader. The one difference between kinds is fenced text: a
// design drops it, and a requirement and a decision count it. A requirement
// body always drops its conveyor:requirements block, whose statement text is
// read from the decoded Statements instead.
func measureDocument(kind string, content SizeContent) (sizeCounts, bool) {
	var measure sizeMeasure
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
		counts.rules = measure.markdown(content.Decision.Statement, sizeKeepFences)
		measure.markdown(content.Decision.Context, sizeKeepFences)
		measure.markdown(content.Decision.AlternativesRejected, sizeKeepFences)
	default:
		return sizeCounts{}, false
	}
	counts.words = measure.words
	counts.longSentences = measure.longSentences
	counts.longest = measure.longest
	return counts, true
}

func appendSizeWarning(warnings []string, name string, count int, unit string, limit int) []string {
	if count <= limit {
		return warnings
	}
	return append(warnings, fmt.Sprintf("This %s has %d %s. The limit is %d.", name, count, unit, limit))
}

// sizeFencePolicy reports whether the measure drops a fenced block, given its
// info string.
type sizeFencePolicy func(info string) bool

func sizeDropFences(string) bool { return true }
func sizeKeepFences(string) bool { return false }

// sizeMeasure accumulates word, sentence, and list counts over the counted
// text of one document.
type sizeMeasure struct {
	words         int
	longSentences int
	longest       int
	// sectionItems counts numbered list items under each heading text, up
	// to the next heading of the same or a higher level.
	sectionItems map[string]int
	sentence     int
}

type sizeFence struct {
	marker string
	drop   bool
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
	}
	type section struct {
		level int
		text  string
	}
	var sections []section
	var fence *sizeFence
	inTable, delimiterRow := false, -1
	numbered := 0
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for index, line := range lines {
		if fence != nil {
			if sizeClosesFence(line, fence.marker) {
				fence = nil
				m.endSentence()
				continue
			}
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
		if match := sizeFenceOpen.FindStringSubmatch(line); match != nil && !(match[1][0] == '`' && strings.Contains(match[2], "`")) {
			inTable = false
			m.endSentence()
			fence = &sizeFence{marker: match[1], drop: drop(strings.TrimSpace(match[2]))}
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
			if sizeNumberedItem.MatchString(line) {
				numbered++
				seen := map[string]bool{}
				for _, open := range sections {
					if !seen[open.text] {
						seen[open.text] = true
						m.sectionItems[open.text]++
					}
				}
			}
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
	if m.sentence > SentenceWordLimit {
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
