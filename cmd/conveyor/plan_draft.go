package main

// Local planning draft reader and request builder (feature-local-planning-drafts
// LP-2, LP-4, LP-5; req-local-planning REQ-1, REQ-2; DEC-69). The reader opens
// no network connection and changes no file. BuildPlanItemRequest is the only
// source of the payload that both the approval digest and `conveyor plan push`
// use, so an approval binds exactly what push would send.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"gopkg.in/yaml.v3"
)

// Draft layers in push and citation order (LP-2).
const (
	PlanLayerRequirements  = "requirements"
	PlanLayerDecisions     = "decisions"
	PlanLayerSystemDesigns = "system-designs"
	PlanLayerTasks         = "tasks"
)

// PlanLayers lists the layers in the order push sends them and citations may
// point (requirements, decisions, System Design documents, tasks).
var PlanLayers = []string{PlanLayerRequirements, PlanLayerDecisions, PlanLayerSystemDesigns, PlanLayerTasks}

// PlanItemKind names an item's corpus or task kind in the digest envelope.
type PlanItemKind string

const (
	PlanKindRequirement  PlanItemKind = "requirement"
	PlanKindDecision     PlanItemKind = "decision"
	PlanKindSystemDesign PlanItemKind = "system_design"
	PlanKindTask         PlanItemKind = "task"
)

const (
	PlanModeCreate = "create"
	PlanModeRevise = "revise"

	planDecisionIDPrefix = "draft:dec/"
	planTaskIDPrefix     = "draft:task/"
	planStateDir         = ".plan"
	planStateFile        = "state.json"
	planBaseSuffix       = ".base.md"
	// planPlanSuffix names a task item's optional execution plan file,
	// tasks/<name>.plan.md (component-cli-onboarding "Planning draft").
	planPlanSuffix = ".plan.md"

	// Rule labels for diagnostics that come from the draft layout and the
	// factory content rules rather than one acceptance criterion.
	planRuleLayout  = "LP-2"
	planRuleContent = "LP-3"
	// planDraftItemID names diagnostics about the draft directory itself.
	planDraftItemID = "draft"
)

var planLocalNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// PlanDiagnostic is one check result. Warning results never fail a check.
type PlanDiagnostic struct {
	ItemID  string
	Rule    string
	Reason  string
	Warning bool
}

// String renders the diagnostic as one line: `<item-id>: <rule>: <reason>`,
// prefixed with `warning: ` for a warning. Line breaks inside a factory
// reason are escaped so each diagnostic stays on one line (AC-1.1).
func (d PlanDiagnostic) String() string {
	reason := strings.NewReplacer("\r\n", `\n`, "\n", `\n`, "\r", `\r`).Replace(d.Reason)
	line := fmt.Sprintf("%s: %s: %s", d.ItemID, d.Rule, reason)
	if d.Warning {
		return "warning: " + line
	}
	return line
}

// PlanDecisionFields holds a decision item's YAML fields. Supersedes keeps
// the raw node so check can refuse a list or a draft-local ID (AC-1.12).
type PlanDecisionFields struct {
	Statement            string
	Context              string
	AlternativesRejected string
	Supersedes           *yaml.Node
	// RequirementIDs and Governs are the links the item states, as written.
	// Nil means the item does not state the field, so the decision keeps the
	// request and digest it had before links. A stated empty list is not nil,
	// and check refuses a stated field that links nothing.
	RequirementIDs []string
	Governs        []core.GovernedScope
}

// linked reports whether the item states either link field.
func (f PlanDecisionFields) linked() bool {
	return f.RequirementIDs != nil || f.Governs != nil
}

// PlanTaskFields holds a task item's front matter and its optional plan
// file. Gates stay pointers so an omitted gate differs from an explicit false
// (AC-3.7). PlanApproval is the legacy alias of PlanState
// (component-cli-onboarding invariant 27).
type PlanTaskFields struct {
	// Title is the trimmed explicit title. Nil means the item states none,
	// and the server generates one. A heading in the body is never read as a
	// title (req-intake-and-triage AC-1.3; DEC-176).
	Title           *string
	Repo            string
	BaseBranch      string
	DependsOn       []string
	RequirementIDs  []string
	SystemDesignIDs []string
	PlanState       *string
	PlanApproval    *bool
	PlanBaseCommit  *string
	MergeApproval   *bool
	// Crate is the crate the item names. Nil means the item states no crate.
	// A stated empty, null, or non-scalar value is a pointer to "", which
	// plan check refuses (component-crates invariant 16).
	Crate *string
	// Branch is the branch the item states for its task. Nil means the item
	// states none, and a stated empty value is a pointer to "", which plan
	// check refuses. Consolidation makes the task the consolidation task of
	// its crate, and nil means the item does not state it (req-crates AC-7.8;
	// req-task-branch-assignment AC-2.13).
	Branch        *string
	Consolidation *bool
	// HasPlan reports that tasks/<name>.plan.md exists; Plan holds its text
	// with CRLF normalized to LF.
	HasPlan bool
	Plan    string
	// PlanReviewSeats is the review seat count of the plan file, from
	// plan_review_seats or its alias review_seats. Nil plans no count
	// (req-task-plan-state AC-2.7).
	PlanReviewSeats *int
}

