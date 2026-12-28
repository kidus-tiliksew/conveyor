package core

// The short-document reading that people's filing paths share: the lines a
// document check reads, the kinds of implementation detail it looks for, and
// the one advisory check of a task description. A warning only advises. No
// caller refuses, changes, or delays a task because of one.

import (
	"fmt"
	"regexp"
	"strings"
)

// TaskDescriptionWordLimit is the most words a task description holds before
// it gets a warning. A description at the limit gets none.
const TaskDescriptionWordLimit = 200

// TaskDescriptionSentenceWordLimit is the most words one sentence of a task
// description holds. It is stricter than the document guideline, because a
// person reads a description quickly and its detail belongs in the plan.
const TaskDescriptionSentenceWordLimit = 25

// The warning names no matched text, so a description that holds a secret or
// a long path never comes back in a reply.
const taskDescriptionDetailWarning = "The task description holds implementation detail, such as a file path, a route list or a code value. Move it to the execution plan."

var (
	shortDocFenceOpenPattern   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	shortDocHTTPRoutePattern   = regexp.MustCompile("^\\s*(?:(?:[-*+]|[0-9]{1,9}[.)])\\s+)?`?(?:GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS)\\s+/[A-Za-z0-9_./:{}-]+")
	shortDocRPCPattern         = regexp.MustCompile(`(?i)\brpc\s+[A-Za-z][A-Za-z0-9_]*\s*\(`)
	shortDocSQLDDLPattern      = regexp.MustCompile(`(?i)\b(?:CREATE\s+TABLE|ALTER\s+TABLE|DROP\s+TABLE|PRIMARY\s+KEY|FOREIGN\s+KEY)\b`)
	shortDocTableDelimPattern  = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*\|`)
	shortDocConstAssignPattern = regexp.MustCompile(`\b(?:[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\s*(?:=|:)\s*(?:"[^"]*"|'[^']*'|[-+]?[0-9][0-9A-Za-z._-]*)|const\s+[A-Za-z_][A-Za-z0-9_]*\s*=\s*(?:"[^"]*"|[-+]?[0-9]))`)
	// A name that holds "limit" or "threshold" and is assigned a number, signed
	// or not, is a code value. Prose such as "the limit is 5" has no assignment,
	// so it passes.
	shortDocLimitAssignPattern = regexp.MustCompile("(?i)\\b[a-z0-9_]*(?:limit|threshold)[a-z0-9_]*`?\\s*(?::=|=|:)\\s*`?[-+]?[0-9]")
	shortDocImplStepPattern    = regexp.MustCompile(`(?i)\b(?:edit|modify|update|create|add|delete|remove|change|rename|refactor|wire)\b[^.\n]{0,60}(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+\.(?:go|ts|tsx|js|jsx|py|sql|ya?ml|json)\b|\b[A-Za-z0-9_-]+\.(?:go|ts|tsx|js|jsx|py|sql)\b|\bfunc\s+[A-Za-z_][A-Za-z0-9_]*\()`)
	// The call must directly follow the edit verb, so prose that only names a
	// function passes.
	shortDocFuncEditPattern    = regexp.MustCompile("(?i)\\b(?:edit|modify|update|create|add|delete|remove|change|rename|refactor|wire)\\s+(?:the\\s+)?`?[a-z_][a-z0-9_.]*\\([^)]*\\)")
	shortDocLinksPrefixPattern = regexp.MustCompile(`(?i)^(?:[-*+]\s+)?(?:\*\*)?links:(?:\*\*)?(?:\s|$)`)
	// A code block can open on a list item line, after the item's marker.
	shortDocListItemPrefixPattern = regexp.MustCompile(`^ *(?:[-*+]|[0-9]{1,9}[.)]) {1,4}`)

	// Only a known source file ending makes a colon and a number a line, so a
	// time, a version, or a port passes.
	taskFileLinePattern = regexp.MustCompile(`(?i)[a-z0-9_-]\.` + taskSourceEndings + `(?::[1-9][0-9]*|#L[1-9][0-9]*)\b`)
	// A folder name can end with a bracket or a tilde, as in src/[id]/page.tsx.
	taskSourcePathPattern = regexp.MustCompile(`(?i)[a-z0-9_.@~)\]}-]/[a-z0-9_@.-]*[a-z0-9_-]\.` + taskSourceEndings + `\b`)
	taskCheckboxPattern   = regexp.MustCompile(`^\s*(?:[-*+]|[0-9]{1,9}[.)])\s+\[[ xX]\](?:\s|$)`)
	// A host name can end like a source file and carry a port, so the line
	// pattern never reads the host.
	taskURLHostPattern = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/?#<>|"'` + "`" + `)\]]*`)
	taskURLPattern     = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>|"'` + "`" + `)\]]*`)
)

const taskSourceEndings = `(?:go|tsx?|jsx?|py|sql|ya?ml|json|md|css|html|sh)`

// TaskDescriptionWarnings checks one submitted task description and returns at
// most one sentence each for its words, its long sentences, and its
// implementation detail, in that order. It returns nil for a description that
// needs no advice.
func TaskDescriptionWarnings(body string) []string {
	var warnings []string
	if words := sizeWordCount(body); words > TaskDescriptionWordLimit {
		warnings = append(warnings, fmt.Sprintf("The task description has %d words. The limit is %d.", words, TaskDescriptionWordLimit))
	}
	measure := sizeMeasure{sentenceLimit: TaskDescriptionSentenceWordLimit}
	measure.markdown(strings.Join(withoutLinksLines(ShortDocLines(body)), "\n"), sizeDropFences)
	switch {
	case measure.longSentences == 1:
		warnings = append(warnings, fmt.Sprintf("1 sentence is longer than %d words. The longest has %d.", TaskDescriptionSentenceWordLimit, measure.longest))
	case measure.longSentences > 1:
		warnings = append(warnings, fmt.Sprintf("%d sentences are longer than %d words. The longest has %d.", measure.longSentences, TaskDescriptionSentenceWordLimit, measure.longest))
	}
	// Detail inside a code block is still detail, so this check reads every line.
	if taskDescriptionHoldsDetail(withoutLinksLines(splitDocLines(body))) {
		warnings = append(warnings, taskDescriptionDetailWarning)
	}
	return warnings
}

func taskDescriptionHoldsDetail(lines []string) bool {
	if FindShortDocDetail(lines) != (ShortDocDetail{}) {
		return true
	}
	checkboxes := 0
	for _, line := range lines {
		if taskFileLinePattern.MatchString(taskURLHostPattern.ReplaceAllString(line, " ")) ||
			taskSourcePathPattern.MatchString(taskURLPattern.ReplaceAllString(line, " ")) {
			return true
		}
		if taskCheckboxPattern.MatchString(line) {
			checkboxes++
		}
	}
	return checkboxes >= 2
}

// withoutLinksLines blanks each Links: line. The blank line stays, so the
// lines around it do not become neighbours.
func withoutLinksLines(lines []string) []string {
	kept := make([]string, len(lines))
	for index, line := range lines {
		if !IsShortDocLinksLine(line) {
			kept[index] = line
		}
	}
	return kept
}

// IsShortDocLinksLine reports whether line is a Links: line, the one place
// where a short document holds citations.
func IsShortDocLinksLine(line string) bool {
	return shortDocLinksPrefixPattern.MatchString(strings.TrimSpace(line))
}

func splitDocLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

// ShortDocLines returns the lines of text outside fenced code blocks, in
// their original order, with one empty line in place of each block so that
// the lines around it do not become neighbours. A fence opens with 3+
// backticks or tildes, on its own line or after a list item marker, and closes
// with a matching marker of at least the same length, indented at most three
// spaces past the list item's content.
func ShortDocLines(text string) []string {
	var out []string
	var marker string
	var contentIndent int
	for _, line := range splitDocLines(text) {
		if marker != "" {
			trimmed := strings.TrimLeft(line, " ")
			if len(line)-len(trimmed) <= contentIndent+3 && strings.HasPrefix(trimmed, marker) && strings.Trim(strings.TrimRight(trimmed, " \t"), marker[:1]) == "" {
				marker = ""
			}
			continue
		}
		prefix := shortDocListItemPrefixPattern.FindString(line)
		if m := shortDocFenceOpenPattern.FindStringSubmatch(line[len(prefix):]); m != nil && !(m[1][0] == '`' && strings.Contains(m[2], "`")) {
			marker, contentIndent = m[1], len(prefix)
			out = append(out, "")
			continue
		}
		out = append(out, line)
	}
	return out
}

