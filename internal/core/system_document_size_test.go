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

// req-short-documents REQ-2, REQ-3; DEC-191; DEC-188(1): each limit at its
// value gives no finding and one over gives exactly one finding, worded as
// the task states.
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
			[]string{"This requirement has 251 words. The limit is 250."}},
		{"requirement statement fields count", SizeKindRequirement, SizeContent{
			Markdown:   "# Title\n\n" + sizeProse(199) + "\n\n```conveyor:requirements\n- id: REQ-1\n  statement: ignored by the measure\n```",
			Statements: []RequirementStatement{longStory},
		}, []string{"This requirement has 251 words. The limit is 250."}},
		{"requirement block keys and IDs do not count", SizeKindRequirement, SizeContent{
			Markdown:   "# Title\n\n```conveyor:requirements\n" + strings.Repeat("- id: REQ-1\n  statement: many words in yaml here\n", 100) + "```\n" + sizeProse(10),
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: "Thing."}},
		}, nil},
		{"requirement statements at limit", SizeKindRequirement, sizeRequirement("# Title", 7), nil},
		{"requirement statements over", SizeKindRequirement, sizeRequirement("# Title", 9),
			[]string{"This requirement has 9 statements. The limit is 7."}},
		{"requirement criteria are not statements", SizeKindRequirement, SizeContent{
			Markdown: "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: "Thing.", AcceptanceCriteria: []AcceptanceCriterion{
				{ID: "AC-1.1", Statement: "A."}, {ID: "AC-1.2", Statement: "B."}, {ID: "AC-1.3", Statement: "C."}, {ID: "AC-1.4", Statement: "D."},
				{ID: "AC-1.5", Statement: "E."}, {ID: "AC-1.6", Statement: "F."}, {ID: "AC-1.7", Statement: "G."}, {ID: "AC-1.8", Statement: "H."},
			}}},
		}, nil},
		{"requirement sentence at limit", SizeKindRequirement, sizeRequirement("# Title\n\n"+sizeSentence(25), 1), nil},
		{"requirement sentence over", SizeKindRequirement, sizeRequirement("# Title\n\n"+sizeSentence(26), 1),
			[]string{"1 sentence is longer than 25 words. The longest has 26."}},
		{"requirement statement field is one sentence", SizeKindRequirement, SizeContent{
			Markdown:   "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: strings.Repeat("word ", 26)}},
		}, []string{"1 sentence is longer than 25 words. The longest has 26."}},

		// System Design words count outside every fence.
		{"design words at limit", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(600)}, nil},
		{"design words over", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(601)},
			[]string{"This design has 601 words. The limit is 600."}},
		{"design the example total", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(940)},
			[]string{"This design has 940 words. The limit is 600."}},
		{"design fences do not count", SizeKindSystemDesign, SizeContent{Markdown: sizeProse(10) + "\n\n```conveyor:governs\n" + strings.Repeat("- repo: conveyor paths words here\n", 300) + "```\n\n~~~~\n" + strings.Repeat("code words here ``` still code\n", 300) + "~~~~\n" + sizeProse(10)}, nil},
		{"design steps at limit", SizeKindSystemDesign, SizeContent{Markdown: "# Part\n\n## How it works\n\n" + sizeNumbered(8)}, nil},
		{"design steps over", SizeKindSystemDesign, SizeContent{Markdown: "# Part\n\n## How it works\n\n" + sizeNumbered(9)},
			[]string{"This design has 9 steps. The limit is 8."}},
		{"design rules at limit", SizeKindSystemDesign, SizeContent{Markdown: "## Rules\n\n" + sizeNumbered(10)}, nil},
		{"design rules over", SizeKindSystemDesign, SizeContent{Markdown: "## Rules\n\n" + sizeNumbered(11)},
			[]string{"This design has 11 rules. The limit is 10."}},
		{"design nested heading stays in its section", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n" + sizeNumbered(5) + "\n\n### Detail\n\n" + sizeNumbered(4) + "\n\n## Other\n\n" + sizeNumbered(20)},
			[]string{"This design has 9 steps. The limit is 8."}},
		{"design same level heading ends the section", SizeKindSystemDesign, SizeContent{Markdown: "## Rules\n\n" + sizeNumbered(10) + "\n\n## Notes\n\n" + sizeNumbered(10) + "\n\n# Top\n\n" + sizeNumbered(10)}, nil},
		{"design absent headings give no step or rule finding", SizeKindSystemDesign, SizeContent{Markdown: "## How It Works\n\n" + sizeNumbered(20) + "\n\n## Rules of thumb\n\n" + sizeNumbered(20)}, nil},
		{"design bullets are not steps", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n" + strings.Repeat("- Step.\n", 12)}, nil},
		{"design numbered items in fences are not steps", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n```\n" + sizeNumbered(12) + "\n```\n"}, nil},
		{"design sentence over", SizeKindSystemDesign, SizeContent{Markdown: sizeSentence(26)},
			[]string{"1 sentence is longer than 25 words. The longest has 26."}},

		// Decision words: statement, context and alternatives_rejected.
		{"decision words at limit", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(40), Context: sizeProse(40), AlternativesRejected: sizeProse(40)}}, nil},
		{"decision words over", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(40), Context: sizeProse(40), AlternativesRejected: sizeProse(41)}},
			[]string{"This decision has 121 words. The limit is 120."}},
		{"decision other fields do not count", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(10), ID: "DEC-1", Supersedes: sizeProse(200), Workspace: sizeProse(200)}}, nil},
		{"decision rules at limit", SizeKindDecision, SizeContent{Decision: Decision{Statement: "**Bold.**\n\n" + sizeNumbered(5)}}, nil},
		{"decision rules over", SizeKindDecision, SizeContent{Decision: Decision{Statement: "**Bold.**\n\n" + sizeNumbered(6)}},
			[]string{"This decision has 6 rules. The limit is 5."}},
		{"decision rules count in statement only", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeNumbered(5), Context: sizeNumbered(5), AlternativesRejected: sizeNumbered(5)}}, nil},
		{"decision sentence at limit", SizeKindDecision, SizeContent{Decision: Decision{Context: sizeSentence(25)}}, nil},
		{"decision sentence over", SizeKindDecision, SizeContent{Decision: Decision{Context: sizeSentence(26)}},
			[]string{"1 sentence is longer than 25 words. The longest has 26."}},

		// Sentence rule over several sentences.
		{"several long sentences report the longest", SizeKindSystemDesign, SizeContent{Markdown: sizeSentence(30) + " " + sizeSentence(41) + "\n\n" + sizeSentence(26) + "\n\n" + sizeSentence(25)},
			[]string{"3 sentences are longer than 25 words. The longest has 41."}},
		{"a sentence runs across lines of one paragraph", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 13) + "\n" + strings.Repeat("word ", 13)},
			[]string{"1 sentence is longer than 25 words. The longest has 26."}},
		{"a blank line ends a sentence", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 13) + "\n\n" + strings.Repeat("word ", 13)}, nil},
		{"a list item ends a sentence", SizeKindSystemDesign, SizeContent{Markdown: "- " + strings.Repeat("word ", 13) + "\n- " + strings.Repeat("word ", 13)}, nil},
		{"a list item continues on its next line", SizeKindSystemDesign, SizeContent{Markdown: "- " + strings.Repeat("word ", 13) + "\n  " + strings.Repeat("word ", 13)},
			[]string{"1 sentence is longer than 25 words. The longest has 26."}},
		{"a heading ends a sentence", SizeKindSystemDesign, SizeContent{Markdown: "## " + strings.Repeat("word ", 13) + "\n" + strings.Repeat("word ", 13)}, nil},
		{"a period inside a token ends nothing", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 13) + "file.go v1.2 " + strings.Repeat("word ", 11)},
			[]string{"1 sentence is longer than 25 words. The longest has 26."}},
		{"question and exclamation marks end sentences", SizeKindSystemDesign, SizeContent{Markdown: strings.Repeat("word ", 13) + "why? " + strings.Repeat("word ", 13) + "now! " + strings.Repeat("word ", 13)}, nil},
		{"a table row is not checked for sentence length", SizeKindSystemDesign, SizeContent{Markdown: "| " + strings.Repeat("word ", 40) + "|\n| --- |"}, nil},
		{"a table row's words count", SizeKindSystemDesign, SizeContent{Markdown: "| Kind | Limit |\n| --- | --- |\n" + strings.Repeat("| word word | 600 |\n", 300) + sizeProse(1)},
			[]string{"This design has 603 words. The limit is 600."}},

		// Review round 1 findings: each kind reads Markdown blocks the same
		// way, and only a design drops fenced text.
		{"decision counts words in a fence", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeProse(120), Context: "```\nword\n```"}},
			[]string{"This decision has 121 words. The limit is 120."}},
		{"decision fence is never a numbered rule", SizeKindDecision, SizeContent{Decision: Decision{Statement: "```\n" + sizeNumbered(6) + "\n```"}}, nil},
		{"requirement field honors paragraphs", SizeKindRequirement, SizeContent{
			Markdown:   "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: strings.Repeat("word ", 13) + "\n\n" + strings.Repeat("word ", 13)}},
		}, nil},
		{"requirement field soft-wrapped paragraph is one sentence", SizeKindRequirement, SizeContent{
			Markdown:   "# Title",
			Statements: []RequirementStatement{{ID: "REQ-1", Statement: strings.Repeat("word ", 13) + "\n" + strings.Repeat("word ", 13)}},
		}, []string{"1 sentence is longer than 25 words. The longest has 26."}},
		{"table without outer pipes is a table", SizeKindSystemDesign, SizeContent{Markdown: "Name | Value\n--- | ---\n" + strings.Repeat("word ", 26) + "| 9"}, nil},
		{"table without outer pipes counts its words", SizeKindSystemDesign, SizeContent{Markdown: "Name | Value\n--- | ---\n" + strings.Repeat("word word | 9\n", 300) + "word."},
			[]string{"This design has 603 words. The limit is 600."}},
		{"attached closing hash is heading text", SizeKindSystemDesign, SizeContent{Markdown: "## Rules#\n\n" + sizeNumbered(11)}, nil},
		{"spaced closing hash is dropped", SizeKindSystemDesign, SizeContent{Markdown: "## Rules #\n\n" + sizeNumbered(11)},
			[]string{"This design has 11 rules. The limit is 10."}},

		// Totals come before the sentence summary, one finding each.
		{"findings in order", SizeKindDecision, SizeContent{Decision: Decision{Statement: sizeNumbered(6) + "\n\n" + sizeSentence(30), Context: sizeProse(100)}},
			[]string{"This decision has 136 words. The limit is 120.", "This decision has 6 rules. The limit is 5.", "1 sentence is longer than 25 words. The longest has 30."}},
		{"design findings in order", SizeKindSystemDesign, SizeContent{Markdown: "## How it works\n\n" + sizeNumbered(9) + "\n\n## Rules\n\n" + sizeNumbered(11) + "\n\n" + sizeProse(600) + "\n\n" + sizeSentence(41) + "\n\n" + sizeSentence(30) + "\n\n" + sizeSentence(26)},
			[]string{"This design has 721 words. The limit is 600.", "This design has 9 steps. The limit is 8.", "This design has 11 rules. The limit is 10.", "3 sentences are longer than 25 words. The longest has 41."}},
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

