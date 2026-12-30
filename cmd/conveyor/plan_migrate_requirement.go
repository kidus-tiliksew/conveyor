package main

// The conversion worksheet of one old requirement, and the offline step that
// turns a completed worksheet into planning drafts.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
)

const planWorksheetHeader = `# Conversion worksheet, written by conveyor plan migrate requirement.
# 1. Write one user story, one statement, and its criteria under each story.
# 2. Put each ID of the inventory under "replaces" exactly once: a REQ-n on a
#    story, an AC-n.m on a criterion. An inventory row with "place" needs your
#    own choice.
# 3. To split the requirement, add stories with a new id and a parent_id.
# 4. Run the command again with --prepare.
# Edit only the stories. The command keeps no comments when it updates the file.
`

// planWorksheet is <dir>/<id>.worksheet.yaml.
type planWorksheet struct {
	Workspace   string `yaml:"workspace"`
	Source      string `yaml:"source"`
	BaseVersion int    `yaml:"base_version"`
	BaseDigest  string `yaml:"base_sha256"`
	// Used and HighWaterMark let --prepare apply the numbering rules offline.
	// Used also has the numbers of drafts, which no replacement can name.
	HighWaterMark int                `yaml:"statement_high_water_mark"`
	Used          []string           `yaml:"used_ids,flow"`
	Inventory     []planInventoryRow `yaml:"inventory"`
	Stories       []planStory        `yaml:"stories"`
}

// planInventoryRow is one old statement or criterion.
type planInventoryRow struct {
	ID string `yaml:"id"`
	// Versions are the confirmed versions that have the ID, and Text is from
	// the last of them.
	Versions []int  `yaml:"versions,flow"`
	Text     string `yaml:"text"`
	// Place says why the row needs a person's choice.
	Place string `yaml:"place,omitempty"`
}

// planStory is one destination requirement. The first keeps the old document ID.
type planStory struct {
	ID          string                    `yaml:"id"`
	ParentID    string                    `yaml:"parent_id,omitempty"`
	Title       string                    `yaml:"title"`
	Prose       string                    `yaml:"prose"`
	StatementID string                    `yaml:"statement_id"`
	UserStory   core.RequirementUserStory `yaml:"user_story"`
	Statement   string                    `yaml:"statement"`
	Replaces    []string                  `yaml:"replaces,flow"`
	Criteria    []planStoryCriterion      `yaml:"criteria"`
}

type planStoryCriterion struct {
	ID        string   `yaml:"id"`
	Statement string   `yaml:"statement"`
	Replaces  []string `yaml:"replaces,flow"`
}

func planWorksheetPath(root, id string) string { return filepath.Join(root, id+".worksheet.yaml") }
func planWorksheetBase(root, id string) string {
	return filepath.Join(root, id+".worksheet"+planBaseSuffix)
}

