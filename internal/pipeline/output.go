// Package pipeline validates the machine-owned outputs that move a task
// through the factory pipeline.
package pipeline

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"gopkg.in/yaml.v3"
)

type Triage struct {
	Class                 string            `json:"class"`
	Route                 string            `json:"route"`
	Summary               string            `json:"summary"`
	Brief                 TriageBrief       `json:"brief"`
	RequirementProposals  []ContextProposal `json:"requirement_proposals"`
	SystemDesignProposals []ContextProposal `json:"system_design_proposals"`
}

// ContextProposal is advisory grounding emitted by triage. Store validation,
// deduplication, and operator confirmation determine whether it becomes task
// authority; parsing it never attaches context directly.
type ContextProposal struct {
	ID            string `json:"id"`
	Justification string `json:"justification"`
}

// TriageBrief frames downstream investigation without becoming normative.
type TriageBrief struct {
	Questions     []string `json:"questions"`
	AffectedAreas []string `json:"affected_areas"`
	Risks         []string `json:"risks"`
}

type Review struct {
	VerificationAssessment  *core.VerificationAssessment        `json:"verification_assessment,omitempty"`
	DocumentationAssessment *core.DocumentationAssessment       `json:"documentation_assessment,omitempty"`
	Verdict                 string                              `json:"verdict"`
	ReasonCode              string                              `json:"reason_code"`
	Summary                 string                              `json:"summary"`
	Feedback                string                              `json:"feedback"`
	RequirementCitations    *core.RequirementCitationAssessment `json:"requirement_citations,omitempty"`
	DoneCriteriaCoverage    *core.DoneCriteriaAssessment        `json:"done_criteria_coverage,omitempty"`
	GovernanceAssessment    *core.GovernanceAssessment          `json:"governance_assessment,omitempty"`
	Findings                []core.ReviewFinding                `json:"findings,omitempty"`
	// DecisionCoverage judges each pending decision that the order delivered.
	// It is separate from the governance assessment, which cites only authority.
	DecisionCoverage []core.DecisionCoverage `json:"decision_coverage,omitempty"`
}

type AcceptanceCriterion struct {
	ID        string `yaml:"id" json:"id"`
	Criterion string `yaml:"criterion" json:"criterion"`
	Verify    string `yaml:"verify" json:"verify"`
	Ref       string `yaml:"ref,omitempty" json:"ref,omitempty"`
}

type DecompositionItem = core.BlueprintDecompositionItem

type Spec struct {
	Markdown      string
	Acceptance    []AcceptanceCriterion
	Decomposition []DecompositionItem
	// ReviewSeats is a plan's planned review seat count, nil when the plan
	// states none (feature-review-seat-minimum RS-3; DEC-135).
	ReviewSeats *int
	// BaseCommit is the full commit ID the plan was read against, empty when
	// the planner stated none (component-work-orders invariant 56;
	// req-task-plan-state REQ-4).
	BaseCommit string
}

// StructuredSpec is the model-owned semantic spec result. Conveyor validates
// this value and owns the canonical machine-block serialization.
type StructuredSpec struct {
	Markdown      string                `json:"markdown"`
	Acceptance    []AcceptanceCriterion `json:"acceptance"`
	Decomposition []DecompositionItem   `json:"decomposition"`
}

// StructuredPlan is the task-scoped execution plan submitted through the
// re-contented spec-stage machinery. Decomposition stays in the wire shape so
// an attempted fan-out receives a precise in-band validation error.
type StructuredPlan struct {
	Markdown      string              `json:"markdown"`
	Decomposition []DecompositionItem `json:"decomposition"`
	// ReviewSeats is the optional planned review seat count; omission and
	// null both mean no count (req-review-gates-evidence AC-2.8;
	// feature-review-seat-minimum RS-3).
	ReviewSeats *int `json:"review_seats,omitempty"`
	// BaseCommit is the planner checkout's HEAD, 40 lowercase hex
	// characters, or empty when none is stated (component-mcp-protocol
	// invariant 40; component-work-orders invariant 56).
	BaseCommit string `json:"base_commit,omitempty"`
}

