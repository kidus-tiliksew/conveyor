package main

// Non-blocking short-document warnings for `conveyor plan check` and
// `conveyor plan push`. Every diagnostic here is emitted via c.warn so it
// never fails the check or blocks push.

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const (
	planRuleShortDocs = "short-docs"

	shortDocRequirementBulletLimit = 10
	shortDocTaskWordLimit          = 400
	shortDocKitManifestRelPath     = ".conveyor/kits/manifest.yaml"
)

var (
	shortDocFenceOpenPattern   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	shortDocHeadingPattern     = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*?)[ \t]*$`)
	shortDocClosingHashPattern = regexp.MustCompile(`(?:^|[ \t]+)#+[ \t]*$`)
	shortDocBulletPattern      = regexp.MustCompile(`^\s*[-*+]\s+\S`)
	shortDocNumberedPattern    = regexp.MustCompile(`^\s*[0-9]{1,9}[.)]\s+\S`)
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
	shortDocCitationPattern    = regexp.MustCompile(`\b(?:REQ-[1-9][0-9]*|AC-[1-9][0-9]*\.[1-9][0-9]*|DEC-[1-9][0-9]*)\b`)
	shortDocLinksPrefixPattern = regexp.MustCompile(`(?i)^(?:[-*+]\s+)?(?:\*\*)?links:(?:\*\*)?(?:\s|$)`)

	// A code block can open on a list item line, after the item's marker.
	shortDocListItemPrefixPattern = regexp.MustCompile(`^ *(?:[-*+]|[0-9]{1,9}[.)]) {1,4}`)
	// A line of "=" or "-" makes the line above it a heading.
	shortDocSetextUnderlinePattern = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
)

