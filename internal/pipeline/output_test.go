package pipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestParseTriageAndReview(t *testing.T) {
	triage, err := ParseTriage("```conveyor:triage\n{\"class\":\"feature\",\"route\":\"proceed\",\"summary\":\"Ready for policy routing.\"}\n```")
	if err != nil || triage.Route != "proceed" {
		t.Fatalf("triage=%+v err=%v", triage, err)
	}
	review, err := ParseReview("```conveyor:review\n{\"verdict\":\"changes_requested\",\"reason_code\":\"scope-creep\",\"summary\":\"Extra refactor\",\"feedback\":\"Remove it.\",\"findings\":[{\"severity\":\"p2\",\"problem\":\"Extra refactor\",\"requested_fix\":\"Remove it.\"}]}\n```")
	if err != nil || review.ReasonCode != "scope-creep" {
		t.Fatalf("review=%+v err=%v", review, err)
	}
}

func TestValidateReviewFindingsGating(t *testing.T) {
	t.Parallel()
	if _, err := ValidateReview(Review{
		Verdict:    "changes_requested",
		ReasonCode: "tests",
		Summary:    "missing",
		Feedback:   "add test",
	}); err == nil {
		t.Fatal("expected changes_requested without p1/p2 finding to be refused")
	}
	if _, err := ValidateReview(Review{
		Verdict:    "changes_requested",
		ReasonCode: "tests",
		Summary:    "advisory only",
		Feedback:   "nit",
		Findings: []core.ReviewFinding{{
			Severity:     core.FindingSeverityP3,
			Problem:      "naming nit",
			RequestedFix: "rename var",
		}},
	}); err == nil {
		t.Fatal("expected changes_requested with only p3 finding to be refused")
	}
	if _, err := ValidateReview(Review{
		Verdict:    "approve",
		ReasonCode: "approved",
		Summary:    "blocking attached",
		Findings: []core.ReviewFinding{{
			Severity:     core.FindingSeverityP2,
			Problem:      "bug",
			RequestedFix: "fix bug",
		}},
	}); err == nil {
		t.Fatal("expected approve with p2 finding to be refused")
	}
	approvedWithAdvisory, err := ValidateReview(Review{
		Verdict:    "approve",
		ReasonCode: "approved",
		Summary:    "looks good with advisory",
		Findings: []core.ReviewFinding{{
			Severity:     core.FindingSeverityP4,
			Problem:      "style nit",
			RequestedFix: "optional cleanup",
		}},
	})
	if err != nil || len(approvedWithAdvisory.Findings) != 1 {
		t.Fatalf("expected approve with p4 advisory to succeed, got err=%v findings=%v", err, approvedWithAdvisory.Findings)
	}
	if _, err := ValidateReview(Review{
		Verdict:    "changes_requested",
		ReasonCode: "reopen",
		Summary:    "reopened without evidence",
		Feedback:   "still broken",
		Findings: []core.ReviewFinding{{
			Severity:         core.FindingSeverityP1,
			Problem:          "still broken",
			RequestedFix:     "fix it",
			ReopensFindingID: "F-1-1-1",
		}},
	}); err == nil {
		t.Fatal("expected reopens_finding_id without reopen_evidence to be refused")
	}
}