var (
	acceptanceIDPattern = regexp.MustCompile(`^AC-[1-9][0-9]*$`)
)

func ParseTriage(output string) (Triage, error) {
	var value Triage
	if err := parseJSONFence(output, "triage", &value); err != nil {
		return value, err
	}
	if value.Class != "bug" && value.Class != "feature" && value.Class != "chore" {
		return value, fmt.Errorf("triage class must be bug, feature, or chore")
	}
	switch value.Route {
	case "proceed", "parked":
	default:
		return value, fmt.Errorf("triage route must be proceed or parked")
	}
	if strings.TrimSpace(value.Summary) == "" {
		return value, fmt.Errorf("triage summary is required")
	}
	if value.Brief.Questions == nil {
		value.Brief.Questions = []string{}
	}
	if value.Brief.AffectedAreas == nil {
		value.Brief.AffectedAreas = []string{}
	}
	if value.Brief.Risks == nil {
		value.Brief.Risks = []string{}
	}
	if value.RequirementProposals == nil {
		value.RequirementProposals = []ContextProposal{}
	}
	if value.SystemDesignProposals == nil {
		value.SystemDesignProposals = []ContextProposal{}
	}
	return value, nil
}

func ParseReview(output string) (Review, error) {
	var value Review
	if err := parseJSONFence(output, "review", &value); err != nil {
		return value, err
	}
	return ValidateReview(value)
}

// ValidateReview applies the structured review contract without re-encoding
// caller-provided strings. The MCP submit path relies on this to preserve
// verbatim done-criteria coverage (component-mcp-protocol).
func ValidateReview(value Review) (Review, error) {
	if value.Verdict != "approve" && value.Verdict != "changes_requested" {
		return value, refuseVerdict("verdict_value", "Choose approve or changes_requested.", "review verdict must be approve or changes_requested")
	}
	if strings.TrimSpace(value.ReasonCode) == "" || strings.TrimSpace(value.Summary) == "" {
		return value, refuseVerdict("verdict_reason", "Supply reason_code and summary.", "review reason_code and summary are required")
	}
	if value.Verdict == "changes_requested" && strings.TrimSpace(value.Feedback) == "" {
		return value, refuseVerdict("verdict_feedback", "Explain the requested changes in feedback.", "review feedback is required when changes are requested")
	}
	if value.RequirementCitations != nil {
		value.RequirementCitations.CitedIDs = nonNilStrings(value.RequirementCitations.CitedIDs)
		value.RequirementCitations.UnknownIDs = nonNilStrings(value.RequirementCitations.UnknownIDs)
		value.RequirementCitations.UnservedIDs = nonNilStrings(value.RequirementCitations.UnservedIDs)
		value.RequirementCitations.Conflicts = nonNilStrings(value.RequirementCitations.Conflicts)
	}
	if value.DoneCriteriaCoverage != nil {
		value.DoneCriteriaCoverage.Satisfied = nonNilStrings(value.DoneCriteriaCoverage.Satisfied)
		value.DoneCriteriaCoverage.Unsatisfied = nonNilStrings(value.DoneCriteriaCoverage.Unsatisfied)
		value.DoneCriteriaCoverage.Unverified = nonNilStrings(value.DoneCriteriaCoverage.Unverified)
		value.DoneCriteriaCoverage.Conflicts = nonNilStrings(value.DoneCriteriaCoverage.Conflicts)
	}
	if value.GovernanceAssessment != nil {
		if err := core.NormalizeGovernanceAssessment(value.GovernanceAssessment); err != nil {
			return value, err
		}
	}
	if err := core.NormalizeDocumentationAssessment(value.DocumentationAssessment); err != nil {
		return value, err
	}
	normalizedFindings, err := core.NormalizeReviewFindings(value.Findings)
	if err != nil {
		return value, err
	}
	value.Findings = normalizedFindings
	hasBlocking := false
	for _, f := range value.Findings {
		if f.Severity.IsBlocking() {
			hasBlocking = true
			break
		}
	}
	if value.Verdict == "changes_requested" && !hasBlocking {
		return value, core.BlockingFindingRequired()
	}
	if value.Verdict == "approve" && hasBlocking {
		return value, core.ApprovalBlocked()
	}
	return value, nil
}