// PlanItem is one draft item read from its LP-2 path.
type PlanItem struct {
	ID    string
	Kind  PlanItemKind
	Layer string
	// Path is the item file relative to the draft root, slash-separated.
	Path string
	// Name is the file stem: a document ID or a draft-local name.
	Name        string
	Mode        string
	BaseVersion int
	// HasBase reports that the `.base.md` companion exists; Base holds its
	// exact bytes.
	HasBase bool
	Base    []byte
	// Content is the text after the front matter with CRLF normalized to LF:
	// a document body or a task body.
	Content  string
	Title    string
	Category string
	// ParentID is the parent requirement the item states. Nil means that the
	// item states none, so a revision keeps the confirmed parent. A pointer to
	// "" makes the requirement a root.
	ParentID *string
	// Format is the requirement format the item states. Empty means that the
	// item states none, so a revision keeps the confirmed format.
	Format core.RequirementFormat
	// LegacyReplacements says where each old statement and criterion ID went.
	// Nil means that the item states none.
	LegacyReplacements []core.RequirementReplacement
	Decision           PlanDecisionFields
	Task               PlanTaskFields
	// Invalid holds the first layout problem; an invalid item keeps its ID so
	// citations to it resolve, but it has no request or digest.
	Invalid error
}

// PlanDraft is a whole draft directory with its local state. OrphanPlans
// lists, slash-separated and relative to the root, each plan file with no
// task item file beside it; check fails each one (component-cli-onboarding
// invariant 27).
type PlanDraft struct {
	Root        string
	Items       []PlanItem
	State       PlanState
	OrphanPlans []string
	// References holds the references layer. It stays out of Items, so the
	// four ordered layers, their citations, and their approvals never see it.
	References []PlanReferenceItem
	// Migration is set on a draft that plan migrate prepared.
	Migration *planMigrationWave
}

// Item returns the items carrying id; more than one means the ID is ambiguous.
func (d *PlanDraft) Item(id string) []PlanItem {
	var found []PlanItem
	for _, item := range d.Items {
		if item.ID == id {
			found = append(found, item)
		}
	}
	return found
}

// PlanItemRequest describes the request push would send for an item. It
// sends nothing. For a task, Multipart is true and Body is the JSON `task`
// part; push adds the `idempotency_key` form part. A decision's `id` holds
// its draft-local ID until push replaces it with the chosen DEC-n.
type PlanItemRequest struct {
	Method    string
	Path      string
	Body      map[string]any
	Multipart bool
}

type planDocumentFrontMatter struct {
	Mode        string `yaml:"mode"`
	BaseVersion *int   `yaml:"base_version"`
	Title       string `yaml:"title"`
	Category    string `yaml:"category"`
	// ParentID is a node so that a stated empty value, which removes the
	// parent, stays apart from an omitted field, which keeps it.
	ParentID           yaml.Node              `yaml:"parent_id"`
	Format             string                 `yaml:"format"`
	LegacyReplacements []planReplacementField `yaml:"legacy_replacements"`
}

// planReplacementField is one replacement entry. It has no target version,
// because the server records that at confirmation.
type planReplacementField struct {
	SourceID            string `yaml:"source_id"`
	TargetRequirementID string `yaml:"target_requirement_id"`
	TargetCriterionID   string `yaml:"target_criterion_id,omitempty"`
}

type planTaskFrontMatter struct {
	Repo            string   `yaml:"repo"`
	BaseBranch      string   `yaml:"base_branch"`
	DependsOn       []string `yaml:"depends_on"`
	RequirementIDs  []string `yaml:"requirement_ids"`
	SystemDesignIDs []string `yaml:"system_design_ids"`
	PlanState       *string  `yaml:"plan_state"`
	PlanApproval    *bool    `yaml:"plan_approval"`
	PlanBaseCommit  *string  `yaml:"plan_base_commit"`
	MergeApproval   *bool    `yaml:"merge_approval"`
	// Title and the two seat fields are nodes so a stated null or a value of
	// another type is refused and never reads as an omitted field.
	Title           yaml.Node `yaml:"title"`
	PlanReviewSeats yaml.Node `yaml:"plan_review_seats"`
	ReviewSeats     yaml.Node `yaml:"review_seats"`
	// Crate is a node so a stated null stays apart from an omitted field.
	Crate yaml.Node `yaml:"crate"`
	// Branch and Consolidation are nodes so a stated null is refused and
	// never reads as an omitted field.
	Branch        yaml.Node `yaml:"branch"`
	Consolidation yaml.Node `yaml:"consolidation"`
}

