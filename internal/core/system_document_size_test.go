package core

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// sizeProse returns n words in sentences of at most five words, so it never
// passes the sentence limit.
func sizeProse(n int) string {
	var words []string
	for index := 1; index <= n; index++ {
		word := "word"
		if index%5 == 0 || index == n {
			word = "word."
		}
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

// sizeSentence returns one sentence of n words.
func sizeSentence(n int) string {
	return strings.TrimSuffix(strings.Repeat("word ", n), " ") + "."
}

func sizeNumbered(n int) string {
	var lines []string
	for index := 1; index <= n; index++ {
		lines = append(lines, fmt.Sprintf("%d. Step.", index))
	}
	return strings.Join(lines, "\n")
}

func sizeRequirement(prose string, statements int) SizeContent {
	content := SizeContent{Markdown: prose + "\n\n```conveyor:requirements\n"}
	for index := 1; index <= statements; index++ {
		content.Markdown += fmt.Sprintf("- id: REQ-%d\n  statement: Thing.\n", index)
		content.Statements = append(content.Statements, RequirementStatement{ID: fmt.Sprintf("REQ-%d", index), Statement: "Thing."})
	}
	content.Markdown += "```\n"
	return content
}

// The advice is written out here, because people and agents read exactly these
// words and act on them.
const (
	sizeAdvice     = "Consider splitting broad scope or moving implementation detail to code rather than squeezing prose or cramming peer concepts into acceptance criteria."
	sentenceAdvice = "Split run-on sentences for clarity rather than compressing into shorthand."
)

// Each guideline at its value gives no finding, and one over gives exactly one
// finding.
func TestDocumentSizeWarnings(t *testing.T) {
	longStory := RequirementStatement{
		ID: "REQ-1", Statement: "Thing.",
		UserStory:          &RequirementUserStory{AsA: sizeProse(10), IWant: sizeProse(10), SoThat: sizeProse(10)},
		AcceptanceCriteria: []AcceptanceCriterion{{ID: "AC-1.1", Statement: sizeProse(20)}},
	}
	cases := []struct {
		name    string
		kind    string
		content SizeContent
		want    []string
	}{
		// Requirement words: prose plus each statement, criterion and story
		// field. "# Title" is 1 word, each "Thing." is 1 word.
		{"requirement words at limit", SizeKindRequirement, sizeRequirement("# Title\n\n"+sizeProse(248), 1), nil},
		{"requirement words over", SizeKindRequirement, sizeRequirement("# Title\n\n"+sizeProse(249), 1),
			[]string{"This requirement has 251 words (guideline: 250). " + sizeAdvice}},
		{"requirement statement fields count", SizeKindRequirement, SizeContent{
			Markdown:   "# Title\n\n" + sizeProse(199) + "\n\n```conveyor:requirements\n- id: REQ-1\n  statement: ignored by the measure\n```",
			Statements: []RequirementStatement{longStory},
		}, []string{"This requirement has 251 words (guideline: 250). " + sizeAdvice}},
		{"requirement block keys and IDs do not count", SizeKindRequirement, SizeContent{
			Markdown:   "# Title\n\n```conveyor:requirements\n" + strings.Repeat("- id: REQ-1\n  statement: many words in yaml here\n", 100) + "```\n" + sizeProse(10),
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: "Thing."}},
		}, nil},
		{"requirement statements at limit", SizeKindRequirement, sizeRequirement("# Title", 7), nil},
		{"requirement statements over", SizeKindRequirement, sizeRequirement("# Title", 9),
			[]string{"This requirement has 9 statements (guideline: 7). " + sizeAdvice}},
		{"requirement criteria are not statements", SizeKindRequirement, SizeContent{
			Markdown: "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: "Thing.", AcceptanceCriteria: []AcceptanceCriterion{
				{ID: "AC-1.1", Statement: "A."}, {ID: "AC-1.2", Statement: "B."}, {ID: "AC-1.3", Statement: "C."}, {ID: "AC-1.4", Statement: "D."},
				{ID: "AC-1.5", Statement: "E."}, {ID: "AC-1.6", Statement: "F."}, {ID: "AC-1.7", Statement: "G."}, {ID: "AC-1.8", Statement: "H."},
			}}},
		}, nil},
		{"requirement sentence at limit", SizeKindRequirement, sizeRequirement("# Title\n\n"+sizeSentence(35), 1), nil},
		{"requirement sentence over", SizeKindRequirement, sizeRequirement("# Title\n\n"+sizeSentence(36), 1),
			[]string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},
		{"requirement statement field is one sentence", SizeKindRequirement, SizeContent{
			Markdown:   "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: strings.Repeat("word ", 36)}},
		}, []string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},

		// System Design words count outside every fence.
		{"design words at limit", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(600)}, nil},
		{"design words over", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(601)},
			[]string{"This design has 601 words (guideline: 600). " + sizeAdvice}},
		{"design the example total", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(940)},
			[]string{"This design has 940 words (guideline: 600). " + sizeAdvice}},
		{"design fences do not count", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(10) + "\n\n```conveyor:governs\n" + strings.Repeat("- repo: conveyor paths words here\n", 300) + "```\n\n~~~~\n" + strings.Repeat("code words here ``` still code\n", 300) + "~~~~\n" + sizeProse(10)}, nil},
		{"design steps at limit", SizeKindSystemDesign, SizeContent{Markdown: "# Part\n\n## How it works\n\n" + sizeNumbered(8)}, nil},
		{"design steps over", SizeKindSystemDesign, SizeContent{Markdown: "# Part\n\n## How it works\n\n" + sizeNumbered(9)},
			[]string{"This design has 9 steps (guideline: 8). " + sizeAdvice}},
		{"design rules at limit", SizeKindSystemDesign, SizeContent{Markdown: "## Rules\n\n" + sizeNumbered(10)}, nil},
		{"design rules over", SizeKindSystemDesign, SizeContent{Markdown: "## Rules\n\n" + sizeNumbered(11)},
			[]string{"This design has 11 rules (guideline: 10). " + sizeAdvice}},
		{"design nested heading stays in its section", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n" + sizeNumbered(5) + "\n\n### Detail\n\n" + sizeNumbered(4) + "\n\n## Other\n\n" + sizeNumbered(20)},
			[]string{"This design has 9 steps (guideline: 8). " + sizeAdvice}},
		{"design same level heading ends the section", SizeKindSystemDesign, SizeContent{Markdown: "## Rules\n\n" + sizeNumbered(10) + "\n\n## Notes\n\n" + sizeNumbered(10) + "\n\n# Top\n\n" + sizeNumbered(10)}, nil},
		{"design absent headings give no step or rule finding", SizeKindSystemDesign, SizeContent{Markdown: "## How It Works\n\n" + sizeNumbered(20) + "\n\n## Rules of thumb\n\n" + sizeNumbered(20)}, nil},
		{"design bullets are not steps", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n" + strings.Repeat("- Step.\n", 12)}, nil},
		{"design numbered items in fences are not steps", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n```\n" + sizeNumbered(12) + "\n```\n"}, nil},
		{"design sentence over", SizeKindSystemDesign, SizeContent{Markdown: sizeSentence(36)},
			[]string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},

		// Decision words: statement, context and alternatives_rejected.
		{"decision words at limit", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(70), Context: sizeProse(70), AlternativesRejected: sizeProse(60)}}, nil},
		{"decision words over", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(70), Context: sizeProse(70), AlternativesRejected: sizeProse(61)}},
			[]string{"This decision has 201 words (guideline: 200). " + sizeAdvice}},
		{"decision other fields do not count", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(10), ID: "DEC-1", Supersedes: sizeProse(200), Workspace: sizeProse(200)}}, nil},
		{"decision rules at limit", SizeKindDecision, SizeContent{Decision: Decision{Statement: "**Bold.**\n\n" + sizeNumbered(5)}}, nil},
		{"decision rules over", SizeKindDecision, SizeContent{Decision: Decision{Statement: "**Bold.**\n\n" + sizeNumbered(6)}},
			[]string{"This decision has 6 rules (guideline: 5). " + sizeAdvice}},
		{"decision rules count in statement only", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeNumbered(5), Context: sizeNumbered(5), AlternativesRejected: sizeNumbered(5)}}, nil},
		{"decision sentence at limit", SizeKindDecision, SizeContent{Decision: Decision{Context: sizeSentence(35)}}, nil},
		{"decision sentence over", SizeKindDecision, SizeContent{Decision: Decision{Context: sizeSentence(36)}},
			[]string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},

		// Sentence rule over several sentences.
		{"several long sentences report the longest", SizeKindSystemDesign, SizeContent{Markdown: sizeSentence(40) + " " + sizeSentence(41) + "\n\n" + sizeSentence(36) + "\n\n" + sizeSentence(35)},
			[]string{"3 sentences have over 35 words (longest: 41). " + sentenceAdvice}},
		{"a sentence runs across lines of one paragraph", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 18) + "\n" + strings.Repeat("word ", 18)},
			[]string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},
		{"a blank line ends a sentence", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 18) + "\n\n" + strings.Repeat("word ", 18)}, nil},
		{"a list item ends a sentence", SizeKindSystemDesign, SizeContent{Markdown: "- " + strings.Repeat("word ", 18) + "\n- " + strings.Repeat("word ", 18)}, nil},
		{"a list item continues on its next line", SizeKindSystemDesign, SizeContent{Markdown: "- " + strings.Repeat("word ", 18) + "\n  " + strings.Repeat("word ", 18)},
			[]string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},
		{"a heading ends a sentence", SizeKindSystemDesign, SizeContent{Markdown: "## " + strings.Repeat("word ", 18) + "\n" + strings.Repeat("word ", 18)}, nil},
		{"a period inside a token ends nothing", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 18) + "file.go v1.2 " + strings.Repeat("word ", 16)},
			[]string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},
		{"question and exclamation marks end sentences", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 18) + "why? " + strings.Repeat("word ", 18) + "now! " + strings.Repeat("word ", 18)}, nil},
		{"a table row is not checked for sentence length", SizeKindSystemDesign, SizeContent{Markdown: "| " + strings.Repeat("word ", 40) + "|\n| --- |"}, nil},
		{"a table row's words count", SizeKindSystemDesign, SizeContent{Markdown: "| Kind | Limit |\n| --- | --- |\n" + strings.Repeat("| word word | 600 |\n", 300) + sizeProse(1)},
			[]string{"This design has 603 words (guideline: 600). " + sizeAdvice}},

		// Review round 1 findings: each kind reads Markdown blocks the same
		// way, and only a design drops fenced text.
		{"decision counts words in a fence", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(200), Context: "```\nword\n```"}},
			[]string{"This decision has 201 words (guideline: 200). " + sizeAdvice}},
		{"decision fence is never a numbered rule", SizeKindDecision, SizeContent{Decision: Decision{Statement: "```\n" + sizeNumbered(6) + "\n```"}}, nil},
		{"requirement field honors paragraphs", SizeKindRequirement, SizeContent{
			Markdown:   "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: strings.Repeat("word ", 18) + "\n\n" + strings.Repeat("word ", 18)}},
		}, nil},
		{"requirement field soft-wrapped paragraph is one sentence", SizeKindRequirement, SizeContent{
			Markdown:   "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: strings.Repeat("word ", 18) + "\n" + strings.Repeat("word ", 18)}},
		}, []string{"1 sentence has over 35 words (longest: 36). " + sentenceAdvice}},
		{"table without outer pipes is a table", SizeKindSystemDesign, SizeContent{Markdown: "Name | Value\n--- | ---\n" + strings.Repeat("word ", 36) + "| 9"}, nil},
		{"table without outer pipes counts its words", SizeKindSystemDesign, SizeContent{Markdown: "Name | Value\n--- | ---\n" + strings.Repeat("word word | 9\n", 300) + "word."},
			[]string{"This design has 603 words (guideline: 600). " + sizeAdvice}},
		{"attached closing hash is heading text", SizeKindSystemDesign, SizeContent{Markdown: "## Rules#\n\n" + sizeNumbered(11)}, nil},
		{"spaced closing hash is dropped", SizeKindSystemDesign, SizeContent{Markdown: "## Rules #\n\n" + sizeNumbered(11)},
			[]string{"This design has 11 rules (guideline: 10). " + sizeAdvice}},

		// Totals come before the sentence summary, one finding each.
		{"findings in order", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeNumbered(6) + "\n\n" + sizeSentence(40), Context: sizeProse(200)}},
			[]string{"This decision has 246 words (guideline: 200). " + sizeAdvice, "This decision has 6 rules (guideline: 5). " + sizeAdvice, "1 sentence has over 35 words (longest: 40). " + sentenceAdvice}},
		{"design findings in order", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n" + sizeNumbered(9) + "\n\n## Rules\n\n" + sizeNumbered(11) + "\n\n" + sizeProse(600) + "\n\n" + sizeSentence(41) + "\n\n" + sizeSentence(40) + "\n\n" + sizeSentence(36)},
			[]string{"This design has 741 words (guideline: 600). " + sizeAdvice, "This design has 9 steps (guideline: 8). " + sizeAdvice, "This design has 11 rules (guideline: 10). " + sizeAdvice, "3 sentences have over 35 words (longest: 41). " + sentenceAdvice}},
		{"unknown kind", "reference", SizeContent{Markdown: sizeProse(5000)}, nil},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got := DocumentSizeWarnings(test.kind, test.content)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("DocumentSizeWarnings = %q, want %q", got, test.want)
			}
		})
	}
}