var planHeadingPattern = regexp.MustCompile(`(?im)^#{1,6}[ \t]+([^\r\n#]+?)[ \t]*#*[ \t]*$`)

// ParsePlan validates a Markdown execution plan without introducing a second
// document lifecycle. Plans are stored as ordinary spec versions until the
// later retirement slice renames the persistence model. No path reads a risk
// tier from a plan: a plan states no tier, and a line such as `Risk tier:` is
// ordinary plan text, however it is written or placed
// (req-risk-based-review REQ-4; component-risk-review invariant 8).
//
// A newly submitted plan must also open with a nonblank What changes section
// for the person who approves it (req-readable-agent-text AC-2.4; DEC-186(6)).
// That check runs after the five structure checks, so an incomplete plan keeps
// its earlier refusal. ParseStoredPlan does not apply it, so a plan version
// recorded before the rule stays readable.
func ParsePlan(markdown string, decomposition []DecompositionItem) (Spec, error) {
	spec, err := parsePlanStructure(markdown, decomposition)
	if err != nil {
		return Spec{}, err
	}
	if err = requirePlanWhatChanges(spec.Markdown); err != nil {
		return Spec{}, err
	}
	return spec, nil
}

// ParseStoredPlan reads a recorded plan version with the five structure rules
// that ParsePlan applies, without the What changes rule for new plans, so
// recorded versions stay readable and keep their meaning as plans
// (req-readable-agent-text AC-2.4).
func ParseStoredPlan(markdown string) (Spec, error) {
	return parsePlanStructure(markdown, nil)
}

// planWhatChangesHeading is the normalized name of the section that opens a
// new plan (req-readable-agent-text AC-2.4; DEC-186(6)).
const planWhatChangesHeading = "what changes"

// normalizePlanHeading lowercases a heading name, reads a hyphen as a space,
// and collapses runs of white space, as every plan heading rule does.
func normalizePlanHeading(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "-", " ")
	return strings.Join(strings.Fields(name), " ")
}

// requirePlanWhatChanges refuses normalized plan Markdown whose first heading
// is not What changes, or whose What changes section holds no text before the
// next heading. It does not judge the prose: a plain-English finding is
// advice (req-readable-agent-text AC-2.5; DEC-186(7)).
func requirePlanWhatChanges(markdown string) error {
	matches := planHeadingPattern.FindAllStringSubmatchIndex(markdown, -1)
	if len(matches) == 0 || normalizePlanHeading(markdown[matches[0][2]:matches[0][3]]) != planWhatChangesHeading {
		return refusePlan("plan_heading", "Start the plan with a What changes heading.", "plan requires a recognizable What changes heading as its first heading: start the plan with \"## What changes\" and say what will be different when the task is done")
	}
	end := len(markdown)
	if len(matches) > 1 {
		end = matches[1][0]
	}
	if strings.TrimSpace(markdown[matches[0][1]:end]) == "" {
		return fmt.Errorf("plan What changes section is empty: say what will be different when the task is done")
	}
	return nil
}

func parsePlanStructure(markdown string, decomposition []DecompositionItem) (Spec, error) {
	// CRLF line endings read as LF, so a plan saved by any editor parses the
	// same way (component-plan-state invariant 2; component-cli-onboarding
	// invariant 27).
	markdown = strings.TrimSpace(strings.ReplaceAll(markdown, "\r\n", "\n"))
	if markdown == "" {
		return Spec{}, refusePlan("plan_empty", "Supply the plan Markdown.", "plan markdown is required")
	}
	if len(decomposition) != 0 {
		return Spec{}, refusePlan("plan_decomposition", "Send an empty decomposition.", "plans cannot contain a decomposition; report oversized scope through progress/check-in instead")
	}
	for _, line := range strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") && strings.Contains(strings.ToLower(trimmed), "conveyor:") {
			return Spec{}, refusePlan("plan_machine_fence", "Remove the conveyor: machine fence from the plan.", "plans cannot contain conveyor: machine fences")
		}
	}
	headings := map[string]bool{}
	for _, match := range planHeadingPattern.FindAllStringSubmatch(markdown, -1) {
		switch normalizePlanHeading(match[1]) {
		case "approach":
			headings["approach"] = true
		case "files touched", "files to touch":
			headings["files"] = true
		case "ordering":
			headings["ordering"] = true
		case "risks":
			headings["risks"] = true
		case "done criteria", "definition of done":
			headings["done criteria"] = true
		}
	}
	for _, required := range []string{"approach", "files", "ordering", "risks", "done criteria"} {
		if !headings[required] {
			return Spec{}, refusePlan("plan_heading", fmt.Sprintf("Add a %s heading to the plan.", required), "plan requires a recognizable %s heading", required)
		}
	}
	return Spec{Markdown: markdown, Acceptance: []AcceptanceCriterion{}, Decomposition: []DecompositionItem{}}, nil
}

