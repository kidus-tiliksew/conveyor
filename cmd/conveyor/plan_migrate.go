package main

// `conveyor plan migrate` reads one confirmed document and writes local files
// that a person completes. It sends only reads. Proposals still leave through
// `conveyor plan push`, and a person confirms or archives each document.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func planMigrateCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "migrate",
		Short: "Prepare the conversion of an old requirement or the retirement of a System Design",
		Long: "Read one confirmed document and write local files that you complete.\n" +
			"These commands change nothing on the server. conveyor plan push sends the prepared proposals, and a person confirms each one.",
	}
	var prepare bool
	requirement := &cobra.Command{
		Use:   "requirement <id> <dir> [--prepare]",
		Short: "Write a conversion worksheet, or turn a completed one into requirement drafts",
		Long: "Write a worksheet for one old requirement to <dir>/<id>.worksheet.yaml. It lists every confirmed statement and criterion.\n" +
			"Write the new stories in the worksheet, and place each old identifier under the story or criterion that replaces it.\n" +
			"A rerun keeps your text and reports a newer confirmed version.\n" +
			"--prepare works offline. It checks the worksheet and writes one planning draft for each wave under <dir>/<id>/, and a preview of the replacements.\n" +
			"Push wave-1 first. A person must confirm each wave before you push the next one.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if prepare {
				return preparePlanConversion(cmd.Context(), args[0], args[1], cmd.OutOrStdout())
			}
			return runPlanMigrateRequirement(cmd.Context(), newPlanAPI(), args[0], args[1], cmd.OutOrStdout())
		},
	}
	requirement.Flags().BoolVar(&prepare, "prepare", false, "check the worksheet offline and write the requirement drafts")
	design := &cobra.Command{
		Use:   "design <id> <dir>",
		Short: "Write or check the retirement checklist of one System Design",
		Long: "Write a checklist for one active System Design to <dir>/<id>.checklist.yaml. It has a row for each part of the text.\n" +
			"Record where each rule goes: a requirement criterion, a decision, code with a test, or intentional retirement.\n" +
			"A rerun keeps your text, checks each destination, and lists the decisions that name no requirement and no code path.\n" +
			"The command never archives the design. A person does that in the dashboard.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPlanMigrateDesign(cmd.Context(), newPlanAPI(), args[0], args[1], cmd.OutOrStdout())
		},
	}
	command.AddCommand(requirement, design)
	return command
}

// planMigrationIDPattern keeps an ID usable as a file name.
var planMigrationIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// planMigrationDir checks the ID and the directory before anything is written.
// The files copy workspace documents, so a repository must ignore them.
func planMigrationDir(ctx context.Context, id, dir string) (string, error) {
	if !planMigrationIDPattern.MatchString(id) {
		return "", fmt.Errorf("plan migrate: %q is not one document ID", id)
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("plan migrate: %w", err)
	}
	checker := &planChecker{draft: &PlanDraft{Root: root}}
	checker.checkGit(ctx)
	if len(checker.diagnostics) > 0 {
		return "", fmt.Errorf("plan migrate: %s; nothing written", checker.diagnostics[0].Reason)
	}
	return root, nil
}

func planTextDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// readPlanMigrationFile reads a file that a person edits. An unknown field is
// an error, so a misspelled one never loses its text.
func readPlanMigrationFile(path string, target any) (found bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := decodePlanYAML(strings.ReplaceAll(string(data), "\r\n", "\n"), target); err != nil {
		return true, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

func encodePlanMigrationFile(header string, value any) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(header)
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return out.Bytes(), encoder.Close()
}

// replacePlanFile writes a whole file or leaves the old one in place.
func replacePlanFile(path string, data []byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".migrate-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = temp.Close()
			_ = os.Remove(temp.Name())
		}
	}()
	if _, err = temp.Write(data); err != nil {
		return err
	}
	if err = temp.Sync(); err != nil {
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

const planMigrationFile = "migration.json"

// planMigrationWave marks a draft that --prepare wrote. Push uses it to refuse
// confirmation and to compare the source with the server before the first post.
type planMigrationWave struct {
	Workspace   string   `json:"workspace"`
	Source      string   `json:"source"`
	BaseVersion int      `json:"base_version"`
	BaseDigest  string   `json:"base_sha256"`
	Inventory   []string `json:"inventory"`
	Wave        int      `json:"wave"`
	Waves       int      `json:"waves"`
	// Destinations holds the statements that the preview shows for each other
	// requirement that replaces something. Only the wave of the source has it.
	Destinations map[string][]core.RequirementStatement `json:"destinations,omitempty"`
	// Files holds the digest of each prepared file by its path in the draft, so
	// a later --prepare never overwrites a change made by hand.
	Files map[string]string `json:"files"`
}

func planMigrationWavePath(root string) string {
	return filepath.Join(root, planStateDir, planMigrationFile)
}

func loadPlanMigrationWave(root string) (*planMigrationWave, error) {
	data, err := os.ReadFile(planMigrationWavePath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read migration record: %w", err)
	}
	var wave planMigrationWave
	if err := json.Unmarshal(data, &wave); err != nil || wave.Source == "" || wave.BaseVersion < 1 {
		return nil, fmt.Errorf("migration record %s/%s is malformed; run conveyor plan migrate requirement with --prepare again", planStateDir, planMigrationFile)
	}
	return &wave, nil
}

// migrates reports a prepared draft, or one with a replacement list that was
// written by hand. Both need a person to look at each proposal.
func (d *PlanDraft) migrates() bool {
	return d.Migration != nil || slices.ContainsFunc(d.Items, func(item PlanItem) bool { return item.LegacyReplacements != nil })
}

// checkMigrationSource stops a prepared layer when its source changed since the
// worksheet. A run that posts nothing only reports, so it needs no check.
func (p *planPusher) checkMigrationSource(ctx context.Context, entries []*planPushEntry) error {
	wave := p.draft.Migration
	if wave == nil || !slices.ContainsFunc(entries, func(entry *planPushEntry) bool { return entry.Action == planActionPost }) {
		return nil
	}
	source, err := readPlanConversionSource(ctx, p.api, wave.Source)
	if err != nil {
		return err
	}
	const advice = "run conveyor plan migrate requirement again"
	switch {
	case source.problem != "":
		p.refuse(wave.Source, planRuleMigration, "%s", source.problem)
	case source.workspace != wave.Workspace:
		p.refuse(wave.Source, planRuleMigration, "the worksheet is from workspace %q, and this command uses %q", wave.Workspace, source.workspace)
	case source.converted:
		p.refuse(wave.Source, planRuleMigration, "v%d already has the story format, so this conversion is complete", source.requirement.CurrentVersion)
	case source.requirement.CurrentVersion != wave.BaseVersion || source.digest() != wave.BaseDigest:
		p.refuse(wave.Source, planRuleMigration, "the worksheet is from v%d, and the current confirmed version is v%d or has other text; %s", wave.BaseVersion, source.requirement.CurrentVersion, advice)
	case !slices.Equal(source.identifiers(), wave.Inventory):
		p.refuse(wave.Source, planRuleMigration, "the confirmed statements and criteria differ from the worksheet; %s", advice)
	}
	return nil
}

const planRuleMigration = "migrate"

// checkMigrationDestinations compares each confirmed destination with the text
// in the worksheet. A later version can keep an identifier and change its text,
// and the old citations would then name text that nobody compared with them.
func (p *planPusher) checkMigrationDestinations(ctx context.Context, item PlanItem) error {
	wave := p.draft.Migration
	if wave == nil || wave.Source != item.ID {
		return nil
	}
	checked := map[string]bool{item.ID: true}
	for _, entry := range item.LegacyReplacements {
		id := entry.TargetRequirementID
		if checked[id] {
			continue
		}
		checked[id] = true
		node, err := p.metadataNode(ctx, id)
		if err != nil {
			return err
		}
		if changed := planChangedStatements(wave.Destinations[id], node.Statements); len(changed) > 0 {
			p.refuse(item.ID, planRuleMigration, "confirmed %s v%d and the worksheet have different text for %s; put the confirmed text in the worksheet, run --prepare again, and read the new preview before you push",
				id, node.CurrentVersion, strings.Join(changed, ", "))
		}
	}
	return nil
}

// planChangedStatements returns each statement or criterion ID whose text
// differs. It compares the parsed text, because the layout carries no meaning.
func planChangedStatements(expected, confirmed []core.RequirementStatement) []string {
	texts := func(statements []core.RequirementStatement) map[string]string {
		held := map[string]string{}
		for _, statement := range statements {
			parts := []string{strings.TrimSpace(statement.Statement)}
			if story := statement.UserStory; story != nil {
				parts = append(parts, strings.TrimSpace(story.AsA), strings.TrimSpace(story.IWant), strings.TrimSpace(story.SoThat))
			}
			held[statement.ID] = strings.Join(parts, "\x00")
			for _, criterion := range statement.AcceptanceCriteria {
				held[criterion.ID] = strings.TrimSpace(criterion.Statement)
			}
		}
		return held
	}
	before, after := texts(expected), texts(confirmed)
	var changed []string
	for _, id := range planUnique(append(planSortedKeys(before), planSortedKeys(after)...)) {
		if text, held := after[id]; !held || text != before[id] {
			changed = append(changed, id)
		}
	}
	return changed
}

// planConversionSource is the live state of a requirement to convert.
type planConversionSource struct {
	requirement core.Requirement
	workspace   string
	// versions are in version order.
	versions  []core.RequirementVersion
	current   core.RequirementVersion
	inventory []planInventoryRow
	converted bool
	// problem says why the requirement cannot be converted now.
	problem string
}

func (s planConversionSource) digest() string {
	return planTextDigest(planNormalizeContent(PlanKindRequirement, s.current.Content))
}

func (s planConversionSource) identifiers() []string {
	ids := make([]string, 0, len(s.inventory))
	for _, row := range s.inventory {
		ids = append(ids, row.ID)
	}
	return ids
}

func readPlanConversionSource(ctx context.Context, api *planAPI, id string) (planConversionSource, error) {
	requirement, found, err := api.requirement(ctx, id)
	if err != nil {
		return planConversionSource{}, fmt.Errorf("read requirement %s: %w", id, err)
	}
	source := planConversionSource{requirement: requirement, workspace: cmp.Or(requirement.Workspace, api.workspace)}
	switch {
	case !found:
		source.problem = fmt.Sprintf("the server does not hold requirement %s", id)
	case requirement.Archived:
		source.problem = fmt.Sprintf("requirement %s is archived", id)
	case requirement.CurrentVersion == 0:
		source.problem = fmt.Sprintf("requirement %s has no confirmed version", id)
	}
	if source.problem != "" {
		return source, nil
	}
	if source.versions, err = api.requirementVersions(ctx, id); err != nil {
		return source, fmt.Errorf("read requirement %s versions: %w", id, err)
	}
	slices.SortFunc(source.versions, func(a, b core.RequirementVersion) int { return cmp.Compare(a.Version, b.Version) })
	index := slices.IndexFunc(source.versions, func(version core.RequirementVersion) bool {
		return version.Version == requirement.CurrentVersion && version.Confirmed
	})
	if index < 0 {
		return source, fmt.Errorf("the server lists no confirmed version v%d of requirement %s", requirement.CurrentVersion, id)
	}
	source.current = source.versions[index]
	source.converted = source.current.Format == core.RequirementFormatStory
	source.inventory = planInventory(source.versions, source.current)
	return source, nil
}

// planInventory lists each identifier that a confirmed old version used, in the
// order of its first use, with the text of its last one.
func planInventory(versions []core.RequirementVersion, current core.RequirementVersion) []planInventoryRow {
	rows := map[string]*planInventoryRow{}
	note := func(version int, id, text string) {
		row := rows[id]
		if row == nil {
			row = &planInventoryRow{ID: id}
			rows[id] = row
		} else if row.Text != text {
			row.Place = "the text changed between versions"
		}
		row.Text, row.Versions = text, append(row.Versions, version)
	}
	for _, version := range versions {
		if !version.Confirmed || version.Format == core.RequirementFormatStory {
			continue
		}
		for _, statement := range version.Statements {
			note(version.Version, statement.ID, strings.TrimSpace(statement.Statement))
			for _, criterion := range statement.AcceptanceCriteria {
				note(version.Version, criterion.ID, strings.TrimSpace(criterion.Statement))
			}
		}
	}
	texts := map[string]int{}
	for _, row := range rows {
		texts[row.Text]++
	}
	var inventory []planInventoryRow
	for _, id := range store.RequirementMetadataStateOf(versions).LegacyIDs {
		row := *rows[id]
		switch {
		case !slices.Contains(row.Versions, current.Version):
			row.Place = "the current version no longer has it"
		case row.Place == "" && texts[row.Text] > 1:
			row.Place = "another identifier has the same text"
		}
		inventory = append(inventory, row)
	}
	return inventory
}