// ShortDocDetail states which kinds of implementation detail some lines hold.
type ShortDocDetail struct {
	APIList  bool // two or more HTTP routes, or two or more RPC methods
	Schema   bool // SQL table statements, or a table of columns and types
	Constant bool // a code-level constant, limit, or threshold with a value
	EditStep bool // an instruction to edit a source file or a function
}

// FindShortDocDetail looks for implementation detail in lines. One route or
// one RPC method is prose; a list of them belongs in code.
func FindShortDocDetail(lines []string) ShortDocDetail {
	var detail ShortDocDetail
	httpRoutes, rpcMethods := 0, 0
	for i, line := range lines {
		if shortDocHTTPRoutePattern.MatchString(line) {
			httpRoutes++
		}
		if shortDocRPCPattern.MatchString(line) {
			rpcMethods++
		}
		if shortDocSQLDDLPattern.MatchString(line) {
			detail.Schema = true
		}
		if i+1 < len(lines) && strings.Contains(line, "|") && shortDocTableDelimPattern.MatchString(lines[i+1]) {
			lower := strings.ToLower(line)
			if strings.Contains(lower, "column") && strings.Contains(lower, "type") {
				detail.Schema = true
			}
		}
		if shortDocConstAssignPattern.MatchString(line) || shortDocLimitAssignPattern.MatchString(line) {
			detail.Constant = true
		}
		if shortDocImplStepPattern.MatchString(line) || shortDocFuncEditPattern.MatchString(line) {
			detail.EditStep = true
		}
	}
	detail.APIList = httpRoutes >= 2 || rpcMethods >= 2
	return detail
}