func TestParseReviewPreservesFencedDoneCriteria(t *testing.T) {
	t.Parallel()
	criteria := []string{
		"Run the formatter:\n```go\nfmt.Println(\"ok\")\n```",
		"Preserve the marker:\n````text\nbody\n````",
	}
	encoded, err := json.Marshal(map[string]any{
		"verdict":     "approve",
		"reason_code": "approved",
		"summary":     "fenced criteria pass",
		"feedback":    "",
		"done_criteria_coverage": map[string]any{
			"applicable":  true,
			"summary":     "all criteria satisfied",
			"satisfied":   criteria,
			"unsatisfied": []string{},
			"unverified":  []string{},
			"conflicts":   []string{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "\\n") {
		t.Fatalf("JSON did not contain an escaped newline: %s", encoded)
	}
	review, err := ParseReview("```conveyor:review\n" + string(encoded) + "\n```")
	if err != nil {
		t.Fatal(err)
	}
	if review.DoneCriteriaCoverage == nil {
		t.Fatal("done criteria coverage was not decoded")
	}
	if len(review.DoneCriteriaCoverage.Satisfied) != len(criteria) {
		t.Fatalf("satisfied=%v, want %v", review.DoneCriteriaCoverage.Satisfied, criteria)
	}
	for index, want := range criteria {
		if got := review.DoneCriteriaCoverage.Satisfied[index]; got != want {
			t.Errorf("satisfied[%d]=%q, want %q", index, got, want)
		}
	}
}

func TestParseJSONFenceCompatibility(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		opener string
		closer string
	}{
		{name: "trailing whitespace", opener: "```conveyor:%s \t", closer: "```"},
		{name: "two-space indentation", opener: "  ```conveyor:%s", closer: "\n``` trailing text"},
		{name: "four-space indentation", opener: "    ```conveyor:%s", closer: "\n````"},
		{name: "text after marker", opener: "```conveyor:%s metadata", closer: "\n```"},
		{name: "BOM prefix", opener: "\ufeff```conveyor:%s", closer: "\n````"},
	}
	for _, kind := range []string{"review", "triage"} {
		for _, testCase := range cases {
			t.Run(kind+"/"+testCase.name, func(t *testing.T) {
				var body string
				if kind == "review" {
					body = `{"verdict":"approve","reason_code":"approved","summary":"passes","feedback":""}`
				} else {
					body = `{"class":"feature","route":"proceed","summary":"passes"}`
				}
				input := strings.Replace(testCase.opener, "%s", kind, 1) + "\n" + body + testCase.closer
				if kind == "review" {
					if _, err := ParseReview(input); err != nil {
						t.Fatalf("ParseReview: %v", err)
					}
				} else if _, err := ParseTriage(input); err != nil {
					t.Fatalf("ParseTriage: %v", err)
				}
			})
		}
	}
}

func TestParseReviewNormalizesRequirementCitationLists(t *testing.T) {
	t.Parallel()
	review, err := ParseReview("```conveyor:review\n{\"verdict\":\"approve\",\"reason_code\":\"approved\",\"summary\":\"passes\",\"feedback\":\"\",\"requirement_citations\":{\"applicable\":true}}\n```")
	if err != nil {
		t.Fatal(err)
	}
	assessment := review.RequirementCitations
	if assessment == nil || assessment.CitedIDs == nil || assessment.UnknownIDs == nil || assessment.UnservedIDs == nil || assessment.Conflicts == nil {
		t.Fatalf("assessment lists were not normalized: %+v", assessment)
	}
}

func TestParsePlanValidatesShapeAndExtractsDoneCriteria(t *testing.T) {
	t.Parallel()
	valid := "## What changes\nAgents can use both plan tool names.\n\n## Approach\nUse the current lifecycle.\n\n## Files touched\n- internal/httpapi/mcp.go\n\n## Ordering\n1. Validate.\n\n## Risks\n- Event drift.\n\n## Done criteria\n- Both tool names work.\n"
	parsed, err := ParsePlan(valid, []DecompositionItem{})
	if err != nil || parsed.Markdown != strings.TrimSpace(valid) || len(parsed.Acceptance) != 0 || len(parsed.Decomposition) != 0 {
		t.Fatalf("plan=%+v err=%v", parsed, err)
	}
	done, ok := PlanDoneCriteria(parsed.Markdown)
	if !ok || !strings.Contains(done, "Both tool names work") {
		t.Fatalf("done=%q ok=%t", done, ok)
	}
	for name, input := range map[string]struct {
		markdown string
		decomp   []DecompositionItem
	}{
		"missing done criteria": {markdown: strings.Replace(valid, "## Done criteria", "## Results", 1)},
		"machine fence":         {markdown: valid + "\n```conveyor:acceptance\n[]\n```"},
		"decomposition":         {markdown: valid, decomp: []DecompositionItem{{ID: "SUB-1", Repo: "api", Summary: "fan out"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, parseErr := ParsePlan(input.markdown, input.decomp); parseErr == nil {
				t.Fatal("invalid plan succeeded")
			}
		})
	}
}

// TestParsePlanRequiresWhatChangesOnlyForNewPlans proves that a new plan must
// open with a nonblank What changes section, that the refusal names the
// section, and that a recorded five-section plan still reads through
// ParseStoredPlan (req-readable-agent-text AC-2.4; DEC-186(6)).
func TestParsePlanRequiresWhatChangesOnlyForNewPlans(t *testing.T) {
	t.Parallel()
	const fiveSections = "## Approach\nUse the current lifecycle.\n\n## Files touched\n- internal/httpapi/mcp.go\n\n## Ordering\n1. Validate.\n\n## Risks\n- Event drift.\n\n## Done criteria\n- Both tool names work.\n"
	const opening = "## What changes\nAgents can use both plan tool names.\n\n"
	for _, tc := range []struct {
		name    string
		plan    string
		refusal string
	}{
		{name: "opening section", plan: opening + fiveSections},
		{name: "level one heading", plan: "# What changes\nPeople see the change.\n\n" + fiveSections},
		{name: "heading spacing and case", plan: "##   what   CHANGES  ##\nPeople see the change.\n\n" + fiveSections},
		{name: "hyphenated heading", plan: "## What-changes\nPeople see the change.\n\n" + fiveSections},
		{name: "preamble before the opening", plan: "Short note.\n\n" + opening + fiveSections},
		{name: "leading white space", plan: "\n\n  \n" + opening + fiveSections},
		{name: "crlf line endings", plan: strings.ReplaceAll(opening+fiveSections, "\n", "\r\n")},
		{name: "later extra heading", plan: opening + fiveSections + "\n## Notes\nMore detail.\n"},
		{name: "later second what changes", plan: opening + fiveSections + "\n## What changes\nRepeated.\n"},
		{name: "five sections only", plan: fiveSections, refusal: "What changes heading"},
		{name: "prior title", plan: "# Plan\n\n" + opening + fiveSections, refusal: "What changes heading"},
		{name: "misplaced section", plan: strings.Replace(fiveSections, "## Done criteria", opening+"## Done criteria", 1), refusal: "What changes heading"},
		{name: "blank section", plan: "## What changes\n\n   \n" + fiveSections, refusal: "What changes section is empty"},
		{name: "blank crlf section", plan: strings.ReplaceAll("## What changes\n\n"+fiveSections, "\n", "\r\n"), refusal: "What changes section is empty"},
		{name: "incomplete plan keeps earlier refusal", plan: opening + strings.Replace(fiveSections, "## Risks", "## Hazards", 1), refusal: "recognizable risks heading"},
		{name: "incomplete plan without opening", plan: strings.Replace(fiveSections, "## Risks", "## Hazards", 1), refusal: "recognizable risks heading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePlan(tc.plan, nil)
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("ParsePlan() error = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("ParsePlan() error = %v, want %q", err, tc.refusal)
			}
			if strings.Contains(tc.refusal, "What changes") && !strings.Contains(err.Error(), "say what will be different") {
				t.Fatalf("ParsePlan() refusal %q does not tell the author what to add", err)
			}
			if _, structured := RenderStructuredPlan(`{"markdown":` + jsonString(tc.plan) + `,"decomposition":[]}`); (structured == nil) != (err == nil) {
				t.Fatalf("RenderStructuredPlan() error = %v, ParsePlan() error = %v", structured, err)
			}
		})
	}
	// The same recorded five-section text reads as a plan but is refused as
	// a new submission.
	stored, err := ParseStoredPlan(fiveSections)
	if err != nil || stored.Markdown != strings.TrimSpace(fiveSections) {
		t.Fatalf("ParseStoredPlan() = %+v, %v", stored, err)
	}
	if _, err = ParsePlan(fiveSections, nil); err == nil || !strings.Contains(err.Error(), "What changes") {
		t.Fatalf("ParsePlan() error = %v, want a refusal that names What changes", err)
	}
	if done, ok := PlanDoneCriteria(fiveSections); !ok || !strings.Contains(done, "Both tool names work") {
		t.Fatalf("PlanDoneCriteria() = %q, %t", done, ok)
	}
}

func TestParseTriageTakesContextProposalsAndRejectsRetiredSuggestionFields(t *testing.T) {
	t.Parallel()
	triage, err := ParseTriage("```conveyor:triage\n{\"class\":\"feature\",\"route\":\"proceed\",\"summary\":\"Serves existing intent.\",\"requirement_proposals\":[{\"id\":\"req-1\",\"justification\":\"REQ-1 governs retries.\"}],\"system_design_proposals\":[{\"id\":\"design-runtime\",\"justification\":\"The body governs dispatch.\"}]}\n```")
	if err != nil || len(triage.RequirementProposals) != 1 || triage.RequirementProposals[0].ID != "req-1" || len(triage.SystemDesignProposals) != 1 {
		t.Fatalf("triage=%+v err=%v", triage, err)
	}
	// requirement_id and feature_id are retired. The
	// parser disallows unknown fields precisely so a model still emitting the
	// old key fails loudly instead of having its proposal silently dropped.
	for _, field := range []string{"feature_id", "requirement_id"} {
		input := "```conveyor:triage\n{\"class\":\"feature\",\"route\":\"proceed\",\"summary\":\"Serves existing intent.\",\"" + field + "\":\"old\"}\n```"
		if _, err := ParseTriage(input); err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("retired %s error = %v", field, err)
		}
	}
}

func TestParseTriageRejectsRetiredRoutes(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"implement", "spec", "human"} {
		t.Run(route, func(t *testing.T) {
			input := "```conveyor:triage\n{\"class\":\"feature\",\"route\":\"" + route + "\",\"summary\":\"Retired route.\"}\n```"
			if _, err := ParseTriage(input); err == nil || !strings.Contains(err.Error(), "proceed or parked") {
				t.Fatalf("route %q error = %v", route, err)
			}
		})
	}
}

