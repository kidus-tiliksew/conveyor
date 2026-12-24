package core

import (
	"slices"
	"strings"
	"testing"
)

// Every warning case and every quiet case of the task description rule. Each
// group holds both, so a quiet case always sits beside a case that proves the
// same check runs. The expected sentences are literal, because people and
// other programs read exactly these.
func TestTaskDescriptionWarnings(t *testing.T) {
	const (
		words201 = "The task description has 201 words. The limit is 200."
		long26   = "1 sentence is longer than 25 words. The longest has 26."
		detail   = "The task description holds implementation detail, such as a file path, a route list or a code value. Move it to the execution plan."
	)
	short := func(sentences int) string { return strings.Repeat("Plain words stay readable here. ", sentences) }
	run := func(words int) string { return strings.TrimSpace(strings.Repeat("word ", words)) }
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"words/empty description", "", nil},
		{"words/200", short(40), nil},
		{"words/201", short(40) + "Extra.", []string{words201}},
		{"words/201 with a named code block", short(39) + "\n\n```text\n" + short(1) + "\n```\n", []string{words201}},
		{"words/200 with a code block", short(39) + "\n\n```\n" + short(1) + "\n```\n", nil},
		{"words/201 with a table", short(39) + "\n\n| Name | Use |\n| --- | --- |\n| One | two three |\n| End |\n", []string{words201}},
		{"words/201 with a links line", short(39) + "Ends here.\n\nLinks: `req-demo` REQ-1, AC-1.2\n", []string{words201}},
		{"words/200 with a links line", short(39) + "Ends.\n\nLinks: `req-demo` REQ-1, AC-1.2\n", nil},

		{"tokens/bare numbers and marks are not words", short(40) + "\n\n- 42 * 7 (3) 1.5\n", nil},
		{"tokens/a letter makes a word", short(40) + "\n\n- 42 * 7 (3) 1.5x\n", []string{words201}},
		{"tokens/letters outside English count", short(40) + "é.", []string{words201}},
		{"tokens/one run holds one word", short(39) + "Plain well-known, re/use don't stop.", nil},

		{"sentences/25", run(25) + ".", nil},
		{"sentences/26", run(26) + ".", []string{long26}},
		{"sentences/26 with no final mark", run(26), []string{long26}},
		{"sentences/question and exclamation marks end one", run(20) + "? " + run(20) + "! " + run(20) + ".", nil},
		{"sentences/a mark inside a token ends none", run(13) + " v1.2 " + run(12) + ".", []string{long26}},
		{"sentences/two long ones name the longest", run(26) + ". " + run(31) + ". " + run(3) + ".", []string{"2 sentences are longer than 25 words. The longest has 31."}},
		{"sentences/code block", "```text\n" + run(30) + "\n```\n\nPlain end.", nil},
		{"sentences/code block on a list item line", "- ~~~text\n  ```\n  " + run(30) + "\n  ~~~\n\nPlain end.", nil},
		{"sentences/prose after a code block", "```text\n" + run(30) + "\n```\n\n" + run(26), []string{long26}},
		{"sentences/table row", "| Name | Use |\n| --- | --- |\n| " + run(30) + " | end |", nil},
		{"sentences/prose after a table", "| Name | Use |\n| --- | --- |\n| One | end |\n\n" + run(26), []string{long26}},
		{"sentences/links line", "Links: " + run(30), nil},
		{"sentences/prose around a links line", run(20) + "\nLinks: " + run(30) + "\n" + run(20), nil},
		{"sentences/prose after a links line", "Links: " + run(30) + "\n\n" + run(26), []string{long26}},

		{"wrap/26 across a line break", run(13) + "\n" + run(13), []string{long26}},
		{"wrap/26 across a Windows line break", run(13) + "\r\n" + run(13), []string{long26}},
		{"wrap/25 across a line break", run(12) + "\n" + run(13), nil},
		{"wrap/blank line", run(13) + "\n\n" + run(13), nil},
		{"wrap/heading", "## " + run(13) + "\n" + run(13), nil},
		{"wrap/list items", "- " + run(13) + "\n- " + run(13) + "\n1. " + run(13), nil},
		{"wrap/thematic break", run(13) + "\n***\n" + run(13), nil},

		{"anchors/path and line", "See src/app.ts:42 first.", []string{detail}},
		{"anchors/bare file and line", "See AGENTS.md:78 first.", []string{detail}},
		{"anchors/bare file and hash line", "See app.go#L7 first.", []string{detail}},
		{"anchors/hash line in a link", "See https://demo.test/blob/app.go#L7 first.", []string{detail}},
		{"anchors/bare file", "People read AGENTS.md and app.go first.", nil},
		{"anchors/other ending", "People open notes.txt:42 first.", nil},
		{"anchors/host with a port", "Open https://demo.test:8080 or https://demo.sh:8080 first.", nil},

		{"paths/source file", "The page is src/app.ts today.", []string{detail}},
		{"paths/document", "The guide is `docs/tasks.md` today.", []string{detail}},
		{"paths/folder in parentheses", "The page is src/(app)/page.tsx today.", []string{detail}},
		{"paths/folder in brackets", "The page is src/[id]/page.tsx today.", []string{detail}},
		{"paths/home folder", "The tool is ~/x.go today.", []string{detail}},
		{"paths/inside a code block", "```text\nsrc/app.ts\n```", []string{detail}},
		{"paths/beside a link", "See https://demo.test/start and src/app.ts first.", []string{detail}},
		{"paths/inside a link", "See https://demo.test/src/app.ts first.", nil},
		{"paths/inside a Markdown link", "See [the page](https://demo.test/src/app.ts) first.", nil},
		{"paths/folder and other endings", "Look in web/images or web/logo.png and choose yes/no.", nil},

		{"prose/version", "Version 1.2.3", nil},
		{"prose/clock time", "Meet at 10:30.", nil},
		{"prose/product word", "Show `Conveyor` here.", nil},
		{"prose/plain change", "Change the label.", nil},
		{"prose/number in a sentence", "The retry limit is 5 attempts.", nil},
		{"prose/the same time after a file name", "Meet at app.go:30.", []string{detail}},

		{"edits/file", "Edit main.go to add the note.", []string{detail}},
		{"edits/function", "Update parse() to add the note.", []string{detail}},
		{"edits/function in a code block", "~~~\nUpdate parse() first.\n~~~", []string{detail}},
		{"edits/function named without an edit", "The check runs in parse() today.", nil},

		{"routes/one in prose", "People use GET /orders.", nil},
		{"routes/one on its own line", "- GET /orders", nil},
		{"routes/two", "- GET /orders\n- POST /orders", []string{detail}},
		{"routes/two in a code block", "```\nGET /orders\nPOST /orders\n```", []string{detail}},
		{"routes/one rpc", "rpc GetOrder(Request)", nil},
		{"routes/two rpcs", "rpc GetOrder(Request)\nrpc PutOrder(Request)", []string{detail}},

		{"schema/statement", "CREATE TABLE orders", []string{detail}},
		{"schema/column table", "| Column | Type |\n| --- | --- |\n| id | text |", []string{detail}},
		{"schema/ordinary table", "| Name | Use |\n| --- | --- |\n| id | text |", nil},

		{"constants/upper case name", "MAX_ROWS = 50", []string{detail}},
		{"constants/const", "const rows = 2", []string{detail}},
		{"constants/threshold", "threshold: 8", []string{detail}},
		{"constants/in a code block", "```yaml\nretry_limit: 8\n```", []string{detail}},
		{"constants/no value", "The threshold stays the same.", nil},

		{"checklists/one item", "- [ ] Check the page.", nil},
		{"checklists/two items", "- [ ] Check the page.\n- [x] Check the list.", []string{detail}},
		{"checklists/plain list", "- Check the page.\n- Check the list.", nil},
		{"checklists/linked list", "- [x](https://demo.test/a)\n- [x](https://demo.test/b)", nil},

		{"links/IDs", "Links: `req-demo` REQ-1, AC-1.2, DEC-42", nil},
		{"links/path and line", "Links: docs/tasks.md and src/app.ts:42", nil},
		{"links/bold list item", "- **Links:** docs/tasks.md", nil},
		{"links/inside a code block", "```\nLinks: docs/tasks.md\n```", nil},
		{"links/the same path on another line", "Links: `req-demo` REQ-1\nSee docs/tasks.md first.", []string{detail}},

		{"mixed/all three in order", short(38) + run(26) + ". src/app.ts:42 GET /a\nMAX_ROWS = 50\nCREATE TABLE a\n", []string{
			"The task description has 223 words. The limit is 200.",
			long26,
			detail,
		}},
		{"mixed/many kinds of detail give one sentence", "src/app.ts:42\nMAX_ROWS = 50\nCREATE TABLE a\n- [ ] One.\n- [ ] Two.", []string{detail}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TaskDescriptionWarnings(tc.body); !slices.Equal(got, tc.want) {
				t.Errorf("warnings for %q:\n got %q\nwant %q", tc.body, got, tc.want)
			}
		})
	}

	// Each source file ending works for both rules, and an ending that only
	// starts like one does not.
	t.Run("endings", func(t *testing.T) {
		for _, ending := range []string{"go", "ts", "tsx", "js", "jsx", "py", "sql", "yaml", "yml", "json", "md", "css", "html", "sh"} {
			for _, body := range []string{"See app." + ending + ":42 first.", "See src/app." + ending + " first."} {
				if got := TaskDescriptionWarnings(body); !slices.Equal(got, []string{detail}) {
					t.Errorf("warnings for %q = %q", body, got)
				}
			}
			for _, body := range []string{"See app." + ending + " first.", "See src/app." + ending + "z first."} {
				if got := TaskDescriptionWarnings(body); got != nil {
					t.Errorf("warnings for %q = %q, want none", body, got)
				}
			}
		}
	})
}