func runPlanMigrateRequirement(ctx context.Context, api *planAPI, id, dir string, out io.Writer) error {
	root, err := planMigrationDir(ctx, id, dir)
	if err != nil {
		return err
	}
	path := planWorksheetPath(root, id)
	var sheet planWorksheet
	exists, err := readPlanMigrationFile(path, &sheet)
	if err != nil {
		return fmt.Errorf("plan migrate: %w", err)
	}
	source, err := readPlanConversionSource(ctx, api, id)
	if err != nil {
		return fmt.Errorf("plan migrate: %w", err)
	}
	switch {
	case source.problem != "":
		return fmt.Errorf("plan migrate: %s; nothing written", source.problem)
	case exists && (sheet.Source != id || sheet.Workspace != source.workspace):
		return fmt.Errorf("plan migrate: %s is for requirement %s of workspace %q, not %s of %q; use another directory", path, sheet.Source, sheet.Workspace, id, source.workspace)
	case source.converted:
		_, err := fmt.Fprintf(out, "%s: v%d already has the story format; nothing to convert and nothing written\n", id, source.current.Version)
		return err
	}
	if exists && sheet.BaseVersion != source.current.Version {
		// The planner says that the changes were read by setting the new version,
		// so an old placement never passes for a new text unnoticed.
		for _, line := range planInventoryChanges(sheet.Inventory, source.inventory) {
			if _, err := fmt.Fprintln(out, line); err != nil {
				return err
			}
		}
		return fmt.Errorf("plan migrate: the worksheet is from v%d of %s and the current confirmed version is v%d; your worksheet is unchanged; read the new version, correct the stories, set base_version to %d, and run this command again",
			sheet.BaseVersion, id, source.current.Version, source.current.Version)
	}
	next := sheet
	next.Workspace, next.Source, next.BaseVersion, next.BaseDigest = source.workspace, id, source.current.Version, source.digest()
	next.HighWaterMark, next.Used, next.Inventory = source.requirement.StatementHighWaterMark, planUsedIDs(source.versions), source.inventory
	if !exists {
		next.Stories = []planStory{planDefaultStory(source, next.Used)}
	}
	if err := replacePlanFile(planWorksheetBase(root, id), []byte(planNormalizeContent(PlanKindRequirement, source.current.Content)+"\n")); err != nil {
		return fmt.Errorf("plan migrate: %w", err)
	}
	state := "unchanged"
	if !exists || !reflect.DeepEqual(next, sheet) {
		data, err := encodePlanMigrationFile(planWorksheetHeader, next)
		if err != nil {
			return err
		}
		if err := replacePlanFile(path, data); err != nil {
			return fmt.Errorf("plan migrate: %w", err)
		}
		if state = "written"; exists {
			state = "updated; your stories are unchanged"
		}
	}
	if _, err := fmt.Fprintf(out, "%s: %s from v%d with %d old identifier(s)\n", path, state, next.BaseVersion, len(next.Inventory)); err != nil {
		return err
	}
	_, problems := next.placements()
	for _, problem := range problems {
		if _, err := fmt.Fprintf(out, "to do: %s\n", problem); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "Complete the stories, then run conveyor plan migrate requirement %s %s --prepare\n", id, dir)
	return err
}

func planUsedIDs(versions []core.RequirementVersion) []string {
	var used []string
	for _, version := range versions {
		for _, statement := range version.Statements {
			for _, id := range core.RequirementStatementIDs(statement) {
				if !slices.Contains(used, id) {
					used = append(used, id)
				}
			}
		}
	}
	return used
}

// planInventoryChanges says which rows a newer confirmed version changed.
func planInventoryChanges(before, after []planInventoryRow) []string {
	var lines []string
	for _, row := range after {
		index := slices.IndexFunc(before, func(old planInventoryRow) bool { return old.ID == row.ID })
		switch {
		case index < 0:
			lines = append(lines, fmt.Sprintf("new: %s: %s", row.ID, row.Text))
		case before[index].Text != row.Text:
			lines = append(lines, fmt.Sprintf("changed: %s: %s", row.ID, row.Text))
		case before[index].Place != row.Place:
			lines = append(lines, fmt.Sprintf("changed: %s: %s", row.ID, cmp.Or(row.Place, "it is in the current version again")))
		}
	}
	return lines
}

// planDefaultStory proposes one story under the old ID that takes every
// statement. It copies the current criteria, and maps one only when its text
// leaves no doubt. The planner writes the outcome, because numbers hold none.
func planDefaultStory(source planConversionSource, used []string) planStory {
	statements := source.current.Statements
	story := planStory{ID: source.requirement.ID, Title: source.requirement.Title, Prose: planRequirementProse(source.current.Content), StatementID: statements[0].ID}
	if len(statements) == 1 {
		story.Statement = statements[0].Statement
		if held := statements[0].UserStory; held != nil {
			story.UserStory = *held
		}
	}
	number, _ := core.RequirementStatementNumber(story.StatementID)
	highest := 0
	for _, id := range used {
		if parent, child, ok := core.AcceptanceCriterionNumber(id); ok && parent == number {
			highest = max(highest, child)
		}
	}
	certain := map[string]bool{}
	for _, row := range source.inventory {
		certain[row.ID] = row.Place == ""
		if _, ok := core.RequirementStatementNumber(row.ID); ok {
			story.Replaces = append(story.Replaces, row.ID)
		}
	}
	for _, statement := range statements {
		for _, held := range statement.AcceptanceCriteria {
			criterion := planStoryCriterion{ID: held.ID, Statement: held.Statement}
			if parent, _, _ := core.AcceptanceCriterionNumber(held.ID); parent != number {
				highest++
				criterion.ID = fmt.Sprintf("AC-%d.%d", number, highest)
			}
			if certain[held.ID] {
				criterion.Replaces = []string{held.ID}
			}
			story.Criteria = append(story.Criteria, criterion)
		}
	}
	return story
}