// shortDocNonFencedLines returns lines outside fenced code blocks, preserving
// original order, with one empty line in place of each block so that the lines
// around it do not become neighbours. A fence opens with 3+ backticks or tildes,
// on its own line or after a list item marker, and closes with a matching marker
// of at least the same length, indented at most three spaces past the list
// item's content.
func shortDocNonFencedLines(text string) []string {
	var out []string
	var marker string
	var contentIndent int
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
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

func shortDocWordCount(lines []string) int {
	count := 0
	for _, line := range lines {
		for _, tok := range strings.Fields(line) {
			for _, r := range tok {
				if unicode.IsLetter(r) {
					count++
					break
				}
			}
		}
	}
	return count
}

func shortDocHeadingText(raw string) string {
	return strings.TrimSpace(shortDocClosingHashPattern.ReplaceAllString(strings.TrimRight(raw, " \t"), ""))
}

// shortDocCanBeUnderlined reports whether an underline below line makes it a
// heading: it holds text, is indented at most three spaces, and is not a list
// item. A "---" under a blank line or a list item stays a thematic break.
func shortDocCanBeUnderlined(line string) bool {
	return strings.TrimSpace(line) != "" &&
		len(line)-len(strings.TrimLeft(line, " ")) <= 3 &&
		!shortDocBulletPattern.MatchString(line) &&
		!shortDocNumberedPattern.MatchString(line)
}

// checkShortDocRequirement warns on uncovered bullet ceilings and excluded
// detail in a requirement draft.
func (c *planChecker) checkShortDocRequirement(item PlanItem, markdown string) {
	lines := shortDocNonFencedLines(markdown)
	bullets := 0
	for _, line := range lines {
		if shortDocBulletPattern.MatchString(line) {
			bullets++
		}
	}
	if bullets > shortDocRequirementBulletLimit {
		c.warn(item.ID, planRuleShortDocs, "requirement prose has %d bullet items; the limit is %d", bullets, shortDocRequirementBulletLimit)
	}
	c.checkShortDocExcludedDetail(item.ID, lines)
}

// checkShortDocSystemDesign warns on stray inline REQ/AC/DEC citations outside
// Links: and on excluded detail in a System Design draft.
func (c *planChecker) checkShortDocSystemDesign(item PlanItem, content string) {
	lines := shortDocNonFencedLines(content)
	c.checkShortDocStrayCitations(item.ID, lines)
	c.checkShortDocExcludedDetail(item.ID, lines)
}

// checkShortDocDecision warns on bullet/list ceilings not already covered by
// core.DocumentSizeWarnings (which only counts numbered items in statement) and
// on excluded detail. Required REQ/AC citations in statement/context (AC-1.5)
// are never flagged as stray citations.
func (c *planChecker) checkShortDocDecision(item PlanItem) {
	stmtLines := shortDocNonFencedLines(item.Decision.Statement)
	bullets, numbered := 0, 0
	for _, line := range stmtLines {
		switch {
		case shortDocBulletPattern.MatchString(line):
			bullets++
		case shortDocNumberedPattern.MatchString(line):
			numbered++
		}
	}
	if bullets > 0 && bullets+numbered > core.DecisionRuleLimit {
		c.warn(item.ID, planRuleShortDocs, "decision statement has %d list items (%d bullet, %d numbered); the rule limit is %d", bullets+numbered, bullets, numbered, core.DecisionRuleLimit)
	}
	var allLines []string
	allLines = append(allLines, stmtLines...)
	allLines = append(allLines, shortDocNonFencedLines(item.Decision.Context)...)
	allLines = append(allLines, shortDocNonFencedLines(item.Decision.AlternativesRejected)...)
	c.checkShortDocExcludedDetail(item.ID, allLines)
}

// checkShortDocTask warns when a task description exceeds shortDocTaskWordLimit
// words outside fenced code blocks.
func (c *planChecker) checkShortDocTask(item PlanItem) {
	words := shortDocWordCount(shortDocNonFencedLines(item.Content))
	if words > shortDocTaskWordLimit {
		c.warn(item.ID, planRuleShortDocs, "task description has %d words; the limit is %d", words, shortDocTaskWordLimit)
	}
}

// checkShortDocExcludedDetail scans non-fenced lines for API lists, table or
// column schemas, code-level constants/thresholds, and imperative code-edit
// implementation steps.
func (c *planChecker) checkShortDocExcludedDetail(itemID string, lines []string) {
	httpRoutes, rpcMethods := 0, 0
	hasSQLDDL, hasSchemaTable := false, false
	hasConst, hasImplStep := false, false
	for i, line := range lines {
		if shortDocHTTPRoutePattern.MatchString(line) {
			httpRoutes++
		}
		if shortDocRPCPattern.MatchString(line) {
			rpcMethods++
		}
		if shortDocSQLDDLPattern.MatchString(line) {
			hasSQLDDL = true
		}
		if i+1 < len(lines) && strings.Contains(line, "|") && shortDocTableDelimPattern.MatchString(lines[i+1]) {
			lower := strings.ToLower(line)
			if strings.Contains(lower, "column") && strings.Contains(lower, "type") {
				hasSchemaTable = true
			}
		}
		if shortDocConstAssignPattern.MatchString(line) || shortDocLimitAssignPattern.MatchString(line) {
			hasConst = true
		}
		if shortDocImplStepPattern.MatchString(line) || shortDocFuncEditPattern.MatchString(line) {
			hasImplStep = true
		}
	}
	if httpRoutes >= 2 || rpcMethods >= 2 {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: API endpoint or RPC list belongs in code/contracts rather than short docs")
	}
	if hasSQLDDL || hasSchemaTable {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: table or column schema belongs in migrations/code rather than short docs")
	}
	if hasConst {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: code-level constant or threshold assignment belongs in code rather than short docs")
	}
	if hasImplStep {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: implementation step citing source files or functions belongs in task plans rather than short docs")
	}
}

// checkShortDocStrayCitations warns when a System Design draft cites REQ-n,
// AC-n.m, or DEC-n tokens outside a Links: line or Links section.
func (c *planChecker) checkShortDocStrayCitations(itemID string, lines []string) {
	linksSectionLevel := 0
	seen := map[string]bool{}
	var stray []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		level, heading := 0, ""
		if m := shortDocHeadingPattern.FindStringSubmatch(line); m != nil {
			level, heading = len(m[1]), shortDocHeadingText(m[2])
		} else if i+1 < len(lines) && shortDocCanBeUnderlined(line) {
			if u := shortDocSetextUnderlinePattern.FindStringSubmatch(lines[i+1]); u != nil {
				level, heading = 2, strings.TrimSpace(line)
				if u[1][0] == '=' {
					level = 1
				}
				i++ // the underline holds no text of its own
			}
		}
		if level > 0 {
			if linksSectionLevel > 0 && level <= linksSectionLevel {
				linksSectionLevel = 0
			}
			if strings.EqualFold(heading, "Links") {
				linksSectionLevel = level
			}
		}
		if linksSectionLevel > 0 {
			continue
		}
		if shortDocLinksPrefixPattern.MatchString(strings.TrimSpace(line)) {
			continue
		}
		for _, tok := range shortDocCitationPattern.FindAllString(line, -1) {
			if !seen[tok] {
				seen[tok] = true
				stray = append(stray, tok)
			}
		}
	}
	if len(stray) > 0 {
		sort.Strings(stray)
		c.warn(itemID, planRuleShortDocs, "inline citation(s) outside Links: %s", strings.Join(stray, ", "))
	}
}