type planDecisionFile struct {
	Statement            string    `yaml:"statement"`
	Context              string    `yaml:"context"`
	AlternativesRejected string    `yaml:"alternatives_rejected"`
	Supersedes           yaml.Node `yaml:"supersedes"`
	// The link fields are nodes so a stated null or a value of another shape
	// is refused and never reads as an omitted field.
	RequirementIDs yaml.Node `yaml:"requirement_ids"`
	Governs        yaml.Node `yaml:"governs"`
}

// planDecisionScopeField is one governs entry of a decision item. It names
// the repository as the decision API does, not as a design's fence does.
type planDecisionScopeField struct {
	Repository string   `yaml:"repository"`
	Paths      []string `yaml:"paths"`
}

// ReadPlanDraft reads the LP-2 layout under dir. Item-level problems become
// diagnostics and reading continues; the error reports an unreadable draft
// root, an unreadable item file, or an unreadable state file. Every path
// outside the layout, including notes/**, is ignored (AC-2.4).
func ReadPlanDraft(ctx context.Context, dir string) (*PlanDraft, []PlanDiagnostic, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, fmt.Errorf("read draft: %w", err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("read draft: %s is not a directory", root)
	}
	draft := &PlanDraft{Root: root}
	var diagnostics []PlanDiagnostic
	for _, layer := range PlanLayers {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		items, orphans, layerDiagnostics, err := readPlanLayer(root, layer)
		if err != nil {
			return nil, nil, err
		}
		draft.Items = append(draft.Items, items...)
		draft.OrphanPlans = append(draft.OrphanPlans, orphans...)
		diagnostics = append(diagnostics, layerDiagnostics...)
	}
	references, referenceDiagnostics, err := readPlanReferences(root)
	if err != nil {
		return nil, nil, err
	}
	draft.References = references
	diagnostics = append(diagnostics, referenceDiagnostics...)
	seen := map[string]int{}
	for _, item := range draft.Items {
		seen[item.ID]++
	}
	for index := range draft.Items {
		if count := seen[draft.Items[index].ID]; count > 1 {
			err := fmt.Errorf("item ID is defined by %d files; rename one of them", count)
			if draft.Items[index].Invalid == nil {
				draft.Items[index].Invalid = err
			}
			diagnostics = append(diagnostics, PlanDiagnostic{ItemID: draft.Items[index].ID, Rule: planRuleLayout, Reason: fmt.Sprintf("%s: %v", draft.Items[index].Path, err)})
		}
	}
	state, err := LoadPlanState(root)
	if err != nil {
		return nil, nil, err
	}
	draft.State = state
	if draft.Migration, err = loadPlanMigrationWave(root); err != nil {
		return nil, nil, err
	}
	return draft, diagnostics, nil
}