// DEC-191: a word is a run of characters with no white space that holds at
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
	got := DocumentSizeWarnings(SizeKindDecision, SizeContent{Decision: Decision{Statement: strings.Repeat("1. 2 3 4 - word.\n", 120)}})
	want := []string{"This decision has 120 rules. The limit is 5."}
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
		{"soft-wrapped paragraph", w(13) + "\n" + w(13), counts{26, 1, 26, 0}, counts{26, 1, 26, 0}},
		{"two paragraphs", w(13) + "\n\n" + w(13), counts{26, 0, 0, 0}, counts{26, 0, 0, 0}},
		{"list items", "- " + w(13) + "\n- " + w(13), counts{26, 0, 0, 0}, counts{26, 0, 0, 0}},
		{"list item continued", "- " + w(13) + "\n  " + w(13), counts{26, 1, 26, 0}, counts{26, 1, 26, 0}},
		{"numbered list items", "1. " + w(13) + "\n2) " + w(13), counts{26, 0, 0, 2}, counts{26, 0, 0, 0}},
		{"ATX heading", "## " + w(13) + "\n" + w(13), counts{26, 0, 0, 0}, counts{26, 0, 0, 0}},
		{"ATX heading with spaced closing hashes", "## Rules ##\n\n1. Step.\n2. Step.", counts{3, 0, 0, 2}, counts{3, 0, 0, 2}},
		{"ATX heading with attached hash", "## Rules#\n\n1. Step.\n2. Step.", counts{3, 0, 0, 2}, counts{3, 0, 0, 0}},
		{"fence", "```text\n" + w(13) + "\n" + w(13) + "\n1. Step.\n## Rules\n| a | b |\n```", counts{30, 1, 26, 0}, counts{0, 0, 0, 0}},
		{"unclosed tilde fence", "~~~\n" + w(26), counts{26, 1, 26, 0}, counts{0, 0, 0, 0}},
		{"table with outer pipes", "| Name | Value |\n| --- | :---: |\n| " + w(26) + " | 9 |", counts{28, 0, 0, 0}, counts{28, 0, 0, 0}},
		{"table without outer pipes", "Name | Value\n--- | ---\n" + w(26) + " | 9", counts{28, 0, 0, 0}, counts{28, 0, 0, 0}},
		{"pipes without a delimiter row are a paragraph", "Name | " + w(25), counts{26, 1, 26, 0}, counts{26, 1, 26, 0}},
		{"a blank line ends a table", "A | B\n--- | ---\n" + w(26) + " | 9\n\n" + w(26), counts{54, 1, 26, 0}, counts{54, 1, 26, 0}},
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