// StructuredPlanSchema is the only model-output contract for newly dispatched
// plan-stage work after the Phase 8.3 retirement flip.
func StructuredPlanSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"markdown": map[string]any{"type": "string", "minLength": 1},
			"decomposition": map[string]any{
				"type": "array", "maxItems": 0,
				"items": map[string]any{"type": "object"},
			},
			// Strict JSON-schema output requires every property in required,
			// so the optional count is nullable rather than omitted
			// (feature-review-seat-minimum RS-3).
			"review_seats": map[string]any{"type": []string{"integer", "null"}, "minimum": 1},
		},
		"required": []string{"markdown", "decomposition", "review_seats"},
	}
}

// ValidatePlanReviewSeats refuses a supplied planned review seat count below
// 1; nil means the plan states no count (feature-review-seat-minimum RS-3).
func ValidatePlanReviewSeats(seats *int) error {
	if seats != nil && *seats < 1 {
		return refusePlan("plan_seats", "Set review_seats to 1 or more, or omit it.", "plan review_seats must be at least 1")
	}
	return nil
}

// ParseStructuredPlan validates a structured plan and carries its optional
// planned review seat count into the returned Spec as a copy
// (req-review-gates-evidence AC-2.8; feature-review-seat-minimum RS-3).
func ParseStructuredPlan(value StructuredPlan) (Spec, error) {
	result, err := ParsePlan(value.Markdown, value.Decomposition)
	if err != nil {
		return Spec{}, err
	}
	if err = ValidatePlanReviewSeats(value.ReviewSeats); err != nil {
		return Spec{}, err
	}
	if value.ReviewSeats != nil {
		seats := *value.ReviewSeats
		result.ReviewSeats = &seats
	}
	if err = ValidatePlanBaseCommit(value.BaseCommit); err != nil {
		return Spec{}, err
	}
	result.BaseCommit = value.BaseCommit
	return result, nil
}

// ValidatePlanBaseCommit refuses a stated plan base commit that is not 40
// lowercase hex characters. An empty value states none. The refusal is an
// in-band plan validation error, so the plan order stays claimed and no
// version is recorded (component-work-orders invariant 56;
// component-mcp-protocol invariant 40).
func ValidatePlanBaseCommit(commit string) error {
	if commit == "" || core.ValidPlanBaseCommit(commit) {
		return nil
	}
	return refusePlan("plan_base", "Supply the full HEAD commit of the checkout: 40 lowercase hex characters.", "plan base_commit must be the checkout's full HEAD commit: 40 lowercase hex characters")
}

func RenderStructuredPlan(output string) (Spec, error) {
	var value StructuredPlan
	decoder := json.NewDecoder(strings.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return Spec{}, fmt.Errorf("structured plan: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return Spec{}, fmt.Errorf("structured plan contains more than one JSON value")
		}
		return Spec{}, fmt.Errorf("structured plan has trailing data: %w", err)
	}
	return ParseStructuredPlan(value)
}