// A word is a run of characters with no white space that holds at
// least one letter.
func TestDocumentSizeWordRule(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"one two three", 3},
		{"1. 2) - * + # ## > | --- ** ` ``` 940 3.5 2026-12-21 — –", 0},
		{"**bold** `code` [link](url) REQ-2 v2 x86 café 日本 «mot»", 9},
		{"  spaced\tout\nlines  ", 3},
		{"", 0},
	}
	for _, test := range cases {
		if got := sizeWordCount(test.text); got != test.want {
			t.Errorf("sizeWordCount(%q) = %d, want %d", test.text, got, test.want)
		}
	}
	// A list marker and a bare number are not words in a document either.
	got := DocumentSizeWarnings(SizeKindDecision, SizeContent{Decision: Decision{Statement: strings.Repeat("1. 2 3 4 - word.\n", 200)}})
	want := []string{"This decision has 200 rules (guideline: 5). " + sizeAdvice}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("markers counted as words: %q", got)
	}
}

// Every counted text goes through one Markdown block reader: the design
// body, the requirement body, each decoded requirement field, and each
// decision field. The one difference is that a design drops fenced text and
// the other kinds count it. rules is the design's Rules count for a design
// and the numbered items of the statement for a decision.
func TestDocumentSizeBlockShapes(t *testing.T) {
	w := func(n int) string { return strings.TrimSuffix(strings.Repeat("word ", n), " ") }
	type counts struct{ words, long, longest, rules int }
	cases := []struct {
		name   string
		text   string
		counts counts // requirement and decision
		design counts
	}{
		{"plain paragraph", "Short words here.", counts{3, 0, 0, 0}, counts{3, 0, 0, 0}},
		{"soft-wrapped paragraph", w(18) + "\n" + w(18), counts{36, 1, 36, 0}, counts{36, 1, 36, 0}},
		{"two paragraphs", w(18) + "\n\n" + w(18), counts{36, 0, 0, 0}, counts{36, 0, 0, 0}},
		{"list items", "- " + w(18) + "\n- " + w(18), counts{36, 0, 0, 0}, counts{36, 0, 0, 0}},
		{"list item continued", "- " + w(18) + "\n  " + w(18), counts{36, 1, 36, 0}, counts{36, 1, 36, 0}},
		{"numbered list items", "1. " + w(18) + "\n2) " + w(18), counts{36, 0, 0, 2}, counts{36, 0, 0, 0}},
		{"ATX heading", "## " + w(18) + "\n" + w(18), counts{36, 0, 0, 0}, counts{36, 0, 0, 0}},
		{"ATX heading with spaced closing hashes", "## Rules ##\n\n1. Step.\n2. Step.", counts{3, 0, 0, 2}, counts{3, 0, 0, 2}},
		{"ATX heading with attached hash", "## Rules#\n\n1. Step.\n2. Step.", counts{3, 0, 0, 2}, counts{3, 0, 0, 0}},
		{"fence", "```text\n" + w(18) + "\n" + w(18) + "\n1. Step.\n## Rules\n| a | b |\n```", counts{40, 1, 36, 0}, counts{0, 0, 0, 0}},
		{"unclosed tilde fence", "~~~\n" + w(36), counts{36, 1, 36, 0}, counts{0, 0, 0, 0}},
		{"table with outer pipes", "| Name | Value |\n| --- | :---: |\n| " + w(36) + " | 9 |", counts{38, 0, 0, 0}, counts{38, 0, 0, 0}},
		{"table without outer pipes", "Name | Value\n--- | ---\n" + w(36) + " | 9", counts{38, 0, 0, 0}, counts{38, 0, 0, 0}},
		{"pipes without a delimiter row are a paragraph", "Name | " + w(35), counts{36, 1, 36, 0}, counts{36, 1, 36, 0}},
		{"a blank line ends a table", "A | B\n--- | ---\n" + w(36) + " | 9\n\n" + w(36), counts{74, 1, 36, 0}, counts{74, 1, 36, 0}},
	}
	for _, test := range cases {
		places := []struct {
			place string
			kind  string
			in    SizeContent
			want  counts
		}{
			{"design body", SizeKindSystemDesign, SizeContent{Markdown: test.text}, test.design},
			{"requirement body", SizeKindRequirement, SizeContent{Markdown: test.text}, counts{test.counts.words, test.counts.long, test.counts.longest, 0}},
			{"requirement field", SizeKindRequirement, SizeContent{Statements: []RequirementStatement{{ID: "REQ-1", Statement: test.text}}}, counts{test.counts.words, test.counts.long, test.counts.longest, 0}},
			{"decision statement", SizeKindDecision, SizeContent{Decision: Decision{Statement: test.text}}, test.counts},
			{"decision context", SizeKindDecision, SizeContent{Decision: Decision{Context: test.text}}, counts{test.counts.words, test.counts.long, test.counts.longest, 0}},
		}
		for _, place := range places {
			measured, ok := measureDocument(place.kind, place.in)
			if !ok {
				t.Fatalf("%s in %s: kind refused", test.name, place.place)
			}
			got := counts{measured.words, measured.longSentences, measured.longest, measured.rules}
			if got != place.want {
				t.Errorf("%s in %s: got %+v, want %+v", test.name, place.place, got, place.want)
			}
		}
	}
}
