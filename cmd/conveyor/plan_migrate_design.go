package main

// The retirement checklist of one System Design. It is a local reference for a
// person. The command checks each destination and never archives the design.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const planChecklistHeader = `# Retirement checklist, written by conveyor plan migrate design.
# It is a reference for you and has no authority. The design stays active until
# you archive it in the dashboard.
# 1. Give each row one outcome, or one outcome for each part of a compound rule.
#    An outcome is one of:
#      - {to: requirement, id: req-example, criterion: AC-1.1}
#      - {to: decision, id: DEC-1}
#      - {to: code, path: internal/example, test: TestExample, evidence: "a CI run", task: 260101-abc123}
#      - {to: retired, reason: "why nobody needs the rule"}
#    "task" is optional. Name the part in "part" when a row has several outcomes.
# 2. Read the design once more, then set coverage_reviewed to true.
# 3. Run the command again. It checks each destination and updates this file.
# Use "note" for remarks. The command keeps no comments when it updates the file.
`

// Values of planRetirementOutcome.To.
const (
	planRetireRequirement = "requirement"
	planRetireDecision    = "decision"
	planRetireCode        = "code"
	planRetireRetired     = "retired"
)

// planChecklist is <dir>/<id>.checklist.yaml.
type planChecklist struct {
	Workspace        string `yaml:"workspace"`
	Design           string `yaml:"design"`
	BaseVersion      int    `yaml:"base_version"`
	BaseDigest       string `yaml:"base_sha256"`
	CoverageReviewed bool   `yaml:"coverage_reviewed"`
	// Unfinished counts the open points of the last run. Zero means that the
	// checklist is ready for a person.
	Unfinished int `yaml:"unfinished"`
	// DecisionLinks says if the last run could check the cited decisions, so an
	// unread list never looks like an empty one.
	DecisionLinks     string             `yaml:"decision_links"`
	UnlinkedDecisions []string           `yaml:"unlinked_decisions,flow"`
	Rows              []planChecklistRow `yaml:"rows"`
	// Earlier keeps completed rows whose text is no longer in the design.
	Earlier []planChecklistRow `yaml:"earlier_rows,omitempty"`
}

type planChecklistRow struct {
	// Key names the design, its version, and the place in the text.
	Key      string                  `yaml:"key"`
	Section  string                  `yaml:"section"`
	Text     string                  `yaml:"text"`
	Outcomes []planRetirementOutcome `yaml:"outcomes"`
	Note     string                  `yaml:"note,omitempty"`
}

// planRetirementOutcome is where one rule, or one part of it, goes.
type planRetirementOutcome struct {
	Part      string `yaml:"part,omitempty"`
	To        string `yaml:"to"`
	ID        string `yaml:"id,omitempty"`
	Criterion string `yaml:"criterion,omitempty"`
	Path      string `yaml:"path,omitempty"`
	Test      string `yaml:"test,omitempty"`
	Evidence  string `yaml:"evidence,omitempty"`
	Task      string `yaml:"task,omitempty"`
	Reason    string `yaml:"reason,omitempty"`
}

func runPlanMigrateDesign(ctx context.Context, api *planAPI, id, dir string, out io.Writer) error {
	root, err := planMigrationDir(ctx, id, dir)
	if err != nil {
		return err
	}
	path := filepath.Join(root, id+".checklist.yaml")
	var list planChecklist
	exists, err := readPlanMigrationFile(path, &list)
	if err != nil {
		return fmt.Errorf("plan migrate: %w", err)
	}
	design, version, err := readPlanRetirementSource(ctx, api, id)
	if err != nil {
		return fmt.Errorf("plan migrate: %w; nothing written", err)
	}
	workspace := cmp.Or(design.Workspace, api.workspace)
	if exists && (list.Design != id || list.Workspace != workspace) {
		return fmt.Errorf("plan migrate: %s is for design %s of workspace %q, not %s of %q; use another directory", path, list.Design, list.Workspace, id, workspace)
	}
	content := core.NormalizeSystemDesignContent(version.Content)
	next := list
	next.Workspace, next.Design = workspace, id
	var notes []string
	if digest := planTextDigest(content); !exists || list.BaseVersion != version.Version || list.BaseDigest != digest {
		if exists {
			next.CoverageReviewed = false
			notes = append(notes, fmt.Sprintf("the design changed from v%d to v%d; rows with the same text keep their outcomes, and you must review the coverage again", list.BaseVersion, version.Version))
		}
		next.BaseVersion, next.BaseDigest = version.Version, digest
		next.Rows, next.Earlier = mergePlanChecklistRows(list, planChecklistRows(id, version.Version, content))
	} else if !slices.EqualFunc(next.Rows, planChecklistRows(id, version.Version, content), func(held, live planChecklistRow) bool {
		return held.Key == live.Key && held.Text == live.Text
	}) {
		// A row that somebody removed or reworded would hide a rule.
		next.CoverageReviewed = false
		next.Rows, next.Earlier = mergePlanChecklistRows(list, planChecklistRows(id, version.Version, content))
		notes = append(notes, "the rows differed from the design, so they were restored; you must review the coverage again")
	}
	open := next.openPoints(ctx, api)
	next.Unfinished = len(open)
	next.DecisionLinks, next.UnlinkedDecisions = "checked", nil
	decisions, decisionErr := api.decisions(ctx)
	if decisionErr != nil {
		next.DecisionLinks = "unavailable"
	} else {
		next.UnlinkedDecisions = core.UnlinkedDecisionIDs(core.DecisionTokens(content), decisions)
	}
	if !exists || !reflect.DeepEqual(next, list) {
		data, err := encodePlanMigrationFile(planChecklistHeader, next)
		if err != nil {
			return err
		}
		if err := replacePlanFile(path, data); err != nil {
			return fmt.Errorf("plan migrate: %w", err)
		}
	}
	lines := append(notes, fmt.Sprintf("%s: %d row(s) from v%d of %s", path, len(next.Rows), next.BaseVersion, id))
	for _, point := range open {
		lines = append(lines, "to do: "+point)
	}
	switch {
	case decisionErr != nil:
		lines = append(lines, fmt.Sprintf("warning: the decisions could not be read, so the list of decisions without a link is unknown: %v", decisionErr))
	case len(next.UnlinkedDecisions) > 0:
		lines = append(lines, fmt.Sprintf("warning: the design cites active decisions that name no requirement and no code path: %s. This does not block retirement.", strings.Join(next.UnlinkedDecisions, ", ")))
	default:
		lines = append(lines, "each active decision that the design cites names a requirement or a code path")
	}
	if len(open) > 0 {
		lines = append(lines, fmt.Sprintf("The checklist is unfinished: %d point(s) are open. The design stays active.", len(open)))
	} else {
		lines = append(lines, "The checklist is complete. A person can now archive the design in the dashboard:", api.base+"/system-design?document="+planEscape(id))
	}
	_, err = fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}

func readPlanRetirementSource(ctx context.Context, api *planAPI, id string) (core.SystemDesign, core.SystemDesignVersion, error) {
	design, found, err := api.systemDesign(ctx, id)
	switch {
	case err != nil:
		return design, core.SystemDesignVersion{}, fmt.Errorf("read System Design %s: %w", id, err)
	case !found:
		return design, core.SystemDesignVersion{}, fmt.Errorf("the server does not hold System Design %s", id)
	case design.Archived:
		return design, core.SystemDesignVersion{}, fmt.Errorf("System Design %s is archived already", id)
	case design.CurrentVersion == 0:
		return design, core.SystemDesignVersion{}, fmt.Errorf("System Design %s has no confirmed version", id)
	}
	versions, err := api.systemDesignVersions(ctx, id)
	if err != nil {
		return design, core.SystemDesignVersion{}, fmt.Errorf("read System Design %s versions: %w", id, err)
	}
	for _, version := range versions {
		if version.Version == design.CurrentVersion && version.Confirmed {
			return design, version, nil
		}
	}
	return design, core.SystemDesignVersion{}, fmt.Errorf("the server lists no confirmed version v%d of System Design %s", design.CurrentVersion, id)
}

var (
	planChecklistItemPattern  = regexp.MustCompile(`^( *)(?:[-*+]|[0-9]{1,9}[.)])[ \t]+\S`)
	planChecklistFencePattern = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
)

// planChecklistRows splits the text into list items, paragraphs, and fenced
// blocks. Everything but a heading gets a row, because rules also stand in prose.
func planChecklistRows(id string, version int, content string) []planChecklistRow {
	var rows []planChecklistRow
	var block []string
	section, number, fence := "", 0, ""
	numbers := map[string]int{}
	flush := func() {
		text := strings.TrimSpace(strings.Join(block, "\n"))
		block = nil
		if text == "" {
			return
		}
		number++
		rows = append(rows, planChecklistRow{Key: fmt.Sprintf("%s v%d %s #%d", id, version, cmp.Or(section, "(top)"), number), Section: section, Text: text})
	}
	for _, line := range strings.Split(content, "\n") {
		if fence != "" {
			block = append(block, line)
			// A marker with more than three spaces before it is text of the block.
			if match := planChecklistFencePattern.FindStringSubmatch(line); match != nil && strings.HasPrefix(match[1], fence) && strings.Trim(strings.TrimSpace(line), fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if match := planChecklistFencePattern.FindStringSubmatch(line); match != nil {
			flush()
			fence, block = match[1], []string{line}
			continue
		}
		if match := shortDocHeadingPattern.FindStringSubmatch(line); match != nil {
			flush()
			numbers[section] = number
			section = shortDocHeadingText(match[2])
			// Two sections can have one name, and each key must stay unique.
			number = numbers[section]
			continue
		}
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if planChecklistItemPattern.MatchString(line) {
			flush()
		}
		block = append(block, line)
	}
	flush()
	return rows
}

// mergePlanChecklistRows gives each current row the work of an earlier row with
// the same section and text. Work on other rows moves to the end of the file.
func mergePlanChecklistRows(list planChecklist, rows []planChecklistRow) (merged, earlier []planChecklistRow) {
	held := slices.Concat(list.Rows, list.Earlier)
	for _, row := range rows {
		if index := slices.IndexFunc(held, func(old planChecklistRow) bool { return old.Section == row.Section && old.Text == row.Text }); index >= 0 {
			row.Outcomes, row.Note = held[index].Outcomes, held[index].Note
			held = slices.Delete(held, index, index+1)
		}
		merged = append(merged, row)
	}
	for _, row := range held {
		if len(row.Outcomes) > 0 || row.Note != "" {
			earlier = append(earlier, row)
		}
	}
	return merged, earlier
}

// openPoints lists what keeps the checklist unfinished.
func (l planChecklist) openPoints(ctx context.Context, api *planAPI) []string {
	var open []string
	for _, row := range l.Rows {
		if len(row.Outcomes) == 0 {
			open = append(open, row.Key+": has no outcome")
		}
		for index, outcome := range row.Outcomes {
			if problem := outcome.problem(ctx, api); problem != "" {
				open = append(open, fmt.Sprintf("%s: outcome %d: %s", row.Key, index+1, problem))
			}
			if len(row.Outcomes) > 1 && strings.TrimSpace(outcome.Part) == "" {
				open = append(open, fmt.Sprintf("%s: outcome %d: name the part of the rule in part", row.Key, index+1))
			}
		}
	}
	if !l.CoverageReviewed {
		open = append(open, "read the design against the rows, then set coverage_reviewed to true")
	}
	return open
}

// problem says why an outcome does not hold yet, or returns an empty string. A
// failed read is a problem too, because nothing proves the destination then.
func (o planRetirementOutcome) problem(ctx context.Context, api *planAPI) string {
	blank := func(value string) bool { return strings.TrimSpace(value) == "" }
	switch o.To {
	case planRetireRequirement:
		if _, _, ok := core.AcceptanceCriterionNumber(o.Criterion); blank(o.ID) || !ok {
			return "a requirement needs id and one criterion, such as AC-1.1"
		}
		answer, found, err := api.resolveRequirementID(ctx, o.ID, o.Criterion)
		switch {
		case err != nil:
			return fmt.Sprintf("%s %s could not be read: %v", o.ID, o.Criterion, err)
		case !found:
			return fmt.Sprintf("no confirmed version of %s has %s", o.ID, o.Criterion)
		case !answer.ActiveAuthority || answer.Criterion == nil:
			return fmt.Sprintf("%s %s is not in effect", o.ID, o.Criterion)
		}
	case planRetireDecision:
		if !planDecisionIDPattern.MatchString(o.ID) {
			return "a decision needs id, such as DEC-1"
		}
		decision, found, err := api.decision(ctx, o.ID)
		switch {
		case err != nil:
			return fmt.Sprintf("%s could not be read: %v", o.ID, err)
		case !found:
			return fmt.Sprintf("the server does not hold %s", o.ID)
		case !decision.IsActive():
			return fmt.Sprintf("%s is %s, not in effect", o.ID, decision.Status)
		}
	case planRetireCode:
		if blank(o.Path) || blank(o.Test) || blank(o.Evidence) {
			return "code needs path, the name of a test in test, and the result that proves it in evidence"
		}
		if blank(o.Task) {
			return ""
		}
		task, found, err := api.task(ctx, strings.TrimSpace(o.Task))
		switch {
		case err != nil:
			return fmt.Sprintf("task %s could not be read: %v", o.Task, err)
		case !found:
			return fmt.Sprintf("the server does not hold task %s", o.Task)
		case task.State != core.TaskMerged:
			return fmt.Sprintf("task %s is %s, not merged", o.Task, task.State)
		}
	case planRetireRetired:
		if blank(o.Reason) {
			return "an intentional retirement needs a reason"
		}
	default:
		return fmt.Sprintf("to must be %s, %s, %s, or %s, not %q", planRetireRequirement, planRetireDecision, planRetireCode, planRetireRetired, o.To)
	}
	return ""
}

// resolveRequirementID reads what a statement or criterion ID names now. It
// also follows the replacements of a converted requirement.
func (a *planAPI) resolveRequirementID(ctx context.Context, id, localID string) (core.RequirementResolution, bool, error) {
	var answer core.RequirementResolution
	found, err := planFound(a.get(ctx, "/v1/requirements/"+planEscape(id)+"/resolve/"+planEscape(localID), &answer))
	return answer, found, err
}