// readPlanLayer reads one layer's item files. In the tasks layer a
// `<name>.plan.md` file is part of the `<name>.md` item, never an item of its
// own; orphans returns each plan file with no item file beside it.
func readPlanLayer(root, layer string) (items []PlanItem, orphans []string, diagnostics []PlanDiagnostic, err error) {
	entries, err := os.ReadDir(filepath.Join(root, layer))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read draft layer %s: %w", layer, err)
	}
	extension := ".md"
	if layer == PlanLayerDecisions {
		extension = ".yaml"
	}
	// itemFiles holds the names the reader takes as task items, so a plan
	// file beside a skipped `.base.md` or another plan file is an orphan.
	itemFiles := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, extension) && !strings.HasSuffix(name, planBaseSuffix) && !strings.HasSuffix(name, planPlanSuffix) {
			itemFiles[name] = true
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, extension) || strings.HasSuffix(name, planBaseSuffix) {
			continue
		}
		if layer == PlanLayerTasks && strings.HasSuffix(name, planPlanSuffix) {
			if !itemFiles[strings.TrimSuffix(name, planPlanSuffix)+extension] {
				orphans = append(orphans, layer+"/"+name)
			}
			continue
		}
		stem := strings.TrimSuffix(name, extension)
		data, err := os.ReadFile(filepath.Join(root, layer, name))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read draft item %s/%s: %w", layer, name, err)
		}
		item := PlanItem{Layer: layer, Path: layer + "/" + name, Name: stem}
		switch layer {
		case PlanLayerRequirements, PlanLayerSystemDesigns:
			item.ID, item.Kind = stem, PlanKindRequirement
			if layer == PlanLayerSystemDesigns {
				item.Kind = PlanKindSystemDesign
			}
			item.Invalid = parsePlanDocumentItem(&item, data)
			base, err := os.ReadFile(filepath.Join(root, layer, stem+planBaseSuffix))
			switch {
			case err == nil:
				item.HasBase, item.Base = true, base
			case !errors.Is(err, os.ErrNotExist):
				return nil, nil, nil, fmt.Errorf("read draft base copy %s/%s%s: %w", layer, stem, planBaseSuffix, err)
			}
			if item.Invalid == nil && item.Mode == PlanModeCreate && item.HasBase {
				item.Invalid = fmt.Errorf("a created document has no base copy; remove %s%s or set mode: revise", stem, planBaseSuffix)
			}
		case PlanLayerDecisions:
			item.ID, item.Kind = planDecisionIDPrefix+stem, PlanKindDecision
			item.Invalid = parsePlanDecisionItem(&item, data)
		case PlanLayerTasks:
			item.ID, item.Kind = planTaskIDPrefix+stem, PlanKindTask
			item.Invalid = parsePlanTaskItem(&item, data)
			plan, err := os.ReadFile(filepath.Join(root, layer, stem+planPlanSuffix))
			switch {
			case err == nil:
				item.Task.HasPlan, item.Task.Plan = true, strings.ReplaceAll(string(plan), "\r\n", "\n")
			case !errors.Is(err, os.ErrNotExist):
				return nil, nil, nil, fmt.Errorf("read draft plan file %s/%s%s: %w", layer, stem, planPlanSuffix, err)
			}
		}
		if (item.Kind == PlanKindDecision || item.Kind == PlanKindTask) && !planLocalNamePattern.MatchString(stem) {
			item.Invalid = fmt.Errorf("draft-local name %q must match [a-z0-9][a-z0-9-]*", stem)
		}
		if item.Invalid != nil {
			diagnostics = append(diagnostics, PlanDiagnostic{ItemID: item.ID, Rule: planRuleLayout, Reason: fmt.Sprintf("%s: %v", item.Path, item.Invalid)})
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	sort.Strings(orphans)
	return items, orphans, diagnostics, nil
}

// splitPlanFrontMatter separates a `---` delimited YAML front matter block
// from the text after it. CRLF is normalized to LF first.
func splitPlanFrontMatter(data []byte) (frontMatter string, body string, present bool, err error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return "", text, false, nil
	}
	rest := text[len("---\n"):]
	if strings.HasPrefix(rest, "---\n") || rest == "---" {
		return "", strings.TrimPrefix(strings.TrimPrefix(rest, "---"), "\n"), true, nil
	}
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		if strings.HasSuffix(rest, "\n---") {
			return rest[:len(rest)-len("\n---")], "", true, nil
		}
		return "", "", true, fmt.Errorf("front matter opened with --- is not closed by a --- line")
	}
	return rest[:end], rest[end+len("\n---\n"):], true, nil
}

func decodePlanYAML(text string, target any) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	decoder := yaml.NewDecoder(strings.NewReader(text))
	decoder.KnownFields(true)
	if err := decoder.Decode(target); err != nil {
		return err
	}
	// Only a clean end of input ends the item. A malformed or additional
	// document after the first is a parse failure, never a silently
	// shortened item.
	var extra yaml.Node
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("trailing YAML document: %w", err)
	}
	return fmt.Errorf("holds more than one YAML document")
}

func parsePlanDocumentItem(item *PlanItem, data []byte) error {
	frontMatter, body, present, err := splitPlanFrontMatter(data)
	item.Content = body
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("front matter with mode (create or revise) is required")
	}
	var fields planDocumentFrontMatter
	if err := decodePlanYAML(frontMatter, &fields); err != nil {
		return fmt.Errorf("front matter: %w", err)
	}
	item.Mode, item.Title, item.Category = strings.TrimSpace(fields.Mode), strings.TrimSpace(fields.Title), strings.TrimSpace(fields.Category)
	if fields.BaseVersion != nil {
		item.BaseVersion = *fields.BaseVersion
	}
	switch item.Mode {
	case PlanModeCreate:
		if fields.BaseVersion != nil {
			return fmt.Errorf("base_version applies only to mode: revise")
		}
	case PlanModeRevise:
		if item.Title != "" || item.Category != "" {
			return fmt.Errorf("title and category apply only to a created System Design document")
		}
	default:
		return fmt.Errorf("front matter mode must be create or revise, not %q", fields.Mode)
	}
	if item.Kind == PlanKindRequirement && (item.Title != "" || item.Category != "") {
		return fmt.Errorf("a requirement takes its title from its H1 heading; remove title and category")
	}
	if fields.ParentID.Kind != 0 {
		if item.Kind != PlanKindRequirement {
			return fmt.Errorf("parent_id applies only to a requirement")
		}
		if fields.ParentID.Kind != yaml.ScalarNode || (fields.ParentID.ShortTag() != "!!str" && fields.ParentID.ShortTag() != "!!null") {
			return fmt.Errorf("front matter: parent_id must be one requirement ID, or empty for no parent")
		}
		parent := ""
		if fields.ParentID.ShortTag() == "!!str" {
			parent = strings.TrimSpace(fields.ParentID.Value)
		}
		item.ParentID = &parent
	}
	return parsePlanRequirementMetadata(item, fields)
}

