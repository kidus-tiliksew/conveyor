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

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const (
	planRuleShortDocs = "short-docs"

	shortDocRequirementBulletLimit = 10
	shortDocKitManifestRelPath     = ".conveyor/kits/manifest.yaml"
)

var (
	shortDocHeadingPattern     = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*?)[ \t]*$`)
	shortDocClosingHashPattern = regexp.MustCompile(`(?:^|[ \t]+)#+[ \t]*$`)
	shortDocBulletPattern      = regexp.MustCompile(`^\s*[-*+]\s+\S`)
	shortDocNumberedPattern    = regexp.MustCompile(`^\s*[0-9]{1,9}[.)]\s+\S`)
	shortDocCitationPattern    = regexp.MustCompile(`\b(?:REQ-[1-9][0-9]*|AC-[1-9][0-9]*\.[1-9][0-9]*|DEC-[1-9][0-9]*)\b`)
	// A line of "=" or "-" makes the line above it a heading.
	shortDocSetextUnderlinePattern = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
)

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
	lines := core.ShortDocLines(markdown)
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
	lines := core.ShortDocLines(content)
	c.checkShortDocStrayCitations(item.ID, lines)
	c.checkShortDocExcludedDetail(item.ID, lines)
}

// checkShortDocDecision warns on bullet/list ceilings not already covered by
// core.DocumentSizeWarnings (which only counts numbered items in statement) and
// on excluded detail. Required REQ/AC citations in statement/context (AC-1.5)
// are never flagged as stray citations.
func (c *planChecker) checkShortDocDecision(item PlanItem) {
	stmtLines := core.ShortDocLines(item.Decision.Statement)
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
	allLines = append(allLines, core.ShortDocLines(item.Decision.Context)...)
	allLines = append(allLines, core.ShortDocLines(item.Decision.AlternativesRejected)...)
	c.checkShortDocExcludedDetail(item.ID, allLines)
}

// checkShortDocTask shows the shared task description advice, the same
// sentences the server returns when the task is filed.
func (c *planChecker) checkShortDocTask(item PlanItem) {
	for _, sentence := range core.TaskDescriptionWarnings(item.Content) {
		c.warn(item.ID, planRuleShortDocs, "%s", sentence)
	}
}

// checkShortDocExcludedDetail scans non-fenced lines for API lists, table or
// column schemas, code-level constants/thresholds, and imperative code-edit
// implementation steps.
func (c *planChecker) checkShortDocExcludedDetail(itemID string, lines []string) {
	detail := core.FindShortDocDetail(lines)
	if detail.APIList {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: API endpoint or RPC list belongs in code/contracts rather than short docs")
	}
	if detail.Schema {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: table or column schema belongs in migrations/code rather than short docs")
	}
	if detail.Constant {
		c.warn(itemID, planRuleShortDocs, "possible excluded detail: code-level constant or threshold assignment belongs in code rather than short docs")
	}
	if detail.EditStep {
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
		if core.IsShortDocLinksLine(line) {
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