func TestParseSpecValidatesMachineBlocks(t *testing.T) {
	valid := `# Change

## Intent
Ship it.

## Non-goals
Unrelated work.

` + "```conveyor:acceptance\n- id: AC-1\n  criterion: Tests pass\n  verify: test\n  ref: ./...\n```" + `

` + "```conveyor:decomposition\n- id: SUB-1\n  repo: api\n  summary: Add the contract\n  depends_on: []\n```"
	parsed, err := ParseSpec(valid)
	if err != nil || len(parsed.Acceptance) != 1 || len(parsed.Decomposition) != 1 {
		t.Fatalf("parsed=%+v err=%v", parsed, err)
	}
	invalid := `# Change

## Intent
Ship it.

## Non-goals
Nothing.

` + "```conveyor:acceptance\n- id: AC-1\n  criterion: Tests pass\n  verify: test\n```" + `

` + "```conveyor:decomposition\n- id: SUB-1\n  repo: api\n  summary: Add it\n  depends_on: [SUB-404]\n```"
	if _, err := ParseSpec(invalid); err == nil {
		t.Fatal("accepted an unknown decomposition dependency")
	}
}

func TestParseSpecTreatsMermaidAndOtherFencesAsOrdinaryProse(t *testing.T) {
	document := "## Intent\n\n```mermaid\nthis is deliberately malformed\n```\n\n```go\nfunc example() {}\n```\n\n## Non-goals\n\nNone.\n\n```conveyor:acceptance\n- id: AC-1\n  criterion: Works\n  verify: test\n```"
	if _, err := ParseSpec(document); err != nil {
		t.Fatalf("ordinary prose fence failed validation: %v", err)
	}
}