func parsePlanRequirementMetadata(item *PlanItem, fields planDocumentFrontMatter) error {
	format := core.RequirementFormat(strings.TrimSpace(fields.Format))
	if format == "" && fields.LegacyReplacements == nil {
		return nil
	}
	if item.Kind != PlanKindRequirement {
		return fmt.Errorf("format and legacy_replacements apply only to a requirement")
	}
	if format != "" && format != core.RequirementFormatLegacy && format != core.RequirementFormatStory {
		return fmt.Errorf("front matter format must be legacy or story, not %q", fields.Format)
	}
	item.Format = format
	if fields.LegacyReplacements == nil {
		return nil
	}
	item.LegacyReplacements = make([]core.RequirementReplacement, 0, len(fields.LegacyReplacements))
	for _, entry := range fields.LegacyReplacements {
		item.LegacyReplacements = append(item.LegacyReplacements, core.RequirementReplacement{
			SourceID:            strings.TrimSpace(entry.SourceID),
			TargetRequirementID: strings.TrimSpace(entry.TargetRequirementID),
			TargetCriterionID:   strings.TrimSpace(entry.TargetCriterionID),
		})
	}
	// The server stores this order, so the order in the file changes no digest.
	slices.SortStableFunc(item.LegacyReplacements, func(a, b core.RequirementReplacement) int {
		return strings.Compare(a.SourceID, b.SourceID)
	})
	return nil
}

func parsePlanDecisionItem(item *PlanItem, data []byte) error {
	var fields planDecisionFile
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if err := decodePlanYAML(text, &fields); err != nil {
		return fmt.Errorf("decision YAML: %w", err)
	}
	item.Decision = PlanDecisionFields{
		Statement:            strings.TrimSpace(fields.Statement),
		Context:              strings.TrimSpace(fields.Context),
		AlternativesRejected: strings.TrimSpace(fields.AlternativesRejected),
	}
	if fields.Supersedes.Kind != 0 {
		node := fields.Supersedes
		item.Decision.Supersedes = &node
	}
	var err error
	if item.Decision.RequirementIDs, err = planDecisionRequirementIDs(fields.RequirementIDs); err != nil {
		return fmt.Errorf("decision YAML: %w", err)
	}
	if item.Decision.Governs, err = planDecisionGoverns(fields.Governs); err != nil {
		return fmt.Errorf("decision YAML: %w", err)
	}
	return nil
}

// planDecisionRequirementIDs reads a stated requirement_ids list as written.
// The factory's own rules trim and check each ID later.
func planDecisionRequirementIDs(node yaml.Node) ([]string, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("requirement_ids must be a list of requirement document IDs")
	}
	ids := make([]string, 0, len(node.Content))
	for _, entry := range node.Content {
		if entry.Kind != yaml.ScalarNode || entry.ShortTag() != "!!str" {
			return nil, fmt.Errorf("each requirement_ids entry must be one requirement document ID")
		}
		ids = append(ids, entry.Value)
	}
	return ids, nil
}

// planDecisionGoverns reads a stated governs list as written. Each entry is a
// mapping of repository and paths, and any other key is refused, because a
// misspelled key would otherwise drop a link without a word.
func planDecisionGoverns(node yaml.Node) ([]core.GovernedScope, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("governs must be a list of entries with repository and paths")
	}
	scopes := make([]core.GovernedScope, 0, len(node.Content))
	for index, entry := range node.Content {
		if entry.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("governs entry %d must be a mapping with repository and paths", index+1)
		}
		seen := map[string]bool{}
		for key := 0; key+1 < len(entry.Content); key += 2 {
			name := entry.Content[key].Value
			if name != "repository" && name != "paths" {
				return nil, fmt.Errorf("governs entry %d has unknown field %q; use repository and paths", index+1, name)
			}
			if seen[name] {
				return nil, fmt.Errorf("governs entry %d states %s twice", index+1, name)
			}
			seen[name] = true
			value := entry.Content[key+1]
			switch {
			case name == "repository" && (value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str"):
				return nil, fmt.Errorf("governs entry %d: repository must be one repository name", index+1)
			case name == "paths" && value.Kind != yaml.SequenceNode:
				return nil, fmt.Errorf("governs entry %d: paths must be a list of path globs", index+1)
			case name == "paths" && slices.ContainsFunc(value.Content, func(path *yaml.Node) bool {
				return path.Kind != yaml.ScalarNode || path.ShortTag() != "!!str"
			}):
				return nil, fmt.Errorf("governs entry %d: each path must be one path glob", index+1)
			}
		}
		var field planDecisionScopeField
		if err := entry.Decode(&field); err != nil {
			return nil, fmt.Errorf("governs entry %d: %w", index+1, err)
		}
		scopes = append(scopes, core.GovernedScope{Repository: field.Repository, Paths: field.Paths})
	}
	return scopes, nil
}