// planRequirementProse returns the text without its heading and machine block.
func planRequirementProse(content string) string {
	text := planNormalizeContent(PlanKindRequirement, content)
	if before, rest, found := strings.Cut(text, "```conveyor:requirements\n"); found {
		_, after, _ := strings.Cut(rest, "\n```")
		text = strings.TrimSpace(before) + "\n\n" + strings.TrimSpace(after)
	}
	_, prose, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(prose)
}

// placements builds the replacement list from the groups in the worksheet, and
// reports each old identifier that is missing, unknown, repeated, or misplaced.
func (w planWorksheet) placements() (replacements []core.RequirementReplacement, problems []string) {
	placed := map[string]string{}
	place := func(sources []string, target core.RequirementReplacement) {
		where := target.TargetRequirementID
		if target.TargetCriterionID != "" {
			where += " " + target.TargetCriterionID
		}
		for _, id := range sources {
			_, statement := core.RequirementStatementNumber(id)
			known := slices.ContainsFunc(w.Inventory, func(row planInventoryRow) bool { return row.ID == id })
			switch {
			case !known:
				problems = append(problems, fmt.Sprintf("%s replaces %q, which the inventory does not have", where, id))
			case placed[id] != "":
				problems = append(problems, fmt.Sprintf("%s is under both %s and %s", id, placed[id], where))
			case statement && target.TargetCriterionID != "":
				problems = append(problems, fmt.Sprintf("%s is a statement, so a story replaces it, not criterion %s", id, where))
			case !statement && target.TargetCriterionID == "":
				problems = append(problems, fmt.Sprintf("%s is a criterion, so a criterion replaces it, not story %s", id, where))
			default:
				entry := target
				entry.SourceID = id
				replacements = append(replacements, entry)
			}
			placed[id] = where
		}
	}
	for _, story := range w.Stories {
		place(story.Replaces, core.RequirementReplacement{TargetRequirementID: story.ID})
		for _, criterion := range story.Criteria {
			place(criterion.Replaces, core.RequirementReplacement{TargetRequirementID: story.ID, TargetCriterionID: cmp.Or(criterion.ID, "without an id")})
		}
	}
	for _, row := range w.Inventory {
		if placed[row.ID] == "" {
			problem := fmt.Sprintf("%s has no place yet", row.ID)
			if row.Place != "" {
				problem += " (" + row.Place + ")"
			}
			problems = append(problems, problem+": "+row.Text)
		}
	}
	slices.SortFunc(replacements, func(a, b core.RequirementReplacement) int { return strings.Compare(a.SourceID, b.SourceID) })
	return replacements, problems
}

// document renders one story as a requirement and applies the story rules.
func (s planStory) document() (pipeline.RequirementDocument, error) {
	if strings.TrimSpace(s.Title) == "" || strings.ContainsAny(strings.TrimSpace(s.Title), "\r\n") {
		return pipeline.RequirementDocument{}, fmt.Errorf("needs a title of one line")
	}
	statement := core.RequirementStatement{ID: s.StatementID, Statement: strings.TrimSpace(s.Statement), UserStory: &s.UserStory}
	for _, criterion := range s.Criteria {
		statement.AcceptanceCriteria = append(statement.AcceptanceCriteria, core.AcceptanceCriterion{ID: criterion.ID, Statement: strings.TrimSpace(criterion.Statement)})
	}
	statements := []core.RequirementStatement{statement}
	if err := core.ValidateRequirementStory(statements); err != nil {
		return pipeline.RequirementDocument{}, err
	}
	return pipeline.RenderRequirementDocument("# "+strings.TrimSpace(s.Title)+"\n\n"+strings.TrimSpace(s.Prose), statements)
}