func TestRenderStructuredSpecProducesCanonicalMachineBlocks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		decomposition []DecompositionItem
		wantFence     bool
	}{
		{name: "acceptance only"},
		{name: "acceptance and decomposition", decomposition: []DecompositionItem{{ID: "SUB-1", Repo: "api", Summary: "Ship the API", DependsOn: []string{}}}, wantFence: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			encoded, err := json.Marshal(StructuredSpec{
				Markdown:      "# Canonical\n\n## Intent\nShip it.\n\n## Non-goals\nNo unrelated work.",
				Acceptance:    []AcceptanceCriterion{{ID: "AC-1", Criterion: "Tests pass", Verify: "test"}},
				Decomposition: test.decomposition,
			})
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := RenderStructuredSpec(string(encoded))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(parsed.Markdown, "```conveyor:acceptance\n") != 1 || strings.Contains(parsed.Markdown, "```yaml conveyor:acceptance") || strings.Contains(parsed.Markdown, "criteria:") {
				t.Fatalf("non-canonical acceptance render:\n%s", parsed.Markdown)
			}
			if strings.Contains(parsed.Markdown, "\n  ref:") {
				t.Fatalf("empty optional ref was rendered:\n%s", parsed.Markdown)
			}
			if got := strings.Contains(parsed.Markdown, "```conveyor:decomposition\n"); got != test.wantFence {
				t.Fatalf("decomposition fence present=%t want=%t:\n%s", got, test.wantFence, parsed.Markdown)
			}
			roundTrip, err := ParseSpec(parsed.Markdown)
			if err != nil || len(roundTrip.Acceptance) != 1 || len(roundTrip.Decomposition) != len(test.decomposition) {
				t.Fatalf("roundTrip=%+v err=%v", roundTrip, err)
			}
		})
	}
}