// planDecisionRecord returns the decision that the factory would record for
// a decision item. An item without link fields is the decision that drafts
// have always sent: it has no summary, and the check validates its text. An
// item with links goes through the factory's own normalization, so check,
// digest, and push judge the links by the server's rules for requirement IDs
// and path globs. The summary is derived from the statement, as the factory
// does for a decision that has none, because the server refuses links
// without one.
func planDecisionRecord(item PlanItem) (core.Decision, error) {
	decision := core.Decision{
		Statement:            item.Decision.Statement,
		Context:              item.Decision.Context,
		AlternativesRejected: item.Decision.AlternativesRejected,
		Origin:               core.DecisionOriginOperator,
	}
	if !item.Decision.linked() {
		return decision, nil
	}
	decision.Summary = core.DecisionSummary(decision.Statement)
	decision.RequirementIDs = slices.Clone(item.Decision.RequirementIDs)
	decision.Governs = slices.Clone(item.Decision.Governs)
	return core.NormalizeDecision(decision)
}

// planGovernsList renders normalized scopes as the decision API's JSON shape.
func planGovernsList(scopes []core.GovernedScope) []any {
	result := make([]any, 0, len(scopes))
	for _, scope := range scopes {
		result = append(result, map[string]any{"repository": scope.Repository, "paths": planStringList(scope.Paths)})
	}
	return result
}

func parsePlanTaskItem(item *PlanItem, data []byte) error {
	frontMatter, body, _, err := splitPlanFrontMatter(data)
	item.Content = body
	if err != nil {
		return err
	}
	var fields planTaskFrontMatter
	if err := decodePlanYAML(frontMatter, &fields); err != nil {
		return fmt.Errorf("front matter: %w", err)
	}
	item.Task = PlanTaskFields{
		Repo:            strings.TrimSpace(fields.Repo),
		BaseBranch:      strings.TrimSpace(fields.BaseBranch),
		DependsOn:       trimPlanList(fields.DependsOn),
		RequirementIDs:  trimPlanList(fields.RequirementIDs),
		SystemDesignIDs: trimPlanList(fields.SystemDesignIDs),
		PlanState:       trimPlanString(fields.PlanState),
		PlanApproval:    fields.PlanApproval,
		PlanBaseCommit:  trimPlanString(fields.PlanBaseCommit),
		MergeApproval:   fields.MergeApproval,
		Crate:           planTaskCrate(fields.Crate),
	}
	if fields.Title.Kind != 0 {
		if fields.Title.Kind != yaml.ScalarNode || fields.Title.ShortTag() != "!!str" {
			return fmt.Errorf("front matter: title must be a string. Put quotes around a number")
		}
		title := strings.TrimSpace(fields.Title.Value)
		item.Task.Title = &title
	}
	if item.Task.PlanReviewSeats, err = planTaskReviewSeats(fields.PlanReviewSeats, fields.ReviewSeats); err != nil {
		return fmt.Errorf("front matter: %w", err)
	}
	if fields.Branch.Kind != 0 {
		if fields.Branch.Kind != yaml.ScalarNode || fields.Branch.ShortTag() != "!!str" {
			return fmt.Errorf("front matter: branch must be a string. Put quotes around a number")
		}
		branch := strings.TrimSpace(fields.Branch.Value)
		item.Task.Branch = &branch
	}
	if fields.Consolidation.Kind != 0 {
		if fields.Consolidation.Kind != yaml.ScalarNode || fields.Consolidation.ShortTag() != "!!bool" {
			return fmt.Errorf("front matter: consolidation must be true or false")
		}
		var consolidation bool
		if err := fields.Consolidation.Decode(&consolidation); err != nil {
			return fmt.Errorf("front matter: consolidation must be true or false")
		}
		item.Task.Consolidation = &consolidation
	}
	return nil
}