// checkShortDocKitPins checks local .conveyor/kits/manifest.yaml (when inside a
// git repository) and warns if any requirement item in the draft drops a
// kit-pinned acceptance criterion ID. Missing manifests are skipped silently;
// unreadable or malformed manifests produce a single non-blocking warning.
func (c *planChecker) checkShortDocKitPins(git planGitContext) {
	if !git.inside || git.toplevel == "" {
		return
	}
	manifestPath := filepath.Join(git.toplevel, filepath.FromSlash(shortDocKitManifestRelPath))
	f, err := os.Open(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		c.warn(planDraftItemID, planRuleShortDocs, "cannot read %s to check kit-pinned ACs: %v", shortDocKitManifestRelPath, err)
		return
	}
	defer f.Close()
	manifest, err := verification.Parse(f, nil)
	if err != nil {
		c.warn(planDraftItemID, planRuleShortDocs, "cannot parse %s to check kit-pinned ACs: %v", shortDocKitManifestRelPath, err)
		return
	}
	if manifest == nil {
		return
	}
	// Map document_id -> ac_id -> sorted kit IDs.
	pins := map[string]map[string]map[string]bool{}
	for _, kit := range manifest.Kits {
		for _, ex := range kit.Exercises {
			for _, sup := range ex.Supports {
				if sup.DocumentID == "" || sup.AcceptanceCriterionID == "" {
					continue
				}
				if pins[sup.DocumentID] == nil {
					pins[sup.DocumentID] = map[string]map[string]bool{}
				}
				if pins[sup.DocumentID][sup.AcceptanceCriterionID] == nil {
					pins[sup.DocumentID][sup.AcceptanceCriterionID] = map[string]bool{}
				}
				pins[sup.DocumentID][sup.AcceptanceCriterionID][kit.ID] = true
			}
		}
	}
	if len(pins) == 0 {
		return
	}
	for _, item := range c.draft.Items {
		if item.Invalid != nil || item.Kind != PlanKindRequirement {
			continue
		}
		pinnedACs := pins[item.ID]
		if len(pinnedACs) == 0 {
			continue
		}
		doc, err := planRequirementContent(item.Content)
		if err != nil {
			continue
		}
		present := map[string]bool{}
		for _, stmt := range doc.Statements {
			for _, ac := range stmt.AcceptanceCriteria {
				present[ac.ID] = true
			}
		}
		var missing []string
		for acID := range pinnedACs {
			if !present[acID] {
				missing = append(missing, acID)
			}
		}
		sort.Strings(missing)
		for _, acID := range missing {
			var kits []string
			for kitID := range pinnedACs[acID] {
				kits = append(kits, kitID)
			}
			sort.Strings(kits)
			c.warn(item.ID, planRuleShortDocs, "drops kit-pinned acceptance criterion %s (pinned by kit: %s)", acID, strings.Join(kits, ", "))
		}
	}
}