// waves groups the stories by their distance from the root. A child needs a
// confirmed parent, and the root needs every destination confirmed, so the root
// goes last.
func (w planWorksheet) waves() ([][]planStory, []string) {
	var problems []string
	parents := map[string]string{}
	for index, story := range w.Stories {
		switch {
		case !planMigrationIDPattern.MatchString(story.ID):
			problems = append(problems, fmt.Sprintf("story %d has id %q, which is not one requirement ID", index+1, story.ID))
			continue
		case strings.HasSuffix(story.ID+".md", planBaseSuffix):
			problems = append(problems, fmt.Sprintf("%s ends in .base, which names a base copy in a draft; choose another id", story.ID))
		case index == 0 && story.ID != w.Source:
			problems = append(problems, fmt.Sprintf("the first story must keep the id %s", w.Source))
		case index == 0 && story.ParentID != "":
			problems = append(problems, fmt.Sprintf("%s keeps the parent that it has now; remove parent_id", story.ID))
		case index > 0 && story.ParentID == "":
			problems = append(problems, fmt.Sprintf("%s needs a parent_id, because only %s keeps the old place in the tree", story.ID, w.Source))
		}
		if _, repeated := parents[story.ID]; repeated {
			problems = append(problems, fmt.Sprintf("two stories have the id %s", story.ID))
		}
		parents[story.ID] = story.ParentID
	}
	if len(w.Stories) == 0 {
		problems = append(problems, fmt.Sprintf("the worksheet has no story; the first one must have the id %s", w.Source))
	}
	if len(problems) > 0 {
		return nil, problems
	}
	var levels [][]planStory
	for _, story := range w.Stories[1:] {
		depth := 0
		for id := story.ID; id != w.Source; id = parents[id] {
			if _, held := parents[id]; !held {
				problems = append(problems, fmt.Sprintf("%s is not below %s, because no story has the id %s", story.ID, w.Source, id))
				break
			}
			if depth++; depth > len(w.Stories) {
				problems = append(problems, fmt.Sprintf("the parents of %s make a cycle", story.ID))
				break
			}
		}
		for len(levels) < depth {
			levels = append(levels, nil)
		}
		levels[depth-1] = append(levels[depth-1], story)
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return append(levels, []planStory{w.Stories[0]}), nil
}

// planPreparedWave is one draft to write: file contents by path in the draft.
type planPreparedWave struct {
	root   string
	files  map[string][]byte
	marker planMigrationWave
}

// preparePlanConversion checks a worksheet without a network request. It writes
// nothing until every check of every wave passes.
func preparePlanConversion(ctx context.Context, id, dir string, out io.Writer) error {
	root, err := planMigrationDir(ctx, id, dir)
	if err != nil {
		return err
	}
	var sheet planWorksheet
	found, err := readPlanMigrationFile(planWorksheetPath(root, id), &sheet)
	switch {
	case err != nil:
		return fmt.Errorf("plan migrate: %w", err)
	case !found:
		return fmt.Errorf("plan migrate: %s does not exist; run conveyor plan migrate requirement %s %s first", planWorksheetPath(root, id), id, dir)
	case sheet.Source != id:
		return fmt.Errorf("plan migrate: the worksheet is for requirement %s, not %s", sheet.Source, id)
	}
	base, err := os.ReadFile(planWorksheetBase(root, id))
	if err != nil {
		return fmt.Errorf("plan migrate: read the base copy: %w", err)
	}
	if sheet.BaseVersion < 1 || planTextDigest(planNormalizeContent(PlanKindRequirement, string(base))) != sheet.BaseDigest {
		return fmt.Errorf("plan migrate: the base copy differs from the worksheet; run conveyor plan migrate requirement %s %s again; nothing written", id, dir)
	}
	replacements, problems := sheet.placements()
	levels, structure := sheet.waves()
	problems = append(problems, structure...)
	documents := map[string]pipeline.RequirementDocument{}
	for index, story := range sheet.Stories {
		document, err := story.document()
		if err == nil && index == 0 {
			err = core.ValidateRequirementRevision(sheet.HighWaterMark, sheet.Used, document.Statements)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", cmp.Or(story.ID, fmt.Sprintf("story %d", index+1)), err))
		}
		documents[story.ID] = document
	}
	if len(problems) > 0 {
		return reportPlanWorksheet(out, problems)
	}
	inventory := make([]string, 0, len(sheet.Inventory))
	for _, row := range sheet.Inventory {
		inventory = append(inventory, row.ID)
	}
	var waves []planPreparedWave
	for index, stories := range levels {
		wave := planPreparedWave{root: filepath.Join(root, id, "wave-"+strconv.Itoa(index+1)), files: map[string][]byte{}, marker: planMigrationWave{
			Workspace: sheet.Workspace, Source: id, BaseVersion: sheet.BaseVersion, BaseDigest: sheet.BaseDigest,
			Inventory: inventory, Wave: index + 1, Waves: len(levels), Files: map[string]string{},
		}}
		for _, story := range stories {
			fields := planStoryFrontMatter{Mode: PlanModeCreate, ParentID: story.ParentID, Format: string(core.RequirementFormatStory)}
			path := PlanLayerRequirements + "/" + story.ID
			if story.ID == id {
				fields.Mode, fields.BaseVersion = PlanModeRevise, sheet.BaseVersion
				for _, entry := range replacements {
					fields.LegacyReplacements = append(fields.LegacyReplacements, planReplacementField{entry.SourceID, entry.TargetRequirementID, entry.TargetCriterionID})
					if target := entry.TargetRequirementID; target != id {
						if wave.marker.Destinations == nil {
							wave.marker.Destinations = map[string][]core.RequirementStatement{}
						}
						wave.marker.Destinations[target] = documents[target].Statements
					}
				}
				wave.files[path+planBaseSuffix] = base
			}
			data, err := encodePlanMigrationFile("---\n# Written by conveyor plan migrate. Edit the worksheet, not this file.\n", fields)
			if err != nil {
				return err
			}
			wave.files[path+".md"] = append(data, "---\n"+documents[story.ID].Markdown+"\n"...)
		}
		for path, data := range wave.files {
			wave.marker.Files[path] = planTextDigest(string(data))
		}
		checked, err := wave.check(ctx)
		if err != nil {
			return err
		}
		problems = append(problems, checked...)
		waves = append(waves, wave)
	}
	if len(problems) > 0 {
		return reportPlanWorksheet(out, problems)
	}
	stale, err := planStaleWaveFiles(filepath.Join(root, id), waves)
	if err != nil {
		return fmt.Errorf("plan migrate: %w; nothing written", err)
	}
	for _, path := range stale {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("plan migrate: %w", err)
		}
	}
	for _, wave := range waves {
		if err := wave.write(); err != nil {
			return fmt.Errorf("plan migrate: %w; run the command again", err)
		}
	}
	preview := filepath.Join(root, id+".preview.md")
	if err := replacePlanFile(preview, []byte(sheet.preview(replacements))); err != nil {
		return fmt.Errorf("plan migrate: %w", err)
	}
	if _, err := fmt.Fprintf(out, "%d old identifier(s) mapped to %d requirement(s). Read %s before you push.\n", len(replacements), len(sheet.Stories), preview); err != nil {
		return err
	}
	for _, wave := range waves {
		if _, err := fmt.Fprintf(out, "wave %d of %d: conveyor plan push %s --layer %s\n", wave.marker.Wave, len(waves), wave.root, PlanLayerRequirements); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(out, "Push creates proposals only. A person must confirm each wave before you push the next one.")
	return err
}

func reportPlanWorksheet(out io.Writer, problems []string) error {
	for _, problem := range problems {
		if _, err := fmt.Fprintf(out, "to do: %s\n", problem); err != nil {
			return err
		}
	}
	return fmt.Errorf("plan migrate: the worksheet has %d problem(s); no draft written", len(problems))
}

type planStoryFrontMatter struct {
	Mode               string                 `yaml:"mode"`
	BaseVersion        int                    `yaml:"base_version,omitempty"`
	ParentID           string                 `yaml:"parent_id,omitempty"`
	Format             string                 `yaml:"format"`
	LegacyReplacements []planReplacementField `yaml:"legacy_replacements,omitempty"`
}

// check runs the draft check on a wave before it is written.
func (w planPreparedWave) check(ctx context.Context) ([]string, error) {
	draft := &PlanDraft{Root: filepath.Dir(filepath.Dir(w.root)), Migration: &w.marker}
	for _, path := range planSortedKeys(w.files) {
		name, isItem := strings.CutSuffix(filepath.Base(path), ".md")
		if !isItem || strings.HasSuffix(path, planBaseSuffix) {
			continue
		}
		item := PlanItem{ID: name, Name: name, Kind: PlanKindRequirement, Layer: PlanLayerRequirements, Path: path}
		if err := parsePlanDocumentItem(&item, w.files[path]); err != nil {
			return nil, fmt.Errorf("plan migrate: %s: %w", path, err)
		}
		item.Base, item.HasBase = w.files[PlanLayerRequirements+"/"+name+planBaseSuffix]
		draft.Items = append(draft.Items, item)
	}
	diagnostics, err := CheckPlanDraft(ctx, draft)
	var problems []string
	for _, diagnostic := range diagnostics {
		if !diagnostic.Warning {
			problems = append(problems, diagnostic.String())
		}
	}
	return problems, err
}

func (w planPreparedWave) write() error {
	marker, err := json.MarshalIndent(w.marker, "", "  ")
	if err != nil {
		return err
	}
	marker = append(marker, '\n')
	path := planMigrationWavePath(w.root)
	// A new draft gets its marker first, so an interrupted run never leaves files
	// that look like an ordinary draft. An existing marker stays until the end,
	// so the next run still knows each file that this run did not reach.
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := replacePlanFile(path, marker); err != nil {
			return err
		}
	}
	for _, name := range planSortedKeys(w.files) {
		if err := replacePlanFile(filepath.Join(w.root, filepath.FromSlash(name)), w.files[name]); err != nil {
			return err
		}
	}
	return replacePlanFile(path, marker)
}