// planTaskReviewSeats reads the plan's review seat count from
// plan_review_seats or its alias review_seats. Two fields that agree are one
// count, and two that differ are refused (req-task-plan-state AC-2.7).
func planTaskReviewSeats(canonical, alias yaml.Node) (*int, error) {
	var result *int
	for _, field := range []struct {
		name string
		node yaml.Node
	}{{"plan_review_seats", canonical}, {"review_seats", alias}} {
		if field.node.Kind == 0 {
			continue
		}
		var seats int
		if field.node.Kind != yaml.ScalarNode || field.node.ShortTag() != "!!int" || field.node.Decode(&seats) != nil {
			return nil, fmt.Errorf("%s must be an integer", field.name)
		}
		if result != nil && *result != seats {
			return nil, fmt.Errorf("plan_review_seats %d disagrees with review_seats %d. Keep only plan_review_seats", *result, seats)
		}
		result = &seats
	}
	return result, nil
}

// planTaskCrate returns nil for an omitted crate field, the trimmed value of
// a scalar crate, and a pointer to "" for a null or non-scalar value.
func planTaskCrate(node yaml.Node) *string {
	if node.Kind == 0 {
		return nil
	}
	value := ""
	if node.Kind == yaml.ScalarNode && node.ShortTag() != "!!null" {
		value = strings.TrimSpace(node.Value)
	}
	return &value
}

func trimPlanString(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	return &trimmed
}

func trimPlanList(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, strings.TrimSpace(value))
	}
	return result
}

// planRequirementContent normalizes a requirement item the way the factory
// stores it: CRLF becomes LF and ParseRequirementDocument trims the document
// edges (conveyor:internal/httpapi/requirements.go#operatorRequirementVersion).
func planRequirementContent(content string) (pipeline.RequirementDocument, error) {
	return pipeline.ParseRequirementDocument(strings.ReplaceAll(content, "\r\n", "\n"))
}

// planSupersedes returns the scalar supersedes value; ok is false when the
// node is absent.
func planSupersedes(node *yaml.Node) (value string, ok bool, err error) {
	if node == nil {
		return "", false, nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return "", true, fmt.Errorf("supersedes must name one DEC-n, not a %s", planYAMLKind(node))
	}
	return strings.TrimSpace(node.Value), true, nil
}

func planYAMLKind(node *yaml.Node) string {
	switch {
	case node.Kind == yaml.SequenceNode:
		return "list"
	case node.Kind == yaml.MappingNode:
		return "mapping"
	case node.Tag == "!!null":
		return "null value"
	default:
		return "non-scalar value"
	}
}