func TestParseSpecRejectsGrokNearMissWithShapeDiagnostic(t *testing.T) {
	t.Parallel()
	nearMiss := "# Near miss\n\n## Intent\nShip it.\n\n## Non-goals\nNone.\n\n```yaml conveyor:acceptance\ncriteria:\n  - id: AC-1\n    criterion: Tests pass\n    verify: test\n```"
	_, err := ParseSpec(nearMiss)
	if err == nil || !strings.Contains(err.Error(), "exact ```conveyor:acceptance fence") || !strings.Contains(err.Error(), "```yaml conveyor:acceptance") {
		t.Fatalf("near-miss error = %v", err)
	}

	wrongShape := "# Wrapper\n\n## Intent\nShip it.\n\n## Non-goals\nNone.\n\n```conveyor:acceptance\ncriteria:\n  - id: AC-1\n    criterion: Tests pass\n    verify: test\n```"
	_, err = ParseSpec(wrongShape)
	if err == nil || !strings.Contains(err.Error(), "top-level YAML list") || !strings.Contains(err.Error(), `wrapper key "criteria"`) {
		t.Fatalf("wrapper error = %v", err)
	}
}

func TestRenderStructuredSpecNamesInvalidSemanticShape(t *testing.T) {
	t.Parallel()
	markdown := "# Invalid\n\n## Intent\nShip it.\n\n## Non-goals\nNone."
	tests := []struct {
		name       string
		acceptance []AcceptanceCriterion
		want       string
	}{
		{name: "invalid verify", acceptance: []AcceptanceCriterion{{ID: "AC-1", Criterion: "Ship", Verify: "tests"}}, want: `invalid verify value "tests"`},
		{name: "invalid id", acceptance: []AcceptanceCriterion{{ID: "AC-0", Criterion: "Ship", Verify: "test"}}, want: `invalid id "AC-0"`},
		{name: "duplicate id", acceptance: []AcceptanceCriterion{{ID: "AC-1", Criterion: "Ship", Verify: "test"}, {ID: "AC-1", Criterion: "Test", Verify: "test"}}, want: `duplicate id "AC-1"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			encoded, err := json.Marshal(StructuredSpec{Markdown: markdown, Acceptance: test.acceptance, Decomposition: []DecompositionItem{}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = RenderStructuredSpec(string(encoded)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}

	wrongType := `{"markdown":"# Invalid\n\n## Intent\nShip it.\n\n## Non-goals\nNone.","acceptance":{"criteria":[]},"decomposition":[]}`
	if _, err := RenderStructuredSpec(wrongType); err == nil || !strings.Contains(err.Error(), "structured spec output must match the required object shape") || !strings.Contains(err.Error(), "cannot unmarshal object") {
		t.Fatalf("wrong-type error = %v", err)
	}
}

func TestRenderStructuredSpecRejectsModelAuthoredMachineFence(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(StructuredSpec{
		Markdown:      "# Invalid\n\n## Intent\nShip it.\n\n## Non-goals\nNone.\n\n```yaml conveyor:acceptance\ncriteria: []\n```",
		Acceptance:    []AcceptanceCriterion{{ID: "AC-1", Criterion: "Ship", Verify: "test"}},
		Decomposition: []DecompositionItem{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = RenderStructuredSpec(string(encoded)); err == nil || !strings.Contains(err.Error(), "must not contain model-authored conveyor machine fences") {
		t.Fatalf("error = %v", err)
	}
}

func TestRenderStructuredSpecRejectsDecompositionCycle(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(StructuredSpec{
		Markdown:   "# Cycle\n\n## Intent\nShip it.\n\n## Non-goals\nNone.",
		Acceptance: []AcceptanceCriterion{{ID: "AC-1", Criterion: "No cycle", Verify: "test"}},
		Decomposition: []DecompositionItem{
			{ID: "SUB-1", Repo: "conveyor", Summary: "one", DependsOn: []string{"SUB-2"}},
			{ID: "SUB-2", Repo: "conveyor", Summary: "two", DependsOn: []string{"SUB-1"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = RenderStructuredSpec(string(encoded)); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle error=%v", err)
	}
}

// REQ-9/AC-9.5: review parsing carries and normalizes documentation findings.
func TestParseDocumentationAssessment(t *testing.T) {
	review, err := ParseReview("```conveyor:review\n" + `{"verdict":"approve","reason_code":"verified","summary":"done","documentation_assessment":{"applicable":true,"summary":" docs updated ","updated_paths":[" docs/api.md ","docs/api.md"],"unresolved":[],"conflicts":[]}}` + "\n```")
	if err != nil || review.DocumentationAssessment == nil || review.DocumentationAssessment.Summary != "docs updated" || len(review.DocumentationAssessment.UpdatedPaths) != 1 || review.DocumentationAssessment.UpdatedPaths[0] != "docs/api.md" {
		t.Fatalf("review=%+v err=%v", review, err)
	}
	_, err = ParseReview("```conveyor:review\n" + `{"verdict":"approve","reason_code":"verified","summary":"done","documentation_assessment":{"applicable":true,"summary":"docs","updated_paths":["docs/api.md"],"unresolved":["docs/api.md"],"conflicts":[]}}` + "\n```")
	if err == nil {
		t.Fatal("overlapping documentation classification accepted")
	}
}

// TestStructuredPlanReviewSeats proves the optional planned review seat count
// decodes as nullable, is advertised by the strict plan schema, survives
// RenderStructuredPlan and ParseStructuredPlan, and refuses zero, negative, and
// malformed values (req-review-gates-evidence AC-2.8;
// feature-review-seat-minimum RS-3).
func TestStructuredPlanReviewSeats(t *testing.T) {
	const markdown = "## What changes\nA plan can ask for more review seats.\n\n## Approach\nPlan seats.\n\n## Files touched\n- internal/pipeline/output.go\n\n## Ordering\n1. Submit.\n\n## Risks\n- Loss.\n\n## Done criteria\n- Seats persist."
	encoded, err := json.Marshal(markdown)
	if err != nil {
		t.Fatal(err)
	}
	render := func(seats string) (Spec, error) {
		body := `{"markdown":` + string(encoded) + `,"decomposition":[]`
		if seats != "" {
			body += `,"review_seats":` + seats
		}
		return RenderStructuredPlan(body + "}")
	}
	for _, tc := range []struct {
		name  string
		seats string
		want  *int
	}{
		{name: "omitted"},
		{name: "null", seats: "null"},
		{name: "one", seats: "1", want: intPointer(1)},
		{name: "four", seats: "4", want: intPointer(4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, renderErr := render(tc.seats)
			if renderErr != nil {
				t.Fatal(renderErr)
			}
			if (spec.ReviewSeats == nil) != (tc.want == nil) || (tc.want != nil && *spec.ReviewSeats != *tc.want) {
				t.Fatalf("review_seats=%v, want %v", spec.ReviewSeats, tc.want)
			}
			if spec.Markdown != markdown || len(spec.Acceptance) != 0 || len(spec.Decomposition) != 0 {
				t.Fatalf("plan spec=%+v", spec)
			}
		})
	}
	for _, tc := range []struct{ seats, want string }{
		{seats: "0", want: "review_seats must be at least 1"},
		{seats: "-2", want: "review_seats must be at least 1"},
		{seats: "1.5", want: "structured plan"},
		{seats: `"2"`, want: "structured plan"},
		{seats: "true", want: "structured plan"},
		{seats: "[2]", want: "structured plan"},
	} {
		if _, renderErr := render(tc.seats); renderErr == nil || !strings.Contains(renderErr.Error(), tc.want) {
			t.Fatalf("review_seats %s error=%v, want %q", tc.seats, renderErr, tc.want)
		}
	}

	value := StructuredPlan{Markdown: markdown, Decomposition: []DecompositionItem{}, ReviewSeats: intPointer(3)}
	spec, err := ParseStructuredPlan(value)
	if err != nil || spec.ReviewSeats == nil || *spec.ReviewSeats != 3 {
		t.Fatalf("parsed spec=%+v err=%v", spec, err)
	}
	*value.ReviewSeats = 9
	if *spec.ReviewSeats != 3 {
		t.Fatal("ParseStructuredPlan aliased the caller's count")
	}
	if _, err = ParseStructuredPlan(StructuredPlan{Markdown: "no headings", ReviewSeats: intPointer(2)}); err == nil || !strings.Contains(err.Error(), "heading") {
		t.Fatalf("plan shape error=%v", err)
	}
	if err = ValidatePlanReviewSeats(nil); err != nil {
		t.Fatalf("nil count error=%v", err)
	}
	omitted, err := json.Marshal(StructuredPlan{Markdown: markdown, Decomposition: []DecompositionItem{}})
	if err != nil || strings.Contains(string(omitted), "review_seats") {
		t.Fatalf("nil count encoded=%s err=%v", omitted, err)
	}

	schema := StructuredPlanSchema()
	properties, _ := schema["properties"].(map[string]any)
	seats, _ := properties["review_seats"].(map[string]any)
	types, _ := seats["type"].([]string)
	if strings.Join(types, ",") != "integer,null" || seats["minimum"] != 1 {
		t.Fatalf("review_seats schema=%#v", seats)
	}
	required, _ := schema["required"].([]string)
	if strings.Join(required, ",") != "markdown,decomposition,review_seats" || schema["additionalProperties"] != false {
		t.Fatalf("strict plan schema required=%v schema=%#v", required, schema)
	}
	for name := range properties {
		if !strings.Contains(","+strings.Join(required, ",")+",", ","+name+",") {
			t.Fatalf("strict plan schema property %s is not required", name)
		}
	}
}

func intPointer(value int) *int { return &value }