// planStaleWaveFiles returns the files of an earlier --prepare that no wave has
// now. It refuses when a file was changed by hand, and when a file that would go
// has a push record, because its proposal would lose its draft.
func planStaleWaveFiles(root string, waves []planPreparedWave) ([]string, error) {
	existing, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var stale []string
	for _, entry := range existing {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "wave-") {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		index := slices.IndexFunc(waves, func(wave planPreparedWave) bool { return wave.root == dir })
		next := map[string][]byte{}
		if index >= 0 {
			next = waves[index].files
		}
		marker, err := loadPlanMigrationWave(dir)
		if err != nil {
			return nil, err
		}
		if marker == nil {
			marker = &planMigrationWave{}
		}
		state, err := LoadPlanState(dir)
		if err != nil {
			return nil, err
		}
		paths := maps.Clone(marker.Files)
		if paths == nil {
			paths = map[string]string{}
		}
		for path := range next {
			paths[path] += ""
		}
		for _, path := range planSortedKeys(paths) {
			full := filepath.Join(dir, filepath.FromSlash(path))
			held, err := os.ReadFile(full)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			data, kept := next[path]
			if err == nil && planTextDigest(string(held)) != paths[path] && !bytes.Equal(held, data) {
				return nil, fmt.Errorf("%s changed after the last --prepare; move the change to the worksheet and remove the file", full)
			}
			if kept {
				continue
			}
			item := strings.TrimSuffix(filepath.Base(path), ".md")
			if _, pushed := state.Pushes[item]; pushed {
				return nil, fmt.Errorf("%s was pushed from %s, and the worksheet no longer has it there; restore it in the worksheet, or run conveyor plan drop %s %s first", item, dir, dir, item)
			}
			stale = append(stale, full)
		}
		if index < 0 {
			stale = append(stale, planMigrationWavePath(dir))
		}
	}
	return stale, nil
}

// preview shows each old text beside the text that replaces it.
func (w planWorksheet) preview(replacements []core.RequirementReplacement) string {
	cell := func(text string) string {
		return strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "|", `\|`)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# Replacements of %s v%d\n\n| Old ID | Old text | New place | New text |\n| --- | --- | --- | --- |\n", w.Source, w.BaseVersion)
	for _, row := range w.Inventory {
		for _, entry := range replacements {
			if entry.SourceID != row.ID {
				continue
			}
			place, text := entry.TargetRequirementID, ""
			for _, story := range w.Stories {
				if story.ID != entry.TargetRequirementID {
					continue
				}
				text = story.Statement
				for _, criterion := range story.Criteria {
					if entry.TargetCriterionID != "" && criterion.ID == entry.TargetCriterionID {
						text = criterion.Statement
					}
				}
			}
			if entry.TargetCriterionID != "" {
				place += " " + entry.TargetCriterionID
			}
			fmt.Fprintf(&out, "| %s | %s | %s | %s |\n", row.ID, cell(row.Text), place, cell(text))
		}
	}
	return out.String()
}