// PlanDoneCriteria returns the done-criteria section, including its heading,
// for review prompt rendering. The same heading rules as ParsePlan apply.
func PlanDoneCriteria(markdown string) (string, bool) {
	markdown = strings.ReplaceAll(markdown, "\r\n", "\n")
	matches := planHeadingPattern.FindAllStringSubmatchIndex(markdown, -1)
	for i, match := range matches {
		name := strings.ToLower(strings.TrimSpace(markdown[match[2]:match[3]]))
		name = strings.Join(strings.Fields(strings.ReplaceAll(name, "-", " ")), " ")
		if name != "done criteria" && name != "definition of done" {
			continue
		}
		end := len(markdown)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		return strings.TrimSpace(markdown[match[0]:end]), true
	}
	return "", false
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func ParseSpec(output string) (Spec, error) {
	markdown := strings.TrimSpace(output)
	if !strings.Contains(markdown, "## Intent") || !strings.Contains(markdown, "## Non-goals") {
		return Spec{}, fmt.Errorf("spec requires Intent and Non-goals sections")
	}
	acceptanceBlocks := fences(markdown, "acceptance")
	if len(acceptanceBlocks) == 0 {
		return Spec{}, missingSpecFenceError(markdown, "acceptance")
	}
	if len(acceptanceBlocks) != 1 {
		return Spec{}, fmt.Errorf("spec requires exactly one conveyor:acceptance block; found %d", len(acceptanceBlocks))
	}
	var acceptance []AcceptanceCriterion
	if err := decodeYAMLList(acceptanceBlocks[0], &acceptance); err != nil {
		return Spec{}, fmt.Errorf("acceptance block: %w", err)
	}
	if err := validateAcceptance(acceptance); err != nil {
		return Spec{}, err
	}
	decomposition := []DecompositionItem{}
	decompositionBlocks := fences(markdown, "decomposition")
	if len(decompositionBlocks) > 1 {
		return Spec{}, fmt.Errorf("spec permits at most one conveyor:decomposition block; found %d", len(decompositionBlocks))
	}
	if len(decompositionBlocks) == 1 {
		if err := decodeYAMLList(decompositionBlocks[0], &decomposition); err != nil {
			return Spec{}, fmt.Errorf("decomposition block: %w", err)
		}
		if err := core.ValidateBlueprintDecomposition(decomposition); err != nil {
			return Spec{}, err
		}
	}
	return Spec{Markdown: markdown, Acceptance: acceptance, Decomposition: decomposition}, nil
}

// RenderStructuredSpec validates typed model output, renders exact fenced YAML
// blocks, and then re-parses the document through ParseSpec as the final
// invariant. Model-authored machine fences are rejected rather than repaired.
func RenderStructuredSpec(output string) (Spec, error) {
	var value StructuredSpec
	decoder := json.NewDecoder(strings.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return Spec{}, fmt.Errorf("structured spec output must match the required object shape: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return Spec{}, fmt.Errorf("structured spec output contains more than one JSON value")
		}
		return Spec{}, fmt.Errorf("structured spec output has trailing data: %w", err)
	}
	markdown := strings.TrimSpace(value.Markdown)
	if !strings.Contains(markdown, "## Intent") || !strings.Contains(markdown, "## Non-goals") {
		return Spec{}, fmt.Errorf("structured spec markdown requires Intent and Non-goals sections")
	}
	if machineFenceNearMiss(markdown, "acceptance") != "" || machineFenceNearMiss(markdown, "decomposition") != "" {
		return Spec{}, fmt.Errorf("structured spec markdown must not contain model-authored conveyor machine fences; Conveyor serializes them")
	}
	if err := validateAcceptance(value.Acceptance); err != nil {
		return Spec{}, err
	}
	if err := core.ValidateBlueprintDecomposition(value.Decomposition); err != nil {
		return Spec{}, err
	}
	acceptanceYAML, err := yaml.Marshal(value.Acceptance)
	if err != nil {
		return Spec{}, fmt.Errorf("render acceptance block: %w", err)
	}
	var rendered strings.Builder
	rendered.WriteString(markdown)
	rendered.WriteString("\n\n```conveyor:acceptance\n")
	rendered.Write(acceptanceYAML)
	rendered.WriteString("```")
	if len(value.Decomposition) != 0 {
		decompositionYAML, marshalErr := yaml.Marshal(value.Decomposition)
		if marshalErr != nil {
			return Spec{}, fmt.Errorf("render decomposition block: %w", marshalErr)
		}
		rendered.WriteString("\n\n```conveyor:decomposition\n")
		rendered.Write(decompositionYAML)
		rendered.WriteString("```")
	}
	parsed, err := ParseSpec(rendered.String())
	if err != nil {
		return Spec{}, fmt.Errorf("Conveyor-rendered spec failed canonical ParseSpec validation: %w", err)
	}
	return parsed, nil
}

func validateAcceptance(acceptance []AcceptanceCriterion) error {
	if len(acceptance) == 0 {
		return fmt.Errorf("acceptance must be a non-empty list")
	}
	seen := map[string]bool{}
	for index, criterion := range acceptance {
		if !acceptanceIDPattern.MatchString(criterion.ID) {
			return fmt.Errorf("acceptance item %d has invalid id %q; want AC-n", index+1, criterion.ID)
		}
		if seen[criterion.ID] {
			return fmt.Errorf("acceptance contains duplicate id %q", criterion.ID)
		}
		seen[criterion.ID] = true
		if strings.TrimSpace(criterion.Criterion) == "" {
			return fmt.Errorf("acceptance criterion %s has an empty criterion", criterion.ID)
		}
		switch criterion.Verify {
		case "test", "playwright", "computer-use", "human":
		default:
			return fmt.Errorf("acceptance criterion %s has invalid verify value %q; want test, playwright, computer-use, or human", criterion.ID, criterion.Verify)
		}
	}
	return nil
}

func decodeYAMLList(raw string, destination any) error {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &document); err != nil {
		return err
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.SequenceNode {
		if len(document.Content) != 0 && document.Content[0].Kind == yaml.MappingNode && len(document.Content[0].Content) != 0 {
			return fmt.Errorf("must be a top-level YAML list; wrapper key %q is not allowed", document.Content[0].Content[0].Value)
		}
		return fmt.Errorf("must be a top-level YAML list")
	}
	if err := document.Content[0].Decode(destination); err != nil {
		return err
	}
	return nil
}

func missingSpecFenceError(markdown, kind string) error {
	if opening := machineFenceNearMiss(markdown, kind); opening != "" {
		return fmt.Errorf("spec requires exact ```conveyor:%s fence; rejected near-miss opening %q", kind, opening)
	}
	return fmt.Errorf("spec requires one conveyor:%s block", kind)
}

func machineFenceNearMiss(output, kind string) string {
	needle := "conveyor:" + kind
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") && strings.Contains(trimmed, needle) {
			return trimmed
		}
	}
	return ""
}