// BuildPlanItemRequest is the single source of the request push sends for an
// item (LP-5). Content is normalized with the factory's rules; draft-local IDs
// stay in place; optional task gates appear only when the item states them.
func BuildPlanItemRequest(item PlanItem) (PlanItemRequest, error) {
	if item.Invalid != nil {
		return PlanItemRequest{}, fmt.Errorf("%s: %w", item.ID, item.Invalid)
	}
	switch item.Kind {
	case PlanKindRequirement:
		document, err := planRequirementContent(item.Content)
		if err != nil {
			return PlanItemRequest{}, fmt.Errorf("%s: requirement content: %w", item.ID, err)
		}
		path, body := "/v1/requirements/"+item.ID+"/versions", map[string]any{"content": document.Markdown}
		if item.Mode != PlanModeRevise {
			title, _ := core.DocumentHeadingTitle(document.Markdown)
			path, body = "/v1/requirements", map[string]any{
				"id": item.ID, "title": title, "content": document.Markdown, "origin": string(core.RequirementOriginOperator),
			}
		}
		// parent_id travels only when the item states it, so every other item
		// keeps the request and digest it had before requirement parents.
		if item.ParentID != nil {
			body["parent_id"] = *item.ParentID
		}
		// The format and the replacements follow the same rule.
		if item.Format != "" {
			body["format"] = string(item.Format)
		}
		if item.LegacyReplacements != nil {
			entries := make([]any, 0, len(item.LegacyReplacements))
			for _, entry := range item.LegacyReplacements {
				fields := map[string]any{"source_id": entry.SourceID, "target_requirement_id": entry.TargetRequirementID}
				if entry.TargetCriterionID != "" {
					fields["target_criterion_id"] = entry.TargetCriterionID
				}
				entries = append(entries, fields)
			}
			body["legacy_replacements"] = entries
		}
		return PlanItemRequest{Method: "POST", Path: path, Body: body}, nil
	case PlanKindSystemDesign:
		content := core.NormalizeSystemDesignContent(item.Content)
		if item.Mode == PlanModeRevise {
			return PlanItemRequest{Method: "POST", Path: "/v1/system-designs/" + item.ID + "/versions", Body: map[string]any{"content": content}}, nil
		}
		return PlanItemRequest{Method: "POST", Path: "/v1/system-designs", Body: map[string]any{
			"id": item.ID, "title": item.Title, "category": item.Category, "content": content,
		}}, nil
	case PlanKindDecision:
		body := map[string]any{
			"id":                    item.ID,
			"statement":             item.Decision.Statement,
			"context":               item.Decision.Context,
			"alternatives_rejected": item.Decision.AlternativesRejected,
		}
		supersedes, present, err := planSupersedes(item.Decision.Supersedes)
		if err != nil {
			return PlanItemRequest{}, fmt.Errorf("%s: %w", item.ID, err)
		}
		if present {
			body["supersedes"] = supersedes
		}
		// The summary and links travel only when the item states a link, so
		// every other item keeps the request and digest it had before links.
		// They travel normalized, so equal links give an equal digest.
		if item.Decision.linked() {
			record, err := planDecisionRecord(item)
			if err != nil {
				return PlanItemRequest{}, fmt.Errorf("%s: %w", item.ID, err)
			}
			body["summary"] = record.Summary
			if len(record.RequirementIDs) > 0 {
				body["requirement_ids"] = planStringList(record.RequirementIDs)
			}
			if len(record.Governs) > 0 {
				body["governs"] = planGovernsList(record.Governs)
			}
		}
		return PlanItemRequest{Method: "POST", Path: "/v1/decisions", Body: body}, nil
	case PlanKindTask:
		body := map[string]any{
			"body":              strings.TrimSpace(item.Content),
			"repo":              item.Task.Repo,
			"depends_on":        planStringList(item.Task.DependsOn),
			"requirement_ids":   planStringList(item.Task.RequirementIDs),
			"system_design_ids": planStringList(item.Task.SystemDesignIDs),
		}
		if item.Task.BaseBranch != "" {
			body["base_branch"] = item.Task.BaseBranch
		}
		// title travels only when the front matter states it, so an item
		// without one keeps the request and digest it had before explicit
		// titles, also when its body starts with a heading (DEC-176).
		if item.Task.Title != nil {
			body["title"] = *item.Task.Title
		}
		if state, stated := planTaskPlanState(item.Task); stated {
			body["plan_state"] = state
		}
		if item.Task.MergeApproval != nil {
			body["merge_approval"] = *item.Task.MergeApproval
		}
		// crate_id travels only when the item names a crate, so an item
		// without one keeps the request and digest it had before crates
		// (component-crates invariant 16; req-crates AC-6.4).
		if item.Task.Crate != nil && *item.Task.Crate != "" {
			body["crate_id"] = *item.Task.Crate
		}
		// branch and consolidation travel only when the item states them, so
		// every other item keeps the request and digest it had before them
		// (req-crates AC-7.8; req-task-branch-assignment AC-2.13).
		if item.Task.Branch != nil && *item.Task.Branch != "" {
			body["branch"] = *item.Task.Branch
		}
		if item.Task.Consolidation != nil {
			body["consolidation"] = *item.Task.Consolidation
		}
		// A plan file travels as approved under the operator's approval of
		// this item at the digest that covers it (req-local-planning AC-4.7;
		// req-task-plan-state AC-2.3; component-cli-onboarding invariant 30).
		if item.Task.HasPlan {
			body["plan"] = strings.TrimSpace(item.Task.Plan)
			if item.Task.PlanBaseCommit != nil {
				body["plan_base_commit"] = *item.Task.PlanBaseCommit
			}
			if item.Task.PlanReviewSeats != nil {
				body["plan_review_seats"] = *item.Task.PlanReviewSeats
			}
			body["plan_approved"] = true
		}
		return PlanItemRequest{Method: "POST", Path: "/v1/tasks", Body: body, Multipart: true}, nil
	}
	return PlanItemRequest{}, fmt.Errorf("%s: unknown item kind %q", item.ID, item.Kind)
}

// planTaskPlanState returns the plan state a task item states: plan_state
// as written, else the legacy plan_approval alias, true as needed and false
// as not_required (component-cli-onboarding invariant 27). stated is false
// when the item states neither, so the task takes the workspace default
// (AC-3.7).
func planTaskPlanState(task PlanTaskFields) (state string, stated bool) {
	switch {
	case task.PlanState != nil:
		return *task.PlanState, true
	case task.PlanApproval == nil:
		return "", false
	case *task.PlanApproval:
		return string(core.PlanNeeded), true
	default:
		return string(core.PlanNotRequired), true
	}
}

func planStringList(values []string) []any {
	result := make([]any, 0, len(values))
	for _, value := range values {
		result = append(result, value)
	}
	return result
}

// planItemBaseText returns the base copy as normalized text.
func planItemBaseText(item PlanItem) string {
	return string(bytes.ReplaceAll(item.Base, []byte("\r\n"), []byte("\n")))
}
