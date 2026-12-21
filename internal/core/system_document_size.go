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
	sizeFenceOpen    = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
	sizeHeading      = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t]*$`)
	sizeNumberedItem = regexp.MustCompile(`^\s*[0-9]{1,9}[.)](?:\s|$)`)
	sizeListItem     = regexp.MustCompile(`^\s*(?:[-*+]|[0-9]{1,9}[.)])(?:\s|$)`)
	sizeTableRow     = regexp.MustCompile(`^\s*\|`)
)

const requirementsFence = "```conveyor:requirements"

// DocumentSizeWarnings measures one document against the limits of its kind
// and returns one sentence for each limit it passes: totals first, then the
// sentence-length summary. An unknown kind returns no finding.
func DocumentSizeWarnings(kind string, content SizeContent) []string {
	var measure sizeMeasure
	var warnings []string
	switch kind {
	case SizeKindRequirement:
		measure.markdown(content.Markdown, sizeSkipRequirementsBlock)
		for _, statement := range content.Statements {
			measure.unit(statement.Statement)
			if story := statement.UserStory; story != nil {
				measure.unit(story.AsA)
				measure.unit(story.IWant)
				measure.unit(story.SoThat)
			}
			for _, criterion := range statement.AcceptanceCriteria {
				measure.unit(criterion.Statement)
			}
		}
		warnings = appendSizeWarning(warnings, "requirement", measure.words, "words", RequirementWordLimit)
		warnings = appendSizeWarning(warnings, "requirement", len(content.Statements), "statements", RequirementStatementLimit)
	case SizeKindSystemDesign:
		measure.markdown(content.Markdown, sizeSkipAllFences)
		warnings = appendSizeWarning(warnings, "design", measure.words, "words", SystemDesignWordLimit)
		warnings = appendSizeWarning(warnings, "design", measure.sectionItems["How it works"], "steps", SystemDesignStepLimit)
		warnings = appendSizeWarning(warnings, "design", measure.sectionItems["Rules"], "rules", SystemDesignRuleLimit)
	case SizeKindDecision:
		measure.markdown(content.Decision.Statement, sizeSkipAllFences)
		rules := measure.numberedItems
		measure.markdown(content.Decision.Context, sizeSkipAllFences)
		measure.markdown(content.Decision.AlternativesRejected, sizeSkipAllFences)
		warnings = appendSizeWarning(warnings, "decision", measure.words, "words", DecisionWordLimit)
		warnings = appendSizeWarning(warnings, "decision", rules, "rules", DecisionRuleLimit)
	default:
		return nil
	}
	switch {
	case measure.longSentences == 1:
		warnings = append(warnings, fmt.Sprintf("1 sentence is longer than %d words. The longest has %d.", SentenceWordLimit, measure.longest))
	case measure.longSentences > 1:
		warnings = append(warnings, fmt.Sprintf("%d sentences are longer than %d words. The longest has %d.", measure.longSentences, SentenceWordLimit, measure.longest))
	}
	return warnings
}

func appendSizeWarning(warnings []string, name string, count int, unit string, limit int) []string {
	if count <= limit {
		return warnings
	}
	return append(warnings, fmt.Sprintf("This %s has %d %s. The limit is %d.", name, count, unit, limit))
}

type sizeFenceRule int

const (
	sizeSkipAllFences sizeFenceRule = iota
	sizeSkipRequirementsBlock
)

// sizeMeasure accumulates word, sentence, and list counts over the counted
// text of one document.
type sizeMeasure struct {
	words         int
	longSentences int
	longest       int
	// numberedItems counts numbered list items in the last markdown call.
	numberedItems int
	// sectionItems counts numbered list items under each heading text, up
	// to the next heading of the same or a higher level.
	sectionItems map[string]int
	sentence     int
}

// markdown reads Markdown text. A heading, a list item, a paragraph, and the
// end of the text each end a sentence. A table row's words count, but the row
// is not checked for sentence length. Fenced code is skipped by rule.
func (m *sizeMeasure) markdown(text string, rule sizeFenceRule) {
	m.numberedItems = 0
	if m.sectionItems == nil {
		m.sectionItems = map[string]int{}
	}
	type section struct {
		level int
		text  string
	}
	var sections []section
	fence := ""
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if fence != "" {
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		switch rule {
		case sizeSkipRequirementsBlock:
			if line == requirementsFence {
				m.endSentence()
				fence = "```"
				continue
			}
		default:
			if match := sizeFenceOpen.FindStringSubmatch(line); match != nil {
				m.endSentence()
				fence = match[1]
				continue
			}
		}
		if strings.TrimSpace(line) == "" {
			m.endSentence()
			continue
		}
		if match := sizeHeading.FindStringSubmatch(line); match != nil {
			m.endSentence()
			level := len(match[1])
			heading := strings.TrimSpace(strings.TrimRight(match[2], "#"))
			for len(sections) > 0 && sections[len(sections)-1].level >= level {
				sections = sections[:len(sections)-1]
			}
			sections = append(sections, section{level: level, text: heading})
			m.words += sizeWordCount(heading)
			m.text(heading)
			m.endSentence()
			continue
		}
		if sizeTableRow.MatchString(line) {
			m.endSentence()
			m.words += sizeWordCount(line)
			continue
		}
		if sizeListItem.MatchString(line) {
			m.endSentence()
			if sizeNumberedItem.MatchString(line) {
				m.numberedItems++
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
}

// unit reads one statement field: plain text whose end ends a sentence.
func (m *sizeMeasure) unit(text string) {
	m.words += sizeWordCount(text)
	m.text(text)
	m.endSentence()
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