func parseJSONFence(output, kind string, destination any) error {
	raw, ok := fence(output, kind)
	if !ok {
		return fmt.Errorf("missing conveyor:%s fenced block", kind)
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("conveyor:%s block: %w", kind, err)
	}
	return nil
}

func fence(output, kind string) (string, bool) {
	marker := "```conveyor:" + kind
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	for index, line := range lines {
		opener := strings.TrimSpace(line)
		opener = strings.TrimPrefix(opener, "\ufeff")
		opener = strings.TrimSpace(opener)
		if !strings.HasPrefix(opener, marker) {
			continue
		}
		return strings.Join(lines[index+1:], "\n"), true
	}
	return "", false
}

func fences(output, kind string) []string {
	marker := "```conveyor:" + kind
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	blocks := []string{}
	for index := 0; index < len(lines); index++ {
		if lines[index] != marker {
			continue
		}
		start := index + 1
		for index = start; index < len(lines); index++ {
			if lines[index] == "```" {
				blocks = append(blocks, strings.TrimSpace(strings.Join(lines[start:index], "\n")))
				break
			}
		}
	}
	return blocks
}

// refuseVerdict is a refused review verdict that the calling agent corrects.
// Its message is the text the error had before.
func refuseVerdict(code, step, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return core.RefuseInput(err, code, err.Error(), core.RefusalUnchangedVerdict, step)
}

// refusePlan is a refused plan submission that the calling agent corrects.
// Its message is the text the error had before, and the claim stays in place
// (component-work-orders invariant 56).
func refusePlan(code, step, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return core.RefuseInput(err, code, err.Error(), core.RefusalUnchangedPlan, step)
}
